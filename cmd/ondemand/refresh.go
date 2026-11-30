//go:build windows && (amd64 || arm64)

package ondemand

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/list"
	"github.com/rclone/rclone/lib/cfapi"
	"github.com/rclone/rclone/lib/encoder"
	"golang.org/x/sys/windows"
)

// changeGrace is how long a listing of the remote may take to show a
// change we made to the remote.
const changeGrace = 30 * time.Second

// refresh reads the directory dir from the remote and makes the
// folder match it.
//
// It leaves alone what has changed in the folder and isn't on the
// remote yet, and syncs that instead.
func (s *syncRoot) refresh(ctx context.Context, dir string) error {
	defer s.lockDir(dir)()
	listed := time.Now()
	entries, err := list.DirSorted(ctx, s.f, false, s.remote(dir))
	if errors.Is(err, fs.ErrorDirNotFound) {
		// A directory made in the folder needn't exist on the remote
		err = nil
	}
	if err != nil {
		return err
	}
	locals, err := os.ReadDir(s.abs(dir))
	if err != nil {
		return err
	}
	missing := make(map[string]os.DirEntry, len(locals))
	for _, local := range locals {
		missing[strings.ToLower(local.Name())] = local
	}
	// Comparing sizes and times saves opening each file to read its identity
	compareTimes := !s.f.Features().SlowModTime && s.f.Precision() != fs.ModTimeNotSupported
	var create []newPlaceholder
	for _, entry := range entries {
		name := localName(entry)
		path := filepath.Join(dir, name)
		o, isFile := entry.(fs.Object)
		local, found := missing[strings.ToLower(name)]
		delete(missing, strings.ToLower(name))
		switch {
		case s.changedSince(path, listed):
			continue
		case isFile && o.Size() < 0:
			fs.Debugf(path, "Not showing as its size is unknown")
			continue
		case !found:
		case local.IsDir() == isFile:
			s.remove(path, local.IsDir())
			if _, err := os.Lstat(s.abs(path)); !os.IsNotExist(err) {
				continue
			}
		default:
			if info, err := local.Info(); !isFile || !compareTimes || err != nil || info.Size() != o.Size() || fileTime(info.ModTime()) != fileTime(o.ModTime(ctx)) {
				s.update(ctx, path, entry)
			}
			continue
		}
		create = append(create, newPlaceholder{name: name, identity: identityOf(ctx, entry), metadata: metadata(ctx, entry)})
	}
	for _, local := range missing {
		if path := filepath.Join(dir, local.Name()); !s.changedSince(path, listed) {
			s.remove(path, local.IsDir())
		}
	}
	errs, err := createPlaceholders(s.abs(dir), create)
	if err != nil {
		return err
	}
	for i, err := range errs {
		// A file of the same name may have been made in the folder meanwhile
		if err != nil && !errors.Is(err, windows.ERROR_FILE_EXISTS) && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			fs.Errorf(filepath.Join(dir, create[i].name), "Failed to create placeholder: %v", err)
		}
	}
	s.mu.Lock()
	s.refreshed[dir] = time.Now()
	s.mu.Unlock()
	return nil
}

// update makes the file or directory at path match entry on the
// remote, which is of the same type.
func (s *syncRoot) update(ctx context.Context, path string, entry fs.DirEntry) {
	access, share := uint32(accessExclusive), uint32(shareRead)
	_, isFile := entry.(fs.Object)
	if !isFile {
		access, share = accessAttributes, shareAll
	}
	h, err := openFile(s.abs(path), access, share)
	if err != nil {
		if !isBusy(err) && !isGone(err) {
			fs.Errorf(path, "Failed to open: %v", err)
		}
		return
	}
	defer closeHandle(h)
	attributes, _, err := stat(h)
	var p *placeholder
	if err == nil {
		p, err = placeholderInfo(h)
	}
	identity := identityOf(ctx, entry)
	switch {
	case err != nil:
	case p == nil || !p.inSync:
		s.syncSoon(path, 0)
	case p.identity == identity:
	case isFile:
		m := metadata(ctx, entry)
		err = replacePlaceholder(h, p.pin, &m, identity, cfapi.CF_UPDATE_FLAG_VERIFY_IN_SYNC)
		if err == nil {
			fs.Debugf(path, "Updated from the remote")
		}
	case isDehydrated(attributes):
		err = updatePlaceholder(h, nil, identity, cfapi.CF_UPDATE_FLAG_MARK_IN_SYNC|cfapi.CF_UPDATE_FLAG_ENABLE_ON_DEMAND_POPULATION)
	default:
		err = updatePlaceholder(h, nil, identity, cfapi.CF_UPDATE_FLAG_MARK_IN_SYNC|cfapi.CF_UPDATE_FLAG_DISABLE_ON_DEMAND_POPULATION)
	}
	if err != nil && !isBusy(err) {
		fs.Errorf(path, "Failed to update from the remote: %v", err)
	}
}

// remove removes the file or directory at path from the folder as it
// isn't on the remote.
//
// It keeps what has changed in the folder and isn't on the remote
// yet, and syncs that instead.
func (s *syncRoot) remove(path string, isDir bool) {
	if !s.included(s.remote(path), isDir) {
		return
	}
	abs := s.abs(path)
	access, share := uint32(windows.DELETE|accessExclusive), uint32(shareRead)
	if isDir {
		access, share = windows.FILE_READ_ATTRIBUTES, shareAll
	}
	h, err := openFile(abs, access, share)
	if err != nil {
		if !isBusy(err) && !isGone(err) {
			fs.Errorf(path, "Failed to open: %v", err)
		}
		return
	}
	p, err := placeholderInfo(h)
	if err == nil && !isDir && p != nil && p.inSync {
		err = deleteFile(h)
		if err == nil {
			fs.Debugf(path, "Removed as it was deleted from the remote")
		}
	}
	closeHandle(h)
	switch {
	case err != nil:
		fs.Errorf(path, "Failed to remove: %v", err)
		return
	case p == nil || !isDir && !p.inSync:
		s.syncSoon(path, 0)
		return
	case !isDir:
		return
	case p.identity == identityLocalDir && !s.f.Features().CanHaveEmptyDirectories:
		return
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		fs.Errorf(path, "Failed to read directory: %v", err)
		return
	}
	for _, entry := range entries {
		s.remove(filepath.Join(path, entry.Name()), entry.IsDir())
	}
	// This fails if anything in the directory was kept
	if os.Remove(abs) == nil {
		fs.Debugf(path, "Removed as it was deleted from the remote")
	}
}

// refreshSoon arranges for the directory dir to be read from the
// remote again, if it is in use.
func (s *syncRoot) refreshSoon(dir string) {
	s.mu.Lock()
	s.stale[dir] = true
	s.mu.Unlock()
	s.syncSoon(dir, 0)
}

// remoteChanged is called when the remote reports that the path on
// it has changed.
func (s *syncRoot) remoteChanged(remote string, entryType fs.EntryType) {
	path := filepath.FromSlash(encoder.OS.FromStandardPath(remote))
	if entryType == fs.EntryDirectory {
		s.refreshSoon(path)
	}
	if path != "" {
		s.refreshSoon(parent(path))
	}
}

// expire makes Windows ask for the entries of the directory dir when
// it is next used.
func (s *syncRoot) expire(dir string) {
	h, err := openFile(s.abs(dir), accessAttributes, shareAll)
	if err != nil {
		return
	}
	defer closeHandle(h)
	attributes, _, err := stat(h)
	if err == nil && !isDehydrated(attributes) {
		err = setPopulated(h, false)
	}
	if err != nil && !errors.Is(err, windows.ERROR_NOT_A_CLOUD_FILE) {
		fs.Errorf(dir, "Failed to expire directory: %v", err)
	}
}

// expireLoop expires directories which were read from the remote
// longer than --dir-cache-time ago, and forgets what is out of date.
func (s *syncRoot) expireLoop() {
	dirCacheTime := time.Duration(s.opt.DirCacheTime)
	ticker := time.NewTicker(min(max(dirCacheTime/10, 100*time.Millisecond), time.Minute))
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
		now := time.Now()
		var expired []string
		s.mu.Lock()
		for dir, t := range s.refreshed {
			if now.Sub(t) > dirCacheTime {
				expired = append(expired, dir)
				delete(s.refreshed, dir)
			}
		}
		for path, in := range s.intents {
			if !in.expires.IsZero() && now.After(in.expires) {
				delete(s.intents, path)
			}
		}
		for path, t := range s.changed {
			if now.Sub(t) > time.Hour {
				delete(s.changed, path)
			}
		}
		s.mu.Unlock()
		for _, dir := range expired {
			s.expire(dir)
			// A pinned directory is kept up to date
			s.syncSoon(dir, 0)
		}
	}
}
