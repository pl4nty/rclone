//go:build windows && (amd64 || arm64)

package ondemand

import (
	"context"
	"errors"
	"time"
	"unsafe"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/cfapi"
	"github.com/rclone/rclone/lib/file"
	"golang.org/x/sys/windows"
)

// Identities of directory placeholders.
//
// A directory made in the folder isn't known to exist on the remote
// until a listing shows it, as some remotes can't store an empty
// directory.
const (
	identityLocalDir  = "local"
	identityRemoteDir = "remote"
)

// Ways of opening a file or directory.
//
// Windows only checks how a file is shared when it is opened for
// access to its data, so accessExclusive with shareRead fails with a
// sharing violation if a program has the file open for writing, and
// stops one opening it for writing.
const (
	accessAttributes = windows.FILE_READ_ATTRIBUTES | windows.FILE_WRITE_ATTRIBUTES
	accessExclusive  = accessAttributes | windows.FILE_READ_DATA
	shareAll         = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	shareRead        = windows.FILE_SHARE_READ | windows.FILE_SHARE_DELETE
)

// placeholder is what the Cloud Files API knows about a file or directory.
type placeholder struct {
	identity string
	inSync   bool
	pin      cfapi.CF_PIN_STATE
	modified int64 // bytes of data written since it was last in sync
}

// openFile opens the file or directory at path without recalling its data.
func openFile(path string, access, share uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(file.UNCPath(path))
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(p, access, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

// closeHandle closes h, which must be open.
func closeHandle(h windows.Handle) {
	_ = windows.CloseHandle(h)
}

// isBusy reports whether err means another program is using the file.
func isBusy(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_CLOUD_FILE_IN_USE)
}

// isGone reports whether err means the file or directory doesn't exist.
func isGone(err error) bool {
	return errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND)
}

// placeholderInfo returns the placeholder state of the open file h,
// or nil if it isn't a placeholder.
func placeholderInfo(h windows.Handle) (*placeholder, error) {
	var buf struct {
		cfapi.CF_PLACEHOLDER_STANDARD_INFO
		identity [cfapi.CF_PLACEHOLDER_MAX_FILE_IDENTITY_LENGTH]byte
	}
	var n uint32
	err := cfapi.CfGetPlaceholderInfo(h, cfapi.CF_PLACEHOLDER_INFO_STANDARD, unsafe.Pointer(&buf), uint32(unsafe.Sizeof(buf)), &n)
	if errors.Is(err, windows.ERROR_NOT_A_CLOUD_FILE) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &placeholder{
		identity: string(unsafe.Slice(&buf.FileIdentity[0], buf.FileIdentityLength)),
		inSync:   buf.InSyncState == cfapi.CF_IN_SYNC_STATE_IN_SYNC,
		pin:      buf.PinState,
		modified: buf.ModifiedDataSize,
	}, nil
}

// fileState is the part of a file's metadata which changes when the
// file is written to or replaced.
type fileState struct {
	index   uint64
	size    int64
	modTime int64 // in ns since 1970
}

// stat returns the attributes of the open file h, and its state.
func stat(h windows.Handle) (attributes uint32, state fileState, err error) {
	var info windows.ByHandleFileInformation
	if err = windows.GetFileInformationByHandle(h, &info); err != nil {
		return 0, state, err
	}
	return info.FileAttributes, fileState{
		index:   uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow),
		size:    int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow),
		modTime: info.LastWriteTime.Nanoseconds(),
	}, nil
}

// isDehydrated reports whether attributes are those of a file without
// all of its data, or of a directory without all of its entries.
func isDehydrated(attributes uint32) bool {
	return attributes&windows.FILE_ATTRIBUTE_RECALL_ON_DATA_ACCESS != 0
}

// fileTime converts t to the number of 100ns intervals since 1601.
func fileTime(t time.Time) int64 {
	return max(t.Unix()*1e7+int64(t.Nanosecond())/100+116444736000000000, 0)
}

// metadata returns the metadata of a placeholder for entry.
func metadata(ctx context.Context, entry fs.DirEntry) (m cfapi.CF_FS_METADATA) {
	t := fileTime(entry.ModTime(ctx))
	m.BasicInfo.CreationTime = t
	m.BasicInfo.LastAccessTime = t
	m.BasicInfo.LastWriteTime = t
	m.BasicInfo.ChangeTime = t
	if _, isDir := entry.(fs.Directory); isDir {
		m.BasicInfo.FileAttributes = windows.FILE_ATTRIBUTE_DIRECTORY
	} else {
		m.BasicInfo.FileAttributes = windows.FILE_ATTRIBUTE_NORMAL
		m.FileSize = entry.Size()
	}
	return m
}

// identityOf returns the identity of a placeholder for entry.
//
// A file's identity changes when the file changes on the remote.
func identityOf(ctx context.Context, entry fs.DirEntry) string {
	if o, isObject := entry.(fs.Object); isObject {
		return fs.Fingerprint(ctx, o, true)
	}
	return identityRemoteDir
}

// identityPointer returns identity in the form the Cloud Files API takes.
func identityPointer(identity string) (unsafe.Pointer, uint32) {
	return unsafe.Pointer(unsafe.StringData(identity)), uint32(len(identity))
}

// newPlaceholder describes a placeholder to create.
type newPlaceholder struct {
	name     string
	identity string
	metadata cfapi.CF_FS_METADATA
}

// createPlaceholders creates placeholders in the directory dir,
// marked as in sync. Directories are read from the remote when they
// are first used.
//
// It returns an error for each placeholder in turn.
func createPlaceholders(dir string, placeholders []newPlaceholder) ([]error, error) {
	if len(placeholders) == 0 {
		return nil, nil
	}
	base, err := windows.UTF16PtrFromString(file.UNCPath(dir))
	if err != nil {
		return nil, err
	}
	infos := make([]cfapi.CF_PLACEHOLDER_CREATE_INFO, len(placeholders))
	errs := make([]error, len(placeholders))
	for i := range placeholders {
		p := &placeholders[i]
		infos[i].RelativeFileName, errs[i] = windows.UTF16PtrFromString(p.name)
		infos[i].FsMetadata = p.metadata
		infos[i].FileIdentity, infos[i].FileIdentityLength = identityPointer(p.identity)
		infos[i].Flags = cfapi.CF_PLACEHOLDER_CREATE_FLAG_MARK_IN_SYNC
	}
	var processed uint32
	err = cfapi.CfCreatePlaceholders(base, &infos[0], uint32(len(infos)), cfapi.CF_CREATE_FLAG_NONE, &processed)
	for i := range infos {
		if errs[i] == nil {
			errs[i] = infos[i].Result.Err()
		}
		if errs[i] != nil {
			// CfCreatePlaceholders returns one of the errors of its entries
			err = nil
		}
	}
	return errs, err
}

// updatePlaceholder sets the identity of the placeholder h and, if m
// isn't nil, its metadata.
func updatePlaceholder(h windows.Handle, m *cfapi.CF_FS_METADATA, identity string, flags cfapi.CF_UPDATE_FLAGS) error {
	id, idLen := identityPointer(identity)
	return cfapi.CfUpdatePlaceholder(h, m, id, idLen, nil, 0, flags, nil, nil)
}

// replacePlaceholder sets the identity and metadata of the file
// placeholder h, which has the pin state pin, and removes its data.
func replacePlaceholder(h windows.Handle, pin cfapi.CF_PIN_STATE, m *cfapi.CF_FS_METADATA, identity string, flags cfapi.CF_UPDATE_FLAGS) error {
	// Windows refuses to remove the data of a pinned file
	if pin == cfapi.CF_PIN_STATE_PINNED {
		if err := cfapi.CfSetPinState(h, cfapi.CF_PIN_STATE_UNSPECIFIED, cfapi.CF_SET_PIN_FLAG_NONE, nil); err != nil {
			return err
		}
		defer func() {
			_ = cfapi.CfSetPinState(h, cfapi.CF_PIN_STATE_PINNED, cfapi.CF_SET_PIN_FLAG_NONE, nil)
		}()
	}
	return updatePlaceholder(h, m, identity, flags|cfapi.CF_UPDATE_FLAG_DEHYDRATE|cfapi.CF_UPDATE_FLAG_MARK_IN_SYNC)
}

// convertToPlaceholder makes the file or directory h a placeholder.
func convertToPlaceholder(h windows.Handle, identity string, flags cfapi.CF_CONVERT_FLAGS) error {
	id, idLen := identityPointer(identity)
	return cfapi.CfConvertToPlaceholder(h, id, idLen, flags, nil, nil)
}

// setInSync marks the placeholder h as in sync.
func setInSync(h windows.Handle) error {
	return cfapi.CfSetInSyncState(h, cfapi.CF_IN_SYNC_STATE_IN_SYNC, cfapi.CF_SET_IN_SYNC_FLAG_NONE, nil)
}

// setPopulated sets whether the directory placeholder h has all of
// its entries. Windows asks for the entries of a directory which
// doesn't when it is next used.
func setPopulated(h windows.Handle, populated bool) error {
	flags := cfapi.CF_UPDATE_FLAG_ENABLE_ON_DEMAND_POPULATION
	if populated {
		flags = cfapi.CF_UPDATE_FLAG_DISABLE_ON_DEMAND_POPULATION
	}
	return cfapi.CfUpdatePlaceholder(h, nil, nil, 0, nil, 0, flags, nil, nil)
}

// deleteFile deletes the open file or empty directory h when it is closed.
func deleteFile(h windows.Handle) error {
	remove := byte(1)
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &remove, 1)
}
