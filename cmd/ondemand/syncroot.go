//go:build windows && (amd64 || arm64)

package ondemand

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/cache"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/lib/cfapi"
	"github.com/rclone/rclone/lib/encoder"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// providerName and providerID identify rclone to the Cloud Files API.
const providerName = "rclone"

// shellFlags is what Windows sets Flags to for a sync root whose
// files can be pinned.
const shellFlags = 0x22

var providerID = windows.GUID{Data1: 0x5a3f2f6d, Data2: 0x8c1b, Data3: 0x4f7e, Data4: [8]byte{0x9b, 0x35, 0x2e, 0x61, 0xd4, 0x7c, 0x08, 0xa9}}

// syncRoot shows a remote in a folder and keeps the two in step.
type syncRoot struct {
	ctx    context.Context
	cancel context.CancelFunc
	f      fs.Fs  // the remote
	local  fs.Fs  // the folder
	root   string // absolute path of the folder
	prefix string // root without its volume, which is how callbacks name it
	opt    Options
	key    cfapi.CF_CONNECTION_KEY
	wg     sync.WaitGroup
	closed sync.Once
	fatal  chan error
	wake   chan struct{}
	watch  *watcher

	mu        sync.Mutex
	fetches   map[*fetch]context.CancelFunc
	intents   map[string]intent    // deletes Windows has told us are coming, by path
	pending   map[string]time.Time // when to sync each path which needs it
	busy      map[string]bool      // paths being synced
	failures  map[string]int       // number of times in a row each path failed to sync
	refreshed map[string]time.Time // when each directory was last read from the remote
	changed   map[string]time.Time // when each path was last changed on the remote by us
	stale     map[string]bool      // directories which have changed on the remote
	pinned    map[string]bool      // directories whose contents have been pinned
	dirLocks  map[string]*dirLock
}

// newSyncRoot shows f in the folder root, which it creates if necessary.
//
// Call close when done.
func newSyncRoot(ctx context.Context, f fs.Fs, root string, opt *Options) (s *syncRoot, err error) {
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(root, 0777); err != nil {
		return nil, err
	}
	// Callbacks use the path with long names and without links
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, err
	}
	local, err := cache.Get(ctx, root)
	if err != nil {
		return nil, err
	}
	s = &syncRoot{
		f:         f,
		local:     local,
		root:      root,
		prefix:    root[len(filepath.VolumeName(root)):],
		opt:       *opt,
		fatal:     make(chan error, 1),
		wake:      make(chan struct{}, 1),
		fetches:   map[*fetch]context.CancelFunc{},
		intents:   map[string]intent{},
		pending:   map[string]time.Time{},
		busy:      map[string]bool{},
		failures:  map[string]int{},
		refreshed: map[string]time.Time{},
		changed:   map[string]time.Time{},
		stale:     map[string]bool{},
		pinned:    map[string]bool{},
		dirLocks:  map[string]*dirLock{},
	}
	s.ctx, s.cancel = context.WithCancel(ctx)
	if err = s.register(); err != nil {
		return nil, fmt.Errorf("failed to register %q for on-demand files: %w", root, err)
	}
	if err = s.registerShell(); err != nil {
		fs.Errorf(f, "Failed to register %q with Explorer: %v", root, err)
	}
	if err = s.startWatching(); err != nil {
		return nil, fmt.Errorf("failed to watch %q: %w", root, err)
	}
	if err = s.connect(); err != nil {
		s.watch.close()
		return nil, fmt.Errorf("failed to connect to %q: %w", root, err)
	}
	s.wg.Go(s.watchLoop)
	s.wg.Go(s.syncLoop)
	s.wg.Go(s.expireLoop)
	if doChangeNotify := f.Features().ChangeNotify; doChangeNotify != nil && opt.PollInterval > 0 {
		pollInterval := make(chan time.Duration, 1)
		pollInterval <- time.Duration(opt.PollInterval)
		doChangeNotify(s.ctx, s.remoteChanged, pollInterval)
	}
	// Directories read from the remote by a previous run are out of date
	s.expire("")
	s.walk("", func(path string, isDir bool) {
		if isDir {
			s.expire(path)
		}
		s.syncSoon(path, 0)
	})
	fs.Logf(f, "Showing in %q", root)
	return s, nil
}

// registration returns the name of the provider which root is
// registered for and the identity it gave root.
func registration(root *uint16) (provider string, identity []byte, err error) {
	var buf struct {
		cfapi.CF_SYNC_ROOT_STANDARD_INFO
		identity [cfapi.CF_PLACEHOLDER_MAX_FILE_IDENTITY_LENGTH]byte
	}
	var n uint32
	err = cfapi.CfGetSyncRootInfoByPath(root, cfapi.CF_SYNC_ROOT_INFO_STANDARD, unsafe.Pointer(&buf), uint32(unsafe.Sizeof(buf)), &n)
	if err != nil {
		return "", nil, err
	}
	return windows.UTF16ToString(buf.ProviderName[:]), bytes.Clone(unsafe.Slice(&buf.SyncRootIdentity[0], buf.SyncRootIdentityLength)), nil
}

// register makes the folder a sync root for the remote.
func (s *syncRoot) register() error {
	root, err := windows.UTF16PtrFromString(s.root)
	if err != nil {
		return err
	}
	identity := []byte(fs.ConfigString(s.f))
	if provider, old, err := registration(root); err == nil && (provider != providerName || !bytes.Equal(old, identity)) {
		return fmt.Errorf("already in use by %s for %q", provider, old)
	}
	name, err := windows.UTF16PtrFromString(providerName)
	if err != nil {
		return err
	}
	version, err := windows.UTF16PtrFromString(fs.Version)
	if err != nil {
		return err
	}
	registration := cfapi.CF_SYNC_REGISTRATION{
		StructSize:             uint32(unsafe.Sizeof(cfapi.CF_SYNC_REGISTRATION{})),
		ProviderName:           name,
		ProviderVersion:        version,
		SyncRootIdentity:       unsafe.Pointer(&identity[0]),
		SyncRootIdentityLength: uint32(len(identity)),
		ProviderId:             providerID,
	}
	policies := cfapi.CF_SYNC_POLICIES{
		StructSize: uint32(unsafe.Sizeof(cfapi.CF_SYNC_POLICIES{})),
		Hydration: cfapi.CF_HYDRATION_POLICY{
			Primary:  cfapi.CF_HYDRATION_POLICY_FULL,
			Modifier: cfapi.CF_HYDRATION_POLICY_MODIFIER_AUTO_DEHYDRATION_ALLOWED,
		},
		Population: cfapi.CF_POPULATION_POLICY{Primary: cfapi.CF_POPULATION_POLICY_FULL},
		InSync:     cfapi.CF_INSYNC_POLICY_TRACK_FILE_LAST_WRITE_TIME | cfapi.CF_INSYNC_POLICY_PRESERVE_INSYNC_FOR_SYNC_ENGINE,
		HardLink:   cfapi.CF_HARDLINK_POLICY_NONE,
	}
	return cfapi.CfRegisterSyncRoot(root, &registration, &policies, cfapi.CF_REGISTER_FLAG_UPDATE|cfapi.CF_REGISTER_FLAG_MARK_IN_SYNC_ON_ROOT)
}

// shellKey returns the registry key under HKEY_LOCAL_MACHINE which
// describes the sync root at root to Explorer, and the SID of the
// user it is for.
func shellKey(root string) (key, sid string, err error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", "", err
	}
	sid = user.User.Sid.String()
	account := md5.Sum([]byte(strings.ToLower(root)))
	return fmt.Sprintf(`SOFTWARE\Microsoft\Windows\CurrentVersion\Explorer\SyncRootManager\%s!%s!%x`, providerName, sid, account), sid, nil
}

// registerShell makes Explorer show the state of what is in the
// folder and offer to pin it.
//
// It sets what StorageProviderSyncRootManager.Register does, which
// any user may, see
// https://learn.microsoft.com/en-us/windows/win32/shell/integrate-cloud-storage
func (s *syncRoot) registerShell() error {
	path, sid, err := shellKey(s.root)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	key, _, err := registry.CreateKey(registry.LOCAL_MACHINE, path, registry.SET_VALUE|registry.CREATE_SUB_KEY)
	if err != nil {
		return err
	}
	defer func() { _ = key.Close() }()
	roots, _, err := registry.CreateKey(key, "UserSyncRoots", registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer func() { _ = roots.Close() }()
	return errors.Join(
		key.SetDWordValue("Flags", shellFlags),
		key.SetExpandStringValue("DisplayNameResource", providerName+" "+fs.ConfigString(s.f)),
		key.SetExpandStringValue("IconResource", exe+",0"),
		roots.SetStringValue(sid, s.root),
	)
}

// Unregister stops the folder root being a sync root.
//
// This removes the placeholders in it which have no data.
func Unregister(root string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return err
	}
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return err
	}
	provider, _, err := registration(p)
	if err != nil {
		return err
	}
	if provider != providerName {
		return fmt.Errorf("in use by %s", provider)
	}
	if err = cfapi.CfUnregisterSyncRoot(p); err != nil {
		return err
	}
	key, _, err := shellKey(root)
	if err != nil {
		return err
	}
	_ = registry.DeleteKey(registry.LOCAL_MACHINE, key+`\UserSyncRoots`)
	if err = registry.DeleteKey(registry.LOCAL_MACHINE, key); errors.Is(err, registry.ErrNotExist) {
		err = nil
	}
	return err
}

// wait blocks until the sync root can't carry on, returning the reason.
func (s *syncRoot) wait() error {
	select {
	case err := <-s.fatal:
		return err
	case <-s.ctx.Done():
		return nil
	}
}

// close stops showing the remote. It leaves the folder as it is.
func (s *syncRoot) close() {
	s.closed.Do(func() {
		s.cancel()
		s.disconnect()
		_ = windows.SetEvent(s.watch.stop)
		s.wg.Wait()
		s.watch.close()
	})
}

// abs returns the absolute path of path, which is relative to the folder.
func (s *syncRoot) abs(path string) string {
	return filepath.Join(s.root, path)
}

// remote returns the path on the remote of path, which is relative
// to the folder.
func (s *syncRoot) remote(path string) string {
	return encoder.OS.ToStandardPath(filepath.ToSlash(path))
}

// localName returns the name in the folder of the remote entry.
func localName(entry fs.DirEntry) string {
	return encoder.OS.FromStandardName(path.Base(entry.Remote()))
}

// relative returns the path relative to the folder of callbackPath,
// which is a path relative to the volume as passed to callbacks.
func (s *syncRoot) relative(callbackPath string) (string, error) {
	if len(callbackPath) >= len(s.prefix) && strings.EqualFold(callbackPath[:len(s.prefix)], s.prefix) {
		rest := callbackPath[len(s.prefix):]
		if rest == "" {
			return "", nil
		}
		if rest[0] == '\\' {
			return rest[1:], nil
		}
	}
	return "", fmt.Errorf("%q isn't in %q", callbackPath, s.root)
}

// included reports whether the filters let the path on the remote be synced.
func (s *syncRoot) included(remote string, isDir bool) bool {
	fi := filter.GetConfig(s.ctx)
	if !isDir {
		return fi.IncludeRemote(remote)
	}
	include, err := fi.IncludeDirectory(s.ctx, s.f)(remote)
	return include && err == nil
}

// noteChanged records that we have just changed path on the remote.
//
// A listing of the remote made before the change, or one which
// doesn't show it yet, can't be used to decide what to do with path.
func (s *syncRoot) noteChanged(path string) {
	s.mu.Lock()
	s.changed[path] = time.Now()
	s.mu.Unlock()
}

// changedSince reports whether we changed path on the remote too
// recently for a listing started at listed to be trusted.
func (s *syncRoot) changedSince(path string, listed time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed[path].Add(changeGrace).After(listed)
}

// parent returns the directory which path is in.
func parent(path string) string {
	if dir := filepath.Dir(path); dir != "." {
		return dir
	}
	return ""
}

// dirLock serialises the refreshes of a directory.
type dirLock struct {
	sync.Mutex
	users int
}

// lockDir locks the directory dir, returning a function to unlock it.
func (s *syncRoot) lockDir(dir string) (unlock func()) {
	key := strings.ToLower(dir)
	s.mu.Lock()
	l := s.dirLocks[key]
	if l == nil {
		l = new(dirLock)
		s.dirLocks[key] = l
	}
	l.users++
	s.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		s.mu.Lock()
		if l.users--; l.users == 0 {
			delete(s.dirLocks, key)
		}
		s.mu.Unlock()
	}
}

// isNotFound reports whether err means a file or directory doesn't
// exist on the remote.
func isNotFound(err error) bool {
	return errors.Is(err, fs.ErrorObjectNotFound) || errors.Is(err, fs.ErrorDirNotFound)
}
