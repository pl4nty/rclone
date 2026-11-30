//go:build windows && (amd64 || arm64)

package ondemand

import (
	"context"
	"errors"
	"io"
	"runtime"
	"sync"
	"unsafe"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/accounting"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/lib/cfapi"
	"golang.org/x/sys/windows"
)

// transferChunk is the size of the buffer for transferring data
const transferChunk = 1 << 20

var (
	// connections holds the connected sync roots
	connectionsMu sync.RWMutex
	connections   = map[cfapi.CF_CONNECTION_KEY]*syncRoot{}

	// callbackTable returns the callbacks for the Cloud Files API.
	//
	// These are made once only as the Go runtime can't release callbacks.
	callbackTable = sync.OnceValue(func() []cfapi.CF_CALLBACK_REGISTRATION {
		return []cfapi.CF_CALLBACK_REGISTRATION{
			{Type: cfapi.CF_CALLBACK_TYPE_FETCH_DATA, Callback: newCallback((*syncRoot).onFetchData)},
			{Type: cfapi.CF_CALLBACK_TYPE_CANCEL_FETCH_DATA, Callback: newCallback((*syncRoot).onCancelFetchData)},
			{Type: cfapi.CF_CALLBACK_TYPE_FETCH_PLACEHOLDERS, Callback: newCallback((*syncRoot).onFetchPlaceholders)},
			{Type: cfapi.CF_CALLBACK_TYPE_NOTIFY_DELETE, Callback: newCallback((*syncRoot).onDelete)},
			{Type: cfapi.CF_CALLBACK_TYPE_NOTIFY_RENAME, Callback: newCallback((*syncRoot).onRename)},
			{Type: cfapi.CF_CALLBACK_TYPE_NONE},
		}
	})
)

// newCallback returns a callback which calls fn on the sync root it is for.
//
// Windows calls callbacks on its own threads, and the memory they
// are passed is only valid until they return.
func newCallback(fn func(s *syncRoot, info *cfapi.CF_CALLBACK_INFO, params *cfapi.CF_CALLBACK_PARAMETERS)) cfapi.CF_CALLBACK {
	return cfapi.CF_CALLBACK(windows.NewCallback(func(info *cfapi.CF_CALLBACK_INFO, params *cfapi.CF_CALLBACK_PARAMETERS) uintptr {
		connectionsMu.RLock()
		s := connections[info.ConnectionKey]
		connectionsMu.RUnlock()
		if s != nil {
			fn(s, info, params)
		}
		return 0
	}))
}

// connect starts receiving callbacks for the folder.
func (s *syncRoot) connect() error {
	root, err := windows.UTF16PtrFromString(s.root)
	if err != nil {
		return err
	}
	// Callbacks can arrive before CfConnectSyncRoot returns the key they use
	connectionsMu.Lock()
	defer connectionsMu.Unlock()
	err = cfapi.CfConnectSyncRoot(root, &callbackTable()[0], nil, cfapi.CF_CONNECT_FLAG_REQUIRE_FULL_FILE_PATH, &s.key)
	if err != nil {
		return err
	}
	connections[s.key] = s
	return nil
}

// disconnect stops receiving callbacks for the folder.
func (s *syncRoot) disconnect() {
	err := cfapi.CfDisconnectSyncRoot(s.key)
	if err != nil {
		fs.Errorf(s.f, "Failed to disconnect from %q: %v", s.root, err)
	}
	connectionsMu.Lock()
	delete(connections, s.key)
	connectionsMu.Unlock()
}

// request is a callback which is waiting for its answer.
type request struct {
	s           *syncRoot
	transferKey int64
	requestKey  int64
	path        string // relative to the folder
	identity    string // of the placeholder
	err         error  // set if path couldn't be worked out
}

// newRequest returns the request the callback was called with.
func (s *syncRoot) newRequest(info *cfapi.CF_CALLBACK_INFO) request {
	path, err := s.relative(windows.UTF16PtrToString(info.NormalizedPath))
	return request{
		s:           s,
		transferKey: info.TransferKey,
		requestKey:  info.RequestKey,
		path:        path,
		identity:    string(unsafe.Slice((*byte)(info.FileIdentity), info.FileIdentityLength)),
		err:         err,
	}
}

// execute answers the request with params, which has had the member
// of size bytes for typ set.
func (r *request) execute(typ cfapi.CF_OPERATION_TYPE, params *cfapi.CF_OPERATION_PARAMETERS, size uintptr) error {
	params.ParamSize = uint32(unsafe.Offsetof(params.CF_OPERATION_PARAMETERS_Anonymous) + size)
	info := cfapi.CF_OPERATION_INFO{
		StructSize:    uint32(unsafe.Sizeof(cfapi.CF_OPERATION_INFO{})),
		Type:          typ,
		ConnectionKey: r.s.key,
		TransferKey:   r.transferKey,
		RequestKey:    r.requestKey,
	}
	return cfapi.CfExecute(&info, params)
}

// status returns the status which tells Windows about err.
func status(err error) windows.NTStatus {
	if err == nil {
		return windows.STATUS_SUCCESS
	}
	return windows.STATUS_CLOUD_FILE_UNSUCCESSFUL
}

// fetch is a request for the data of a file.
type fetch struct {
	request
	offset int64 // of the data which must be supplied
	length int64
}

// onFetchData is called when a program reads data which a placeholder lacks.
func (s *syncRoot) onFetchData(info *cfapi.CF_CALLBACK_INFO, params *cfapi.CF_CALLBACK_PARAMETERS) {
	fd := params.FetchData()
	f := &fetch{
		request: s.newRequest(info),
		offset:  fd.RequiredFileOffset,
		length:  fd.RequiredLength,
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.mu.Lock()
	s.fetches[f] = cancel
	s.mu.Unlock()
	s.wg.Go(func() {
		err := f.err
		if err == nil {
			err = s.fetchData(ctx, f)
		}
		s.mu.Lock()
		delete(s.fetches, f)
		s.mu.Unlock()
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				fs.Errorf(f.path, "Failed to download: %v", err)
			}
			_ = f.transfer(f.offset, nil, f.length, err)
		}
		s.extendIntent(f.path)
	})
}

// onCancelFetchData is called when a program no longer wants data it asked for.
func (s *syncRoot) onCancelFetchData(info *cfapi.CF_CALLBACK_INFO, params *cfapi.CF_CALLBACK_PARAMETERS) {
	c := params.Cancel().FetchData()
	s.mu.Lock()
	defer s.mu.Unlock()
	for f, cancel := range s.fetches {
		if f.transferKey == info.TransferKey && f.offset < c.FileOffset+c.Length && c.FileOffset < f.offset+f.length {
			cancel()
		}
	}
}

// transfer supplies data for the file at offset, or fails the fetch
// of length bytes there if err isn't nil.
func (f *fetch) transfer(offset int64, data []byte, length int64, err error) error {
	var params cfapi.CF_OPERATION_PARAMETERS
	td := params.TransferData()
	td.CompletionStatus = status(err)
	td.Offset = offset
	td.Length = length
	if err == nil {
		td.Buffer = unsafe.Pointer(&data[0])
		td.Length = int64(len(data))
	}
	err = f.execute(cfapi.CF_OPERATION_TYPE_TRANSFER_DATA, &params, unsafe.Sizeof(*td))
	runtime.KeepAlive(data)
	return err
}

// fetchData supplies the data f asks for from the remote.
func (s *syncRoot) fetchData(ctx context.Context, f *fetch) (err error) {
	o, err := s.f.NewObject(ctx, s.remote(f.path))
	if err != nil {
		return err
	}
	if fs.Fingerprint(ctx, o, true) != f.identity {
		s.refreshSoon(parent(f.path))
		return errors.New("file has changed on the remote")
	}
	end := f.offset + f.length
	rc, err := operations.Open(ctx, o, &fs.RangeOption{Start: f.offset, End: end - 1})
	if err != nil {
		return err
	}
	tr := accounting.Stats(ctx).NewTransfer(o, nil)
	in := tr.Account(ctx, rc).WithBuffer()
	defer func() {
		_ = in.Close()
		tr.Done(ctx, err)
	}()
	fs.Debugf(f.path, "Downloading %d bytes at offset %d", f.length, f.offset)
	buf := make([]byte, min(transferChunk, f.length))
	for pos := f.offset; pos < end; pos += int64(len(buf)) {
		buf = buf[:min(int64(len(buf)), end-pos)]
		if _, err = io.ReadFull(in, buf); err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = f.transfer(pos, buf, 0, nil); err != nil {
			return err
		}
	}
	return nil
}

// onFetchPlaceholders is called when a program lists a directory
// whose entries haven't been read from the remote, or opens a file
// in it.
func (s *syncRoot) onFetchPlaceholders(info *cfapi.CF_CALLBACK_INFO, _ *cfapi.CF_CALLBACK_PARAMETERS) {
	r := s.newRequest(info)
	s.wg.Go(func() {
		err := r.err
		if err == nil {
			err = s.refresh(s.ctx, r.path)
		}
		if err != nil {
			fs.Errorf(r.path, "Failed to read directory: %v", err)
		}
		// refresh has made the placeholders, so there are none to transfer
		var params cfapi.CF_OPERATION_PARAMETERS
		tp := params.TransferPlaceholders()
		tp.CompletionStatus = status(err)
		if err == nil {
			tp.Flags = cfapi.CF_OPERATION_TRANSFER_PLACEHOLDERS_FLAG_DISABLE_ON_DEMAND_POPULATION
		}
		err = r.execute(cfapi.CF_OPERATION_TYPE_TRANSFER_PLACEHOLDERS, &params, unsafe.Sizeof(*tp))
		if err != nil {
			fs.Errorf(r.path, "Failed to complete directory read: %v", err)
		}
	})
}

// errReadOnly is returned for changes which --read-only refuses.
var errReadOnly = errors.New("read only")

// onDelete is called before a placeholder is deleted.
//
// The delete can still fail or be undone, for instance Explorer
// starts a delete and undoes it before moving a file to the Recycle
// Bin. So the remote is only changed once the placeholder has gone.
func (s *syncRoot) onDelete(info *cfapi.CF_CALLBACK_INFO, params *cfapi.CF_CALLBACK_PARAMETERS) {
	r := s.newRequest(info)
	flags := params.Delete().Flags
	err := r.err
	switch {
	case err != nil:
	case flags&cfapi.CF_CALLBACK_DELETE_FLAG_IS_UNDELETE != 0:
		s.setIntent(r.path, nil)
	case s.opt.ReadOnly:
		err = errReadOnly
	default:
		s.setIntent(r.path, &intent{isDir: flags&cfapi.CF_CALLBACK_DELETE_FLAG_IS_DIRECTORY != 0, identity: r.identity})
	}
	var op cfapi.CF_OPERATION_PARAMETERS
	ad := op.AckDelete()
	ad.CompletionStatus = status(err)
	if err := r.execute(cfapi.CF_OPERATION_TYPE_ACK_DELETE, &op, unsafe.Sizeof(*ad)); err != nil {
		fs.Errorf(r.path, "Failed to acknowledge delete: %v", err)
	}
}

// onRename is called before a placeholder is renamed or moved.
func (s *syncRoot) onRename(info *cfapi.CF_CALLBACK_INFO, params *cfapi.CF_CALLBACK_PARAMETERS) {
	r := s.newRequest(info)
	flags := params.Rename().Flags
	isDir := flags&cfapi.CF_CALLBACK_RENAME_FLAG_IS_DIRECTORY != 0
	ack := func(err error) {
		var op cfapi.CF_OPERATION_PARAMETERS
		ar := op.AckRename()
		ar.CompletionStatus = status(err)
		if err := r.execute(cfapi.CF_OPERATION_TYPE_ACK_RENAME, &op, unsafe.Sizeof(*ar)); err != nil {
			fs.Errorf(r.path, "Failed to acknowledge rename: %v", err)
		}
	}
	switch {
	case r.err != nil:
		ack(r.err)
	case s.opt.ReadOnly:
		ack(errReadOnly)
	case flags&cfapi.CF_CALLBACK_RENAME_FLAG_TARGET_IN_SCOPE == 0:
		// Windows downloads what is moved out of the folder after this
		// returns, so it can only be deleted from the remote once it has gone
		s.setIntent(r.path, &intent{isDir: isDir, moved: true, identity: r.identity})
		ack(nil)
	default:
		target, err := s.relative(windows.UTF16PtrToString(params.Rename().TargetPath))
		if err != nil {
			ack(err)
			return
		}
		s.setIntent(r.path, nil)
		s.wg.Go(func() {
			err := s.rename(s.ctx, r.path, target, isDir)
			if err != nil {
				fs.Errorf(r.path, "Failed to rename to %q: %v", target, err)
			}
			ack(err)
		})
	}
}

// rename renames the file or directory src to dst on the remote.
func (s *syncRoot) rename(ctx context.Context, src, dst string, isDir bool) error {
	srcRemote, dstRemote := s.remote(src), s.remote(dst)
	s.noteChanged(src)
	s.noteChanged(dst)
	defer s.noteChanged(dst)
	if isDir {
		err := operations.DirMove(ctx, s.f, srcRemote, dstRemote)
		if isNotFound(err) {
			return nil
		}
		return err
	}
	o, err := s.f.NewObject(ctx, srcRemote)
	if isNotFound(err) {
		// It hasn't been uploaded yet
		return nil
	}
	if err != nil {
		return err
	}
	existing, err := s.f.NewObject(ctx, dstRemote)
	if err != nil {
		existing = nil
	}
	_, err = operations.Move(ctx, s.f, existing, dstRemote, o)
	return err
}
