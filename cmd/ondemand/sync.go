//go:build windows && (amd64 || arm64)

package ondemand

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fs/walk"
	"github.com/rclone/rclone/lib/cfapi"
	"golang.org/x/sys/windows"
)

const (
	// How long Windows has to remove what it said it was about to
	intentTime = time.Minute
	// How long to wait before trying again to sync what a program is using
	busyRetry = time.Second
	// The longest to wait before trying again to sync what failed to sync
	maxBackoff = 5 * time.Minute
	// How many times to try to delete something from the remote
	deleteTries = 5
)

// intent is a notice from Windows that a placeholder is about to go
// from the folder.
//
// Windows can still fail to remove it, or put it back, so it is only
// deleted from the remote once it has gone from the folder.
type intent struct {
	isDir    bool
	moved    bool      // out of the folder, rather than deleted
	identity string    // of the placeholder
	expires  time.Time // zero once it has gone from the folder
}

// setIntent records that Windows is about to remove path, or that it
// no longer is if in is nil.
func (s *syncRoot) setIntent(path string, in *intent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if in == nil {
		delete(s.intents, path)
		return
	}
	in.expires = time.Now().Add(intentTime)
	s.intents[path] = *in
}

// extendIntent gives Windows longer to remove path, or a directory
// it is in, as moving a file out of the folder downloads it first.
func (s *syncRoot) extendIntent(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for at, in := range s.intents {
		if !in.expires.IsZero() && (at == path || strings.HasPrefix(path, at+`\`)) {
			in.expires = time.Now().Add(intentTime)
			s.intents[at] = in
		}
	}
}

// watcher reports changes to the folder.
type watcher struct {
	dir        windows.Handle
	stop       windows.Handle // event which is set to stop watching
	overlapped windows.Overlapped
	buf        [64 << 10]byte
}

// startWatching starts collecting the changes made to the folder.
func (s *syncRoot) startWatching() error {
	root, err := windows.UTF16PtrFromString(s.root)
	if err != nil {
		return err
	}
	w := new(watcher)
	w.dir, err = windows.CreateFile(root, windows.FILE_LIST_DIRECTORY, shareAll, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return err
	}
	if w.stop, err = windows.CreateEvent(nil, 1, 0, nil); err == nil {
		w.overlapped.HEvent, err = windows.CreateEvent(nil, 1, 0, nil)
	}
	if err != nil {
		w.close()
		return err
	}
	s.watch = w
	return nil
}

// close releases the resources of the watcher.
func (w *watcher) close() {
	for _, h := range []windows.Handle{w.dir, w.stop, w.overlapped.HEvent} {
		if h != 0 {
			closeHandle(h)
		}
	}
}

// read waits for changes to the folder and returns how much of buf
// they fill, which is nothing if there were too many to fit.
//
// It returns an error when the watcher is stopped.
func (w *watcher) read() (n uint32, err error) {
	const mask = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME | windows.FILE_NOTIFY_CHANGE_ATTRIBUTES | windows.FILE_NOTIFY_CHANGE_SIZE | windows.FILE_NOTIFY_CHANGE_LAST_WRITE
	err = windows.ReadDirectoryChanges(w.dir, &w.buf[0], uint32(len(w.buf)), true, mask, nil, &w.overlapped, 0)
	if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		return 0, err
	}
	event, err := windows.WaitForMultipleObjects([]windows.Handle{w.overlapped.HEvent, w.stop}, false, windows.INFINITE)
	if err != nil {
		return 0, err
	}
	if event != windows.WAIT_OBJECT_0 {
		_ = windows.CancelIoEx(w.dir, &w.overlapped)
	}
	err = windows.GetOverlappedResult(w.dir, &w.overlapped, &n, true)
	return n, err
}

// watchLoop syncs what changes in the folder.
func (s *syncRoot) watchLoop() {
	w := s.watch
	for {
		n, err := w.read()
		switch {
		case s.ctx.Err() != nil:
			return
		case errors.Is(err, windows.ERROR_NOTIFY_ENUM_DIR), err == nil && n == 0:
			fs.Debugf(s.f, "Too many changes to follow, so checking everything in %q", s.root)
			s.scan("")
			continue
		case err != nil:
			s.fail(fmt.Errorf("failed to watch %q: %w", s.root, err))
			return
		}
		for offset := uint32(0); ; {
			info := (*windows.FileNotifyInformation)(unsafe.Pointer(&w.buf[offset]))
			path := windows.UTF16ToString(unsafe.Slice(&info.FileName, info.FileNameLength/2))
			if info.Action == windows.FILE_ACTION_REMOVED || info.Action == windows.FILE_ACTION_RENAMED_OLD_NAME {
				s.syncSoon(path, 0)
			} else {
				s.syncSoon(path, time.Duration(s.opt.WriteBack))
			}
			if info.NextEntryOffset == 0 {
				break
			}
			offset += info.NextEntryOffset
		}
	}
}

// fail makes wait return err.
func (s *syncRoot) fail(err error) {
	select {
	case s.fatal <- err:
	default:
	}
}

// walk calls fn for everything below the directory dir in the folder.
func (s *syncRoot) walk(dir string, fn func(path string, isDir bool)) {
	entries, err := os.ReadDir(s.abs(dir))
	if err != nil {
		if !os.IsNotExist(err) {
			fs.Errorf(dir, "Failed to read directory: %v", err)
		}
		return
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		fn(path, entry.IsDir())
		if entry.IsDir() {
			s.walk(path, fn)
		}
	}
}

// scan syncs everything below the directory dir in the folder.
func (s *syncRoot) scan(dir string) {
	s.walk(dir, func(path string, _ bool) {
		s.syncSoon(path, 0)
	})
}

// syncSoon arranges for path to be synced after delay.
func (s *syncRoot) syncSoon(path string, delay time.Duration) {
	at := time.Now().Add(delay)
	s.mu.Lock()
	if old, found := s.pending[path]; !found || at.Before(old) {
		s.pending[path] = at
	}
	s.mu.Unlock()
	s.wakeSyncLoop()
}

// wakeSyncLoop makes syncLoop look at what there is to sync.
func (s *syncRoot) wakeSyncLoop() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// syncLoop syncs the paths which are due to be, --transfers at a time.
func (s *syncRoot) syncLoop() {
	tokens := make(chan struct{}, fs.GetConfig(s.ctx).Transfers)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		case <-timer.C:
		}
		now := time.Now()
		next := time.Hour
		s.mu.Lock()
	paths:
		for path, at := range s.pending {
			wait := at.Sub(now)
			switch {
			case s.busy[path]:
				continue
			case wait > 0:
				next = min(next, wait)
				continue
			}
			select {
			case tokens <- struct{}{}:
			default:
				// A sync which finishes wakes the loop
				break paths
			}
			delete(s.pending, path)
			s.busy[path] = true
			s.wg.Go(func() {
				s.run(path)
				<-tokens
				s.wakeSyncLoop()
			})
		}
		s.mu.Unlock()
		timer.Reset(next)
	}
}

// run syncs path, and arranges to try again if it couldn't be.
func (s *syncRoot) run(path string) {
	retry, err := s.sync(s.ctx, path)
	s.mu.Lock()
	delete(s.busy, path)
	if err != nil {
		s.failures[path]++
		retry = min(time.Second<<min(s.failures[path], 10), maxBackoff)
	} else {
		delete(s.failures, path)
	}
	s.mu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	if err != nil {
		fs.Errorf(path, "Failed to sync: %v", err)
	}
	if retry > 0 {
		s.syncSoon(path, retry)
	}
}

// sync makes the remote match the file or directory at path in the
// folder, and makes the data of files match their pin state.
//
// It returns how long to wait before trying again if the path
// wasn't ready to be synced.
func (s *syncRoot) sync(ctx context.Context, path string) (retry time.Duration, err error) {
	s.mu.Lock()
	stale := s.stale[path]
	delete(s.stale, path)
	s.mu.Unlock()
	defer func() {
		if err != nil && stale {
			s.mu.Lock()
			s.stale[path] = true
			s.mu.Unlock()
		}
	}()
	h, err := openFile(s.abs(path), windows.FILE_READ_ATTRIBUTES, shareAll)
	if isGone(err) {
		return s.deleted(ctx, path)
	}
	if err != nil {
		return 0, err
	}
	attributes, _, err := stat(h)
	var p *placeholder
	if err == nil {
		p, err = placeholderInfo(h)
	}
	closeHandle(h)
	if err != nil {
		return 0, err
	}
	isDir := attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	switch {
	case path == "":
		return 0, s.syncDir(ctx, path, attributes, p, stale)
	case p == nil && attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0:
		// Links aren't synced
		return 0, nil
	case !s.included(s.remote(path), isDir):
		return 0, nil
	case isDir:
		return 0, s.syncDir(ctx, path, attributes, p, stale)
	case p != nil && p.inSync:
		return s.syncPin(path, p.pin, isDehydrated(attributes))
	case s.opt.ReadOnly:
		return 0, nil
	case p != nil && p.modified == 0 && isDehydrated(attributes):
		return s.syncMetadata(ctx, path)
	}
	return s.upload(ctx, path)
}

// syncDir syncs the directory at path, which has the attributes and
// placeholder state given. If stale is set then it has changed on
// the remote.
func (s *syncRoot) syncDir(ctx context.Context, path string, attributes uint32, p *placeholder, stale bool) error {
	abs := s.abs(path)
	if path != "" && (p == nil || !p.inSync) {
		if s.opt.ReadOnly {
			return nil
		}
		s.noteChanged(path)
		if err := operations.Mkdir(ctx, s.f, s.remote(path)); err != nil {
			return err
		}
		h, err := openFile(abs, accessAttributes, shareAll)
		if err != nil {
			return err
		}
		defer closeHandle(h)
		if p == nil {
			err = convertToPlaceholder(h, identityLocalDir, cfapi.CF_CONVERT_FLAG_MARK_IN_SYNC)
		} else {
			err = setInSync(h)
		}
		if err != nil {
			return err
		}
		s.noteChanged(path)
		// It may be a directory which was moved into the folder, or which
		// is on the remote already
		s.scan(path)
		s.refreshSoon(path)
		return nil
	}
	populated := !isDehydrated(attributes)
	pinned := p != nil && p.pin == cfapi.CF_PIN_STATE_PINNED
	if populated && stale || !populated && pinned {
		if err := s.refresh(ctx, path); err != nil {
			return err
		}
	}
	if !populated && pinned {
		h, err := openFile(abs, accessAttributes, shareAll)
		if err != nil {
			return err
		}
		err = setPopulated(h, true)
		closeHandle(h)
		if err != nil {
			return err
		}
		s.scan(path)
	}
	if p == nil {
		return nil
	}
	return s.syncDirPin(path, p.pin)
}

// syncDirPin applies a change of the pin state of the directory at
// path to what is in it, as Explorer leaves that to us.
func (s *syncRoot) syncDirPin(path string, pin cfapi.CF_PIN_STATE) error {
	s.mu.Lock()
	done := s.pinned[path]
	if pin == cfapi.CF_PIN_STATE_PINNED {
		s.pinned[path] = true
	} else {
		delete(s.pinned, path)
	}
	s.mu.Unlock()
	if pin == cfapi.CF_PIN_STATE_PINNED && done || pin != cfapi.CF_PIN_STATE_PINNED && pin != cfapi.CF_PIN_STATE_UNPINNED {
		return nil
	}
	h, err := openFile(s.abs(path), accessAttributes, shareAll)
	if err != nil {
		return err
	}
	defer closeHandle(h)
	err = cfapi.CfSetPinState(h, pin, cfapi.CF_SET_PIN_FLAG_RECURSE, nil)
	if err == nil && pin == cfapi.CF_PIN_STATE_UNPINNED {
		// Unpinning is a request to remove data, not a lasting state
		err = cfapi.CfSetPinState(h, cfapi.CF_PIN_STATE_UNSPECIFIED, cfapi.CF_SET_PIN_FLAG_NONE, nil)
	}
	if err != nil {
		return err
	}
	s.scan(path)
	return nil
}

// syncPin downloads the file at path if it is pinned, and removes its
// data if it is unpinned. The file must be in sync.
func (s *syncRoot) syncPin(path string, pin cfapi.CF_PIN_STATE, dehydrated bool) (retry time.Duration, err error) {
	if pin == cfapi.CF_PIN_STATE_PINNED && !dehydrated || pin != cfapi.CF_PIN_STATE_PINNED && pin != cfapi.CF_PIN_STATE_UNPINNED {
		return 0, nil
	}
	h, err := openFile(s.abs(path), accessAttributes, shareAll)
	if err != nil {
		return 0, err
	}
	defer closeHandle(h)
	if pin == cfapi.CF_PIN_STATE_PINNED {
		fs.Debugf(path, "Downloading as it is pinned")
		return 0, cfapi.CfHydratePlaceholder(h, 0, -1, cfapi.CF_HYDRATE_FLAG_NONE, nil)
	}
	if !dehydrated {
		err = cfapi.CfDehydratePlaceholder(h, 0, -1, cfapi.CF_DEHYDRATE_FLAG_NONE, nil)
		if isBusy(err) {
			return busyRetry, nil
		}
	}
	if err == nil {
		// Unpinning is a request to remove data, not a lasting state
		err = cfapi.CfSetPinState(h, cfapi.CF_PIN_STATE_UNSPECIFIED, cfapi.CF_SET_PIN_FLAG_NONE, nil)
	}
	return 0, err
}

// syncMetadata syncs the file at path, which isn't in sync and has
// no data of its own, as after it is renamed or its modification
// time is set.
func (s *syncRoot) syncMetadata(ctx context.Context, path string) (retry time.Duration, err error) {
	h, err := openFile(s.abs(path), accessExclusive, shareRead)
	if isBusy(err) {
		return busyRetry, nil
	}
	if err != nil {
		return 0, err
	}
	defer closeHandle(h)
	attributes, state, err := stat(h)
	if err != nil {
		return 0, err
	}
	p, err := placeholderInfo(h)
	if err != nil {
		return 0, err
	}
	if p == nil || p.inSync || p.modified != 0 || !isDehydrated(attributes) {
		// It changed before it was opened
		return busyRetry, nil
	}
	o, err := s.f.NewObject(ctx, s.remote(path))
	if errors.Is(err, fs.ErrorObjectNotFound) {
		// A refresh removes what is in sync and not on the remote
		if err = setInSync(h); err == nil {
			s.refreshSoon(parent(path))
		}
		return 0, err
	}
	if err != nil {
		return 0, err
	}
	modTime := time.Unix(0, state.modTime)
	if fs.Fingerprint(ctx, o, true) == p.identity && modTime.Sub(o.ModTime(ctx)).Abs() > fs.GetModifyWindow(ctx, s.f, s.local) {
		s.noteChanged(path)
		err = o.SetModTime(ctx, modTime)
		if err != nil && !errors.Is(err, fs.ErrorCantSetModTime) && !errors.Is(err, fs.ErrorCantSetModTimeWithoutDelete) {
			return 0, err
		}
	}
	m := metadata(ctx, o)
	s.noteChanged(path)
	return 0, replacePlaceholder(h, p.pin, &m, fs.Fingerprint(ctx, o, true), 0)
}

// upload makes the file on the remote match the file at path, which
// isn't in sync.
func (s *syncRoot) upload(ctx context.Context, path string) (retry time.Duration, err error) {
	abs, remote := s.abs(path), s.remote(path)
	h, err := openFile(abs, accessExclusive, shareRead)
	if isBusy(err) {
		return busyRetry, nil
	}
	if err != nil {
		return 0, err
	}
	_, before, err := stat(h)
	var p *placeholder
	if err == nil {
		p, err = placeholderInfo(h)
	}
	closeHandle(h)
	if err != nil {
		return 0, err
	}
	if p != nil && p.inSync {
		return 0, nil
	}
	if age := time.Since(time.Unix(0, before.modTime)); age >= 0 && age < time.Duration(s.opt.WriteBack) {
		return time.Duration(s.opt.WriteBack) - age, nil
	}
	src, err := s.local.NewObject(ctx, remote)
	if err != nil {
		return 0, err
	}
	dst, err := s.f.NewObject(ctx, remote)
	if errors.Is(err, fs.ErrorObjectNotFound) {
		dst, err = nil, nil
	}
	if err != nil {
		return 0, err
	}
	created := dst == nil
	if operations.NeedTransfer(ctx, dst, src) {
		if !created {
			// A placeholder holds the version of the file on the remote which
			// it was changed from. A file which replaced one doesn't.
			changed := dst.ModTime(ctx).Sub(src.ModTime(ctx)) > fs.GetModifyWindow(ctx, s.f, s.local)
			if p != nil {
				changed = fs.Fingerprint(ctx, dst, true) != p.identity
			}
			if changed {
				return 0, s.keepBoth(path)
			}
		}
		s.noteChanged(path)
		dst, err = operations.Copy(ctx, s.f, dst, remote, src)
		if err != nil || dst == nil {
			return 0, err
		}
	}
	identity := fs.Fingerprint(ctx, dst, true)
	// Record the version on the remote now, which works even if a
	// program has opened the file for writing since
	h, err = openFile(abs, accessAttributes, shareAll)
	if isGone(err) {
		// It was renamed or deleted while it was uploading
		if !created {
			return 0, nil
		}
		return 0, operations.DeleteFile(ctx, dst)
	}
	if err != nil {
		return 0, err
	}
	p, err = placeholderInfo(h)
	switch {
	case err != nil:
	case p == nil:
		err = convertToPlaceholder(h, identity, cfapi.CF_CONVERT_FLAG_NONE)
	case p.identity != identity:
		err = updatePlaceholder(h, nil, identity, cfapi.CF_UPDATE_FLAG_NONE)
	}
	closeHandle(h)
	if isBusy(err) {
		return busyRetry, nil
	}
	if err != nil {
		return 0, err
	}
	h, err = openFile(abs, accessExclusive, shareRead)
	if isBusy(err) {
		return busyRetry, nil
	}
	if err != nil {
		return 0, err
	}
	defer closeHandle(h)
	_, after, err := stat(h)
	if err != nil {
		return 0, err
	}
	if after != before {
		// It changed while it was uploading
		return busyRetry, nil
	}
	s.noteChanged(path)
	return 0, setInSync(h)
}

// keepBoth renames the file at path, which has changed both in the
// folder and on the remote, so that the folder gets both versions.
func (s *syncRoot) keepBoth(path string) error {
	ext := filepath.Ext(path)
	renamed := fmt.Sprintf("%s.conflict-%s%s", strings.TrimSuffix(path, ext), time.Now().Format("20060102-150405"), ext)
	fs.Logf(path, "Changed in the folder and on the remote - renaming to %q to keep both", renamed)
	if err := os.Rename(s.abs(path), s.abs(renamed)); err != nil {
		return err
	}
	s.refreshSoon(parent(path))
	return nil
}

// deleted deletes path from the remote if Windows gave notice that
// it would be removed from the folder, which it has been.
func (s *syncRoot) deleted(ctx context.Context, path string) (retry time.Duration, err error) {
	s.mu.Lock()
	in, found := s.intents[path]
	if found {
		in.expires = time.Time{}
		s.intents[path] = in
	}
	tries := s.failures[path]
	delete(s.pinned, path)
	delete(s.refreshed, path)
	// What was in a deleted directory is deleted from the remote first
	wait := false
	if found && in.isDir && !in.moved {
		for other := range s.pending {
			wait = wait || strings.HasPrefix(other, path+`\`)
		}
		for other := range s.busy {
			wait = wait || strings.HasPrefix(other, path+`\`)
		}
	}
	s.mu.Unlock()
	switch {
	case !found:
		return 0, nil
	case wait:
		return busyRetry, nil
	}
	remote := s.remote(path)
	s.noteChanged(path)
	switch {
	case !in.isDir:
		err = s.deleteFile(ctx, path, in.identity)
	case in.moved:
		err = s.purge(ctx, remote)
	default:
		err = operations.Rmdir(ctx, s.f, remote)
	}
	if isNotFound(err) {
		err = nil
	}
	if err != nil && tries < deleteTries {
		return 0, err
	}
	s.setIntent(path, nil)
	if err != nil {
		fs.Errorf(path, "Giving up deleting from the remote: %v", err)
		s.refreshSoon(parent(path))
	}
	return 0, nil
}

// deleteFile deletes the file at path from the remote if it is still
// the version which the placeholder with the identity given was for.
func (s *syncRoot) deleteFile(ctx context.Context, path string, identity string) error {
	o, err := s.f.NewObject(ctx, s.remote(path))
	if errors.Is(err, fs.ErrorIsDir) {
		return nil
	}
	if err != nil {
		return err
	}
	if fs.Fingerprint(ctx, o, true) != identity {
		fs.Logf(path, "Not deleting from the remote as it has changed there")
		s.refreshSoon(parent(path))
		return nil
	}
	return operations.DeleteFile(ctx, o)
}

// purge deletes the directory dir from the remote along with what
// the filters include of its contents.
func (s *syncRoot) purge(ctx context.Context, dir string) error {
	if filter.GetConfig(ctx).InActive() {
		return operations.Purge(ctx, s.f, dir)
	}
	objects := make(fs.ObjectsChan, fs.GetConfig(ctx).Checkers)
	deleted := make(chan error, 1)
	go func() {
		deleted <- operations.DeleteFiles(ctx, objects)
	}()
	err := walk.ListR(ctx, s.f, dir, false, -1, walk.ListObjects, func(entries fs.DirEntries) error {
		entries.ForObject(func(o fs.Object) {
			objects <- o
		})
		return nil
	})
	close(objects)
	if deleteErr := <-deleted; err == nil {
		err = deleteErr
	}
	if err != nil {
		return err
	}
	return operations.Rmdirs(ctx, s.f, dir, false)
}
