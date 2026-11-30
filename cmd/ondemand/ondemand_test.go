//go:build windows && (amd64 || arm64)

package ondemand

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/operations"
	"github.com/rclone/rclone/fs/walk"
	"github.com/rclone/rclone/fstest"
	"github.com/rclone/rclone/lib/random"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// TestMain drives the tests
func TestMain(m *testing.M) {
	fstest.TestMain(m)
}

var (
	t1 = fstest.Time("2001-02-03T04:05:06.499999999Z")
	t2 = fstest.Time("2011-12-25T12:59:59.123456789Z")
	t3 = fstest.Time("2015-06-07T08:09:10Z")
)

// run shows the remote of a test in a folder.
type run struct {
	*fstest.Run
	t   *testing.T
	ctx context.Context
	dir string // the folder
	opt Options
	s   *syncRoot
}

// newRun returns a run which hasn't been started.
func newRun(t *testing.T) *run {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	r := &run{
		Run: fstest.NewRun(t),
		t:   t,
		ctx: context.Background(),
		dir: filepath.Join(dir, "folder"),
		opt: Options{
			DirCacheTime: fs.Duration(time.Hour),
			WriteBack:    fs.Duration(100 * time.Millisecond),
		},
	}
	t.Cleanup(func() {
		r.stop()
		_ = Unregister(r.dir)
	})
	return r
}

// start starts showing the remote in the folder.
func (r *run) start() {
	s, err := newSyncRoot(r.ctx, r.Fremote, r.dir, &r.opt)
	require.NoError(r.t, err)
	r.s = s
}

// stop stops showing the remote in the folder.
func (r *run) stop() {
	if r.s != nil {
		r.s.close()
		r.s = nil
	}
}

// path returns the path in the folder of name on the remote.
func (r *run) path(name string) string {
	return filepath.Join(r.dir, filepath.FromSlash(name))
}

// user runs a command line as a user of the folder would, in another
// process, as Windows doesn't call back for what the process which
// serves the folder does to it.
//
// Each %s in format is replaced by the path of one of names, which
// are in the folder unless they are absolute.
func (r *run) user(format string, names ...string) (string, error) {
	paths := make([]any, len(names))
	for i, name := range names {
		if !filepath.IsAbs(name) {
			name = r.path(name)
		}
		paths[i] = `"` + name + `"`
	}
	c := exec.Command("cmd")
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: "cmd /c " + fmt.Sprintf(format, paths...)}
	out, err := c.CombinedOutput()
	return string(out), err
}

// mustUser is like user but fails the test if the command fails.
func (r *run) mustUser(format string, names ...string) string {
	r.t.Helper()
	out, err := r.user(format, names...)
	require.NoError(r.t, err, out)
	return out
}

// list returns the names which a user sees in the directory dir.
func (r *run) list(dir string) []string {
	out, _ := r.user("dir /b %s", dir)
	names := strings.Fields(out)
	if strings.Contains(out, "File Not Found") {
		names = nil
	}
	slices.Sort(names)
	return names
}

// wait waits for check to return no error.
func (r *run) wait(what string, check func() error) {
	r.t.Helper()
	var err error
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if err = check(); err == nil {
			return
		}
	}
	require.NoError(r.t, err, what)
}

// check returns an error unless name is a placeholder which is in
// sync, and whose data is missing from the disk if dehydrated is set
// or all on it if not.
func (r *run) check(name string, dehydrated bool) error {
	h, err := openFile(r.path(name), windows.FILE_READ_ATTRIBUTES, shareAll)
	if err != nil {
		return err
	}
	defer closeHandle(h)
	attributes, _, err := stat(h)
	if err != nil {
		return err
	}
	p, err := placeholderInfo(h)
	switch {
	case err != nil:
		return err
	case p == nil:
		return fmt.Errorf("%s isn't a placeholder", name)
	case !p.inSync:
		return fmt.Errorf("%s isn't in sync", name)
	case isDehydrated(attributes) != dehydrated:
		return fmt.Errorf("%s has attributes %#x, want dehydrated %v", name, attributes, dehydrated)
	}
	return nil
}

// waitInSync waits for check to return no error for name.
func (r *run) waitInSync(name string, dehydrated bool) {
	r.t.Helper()
	r.wait("waiting for "+name, func() error {
		return r.check(name, dehydrated)
	})
}

// item returns the item the remote should have for the file at name
// in the folder, which has the content given.
func (r *run) item(name, content string) fstest.Item {
	r.t.Helper()
	info, err := os.Stat(r.path(name))
	require.NoError(r.t, err)
	return fstest.NewItem(name, content, info.ModTime())
}

// waitRemote waits for the remote to have just the directories and
// files given.
func (r *run) waitRemote(dirs []string, items ...fstest.Item) {
	r.t.Helper()
	want := map[string]int64{}
	for _, dir := range dirs {
		want[dir] = -1
	}
	for _, item := range items {
		want[item.Path] = item.Size
	}
	r.wait("waiting for the remote", func() error {
		objs, gotDirs, err := walk.GetAll(context.Background(), r.Fremote, "", true, -1)
		if err != nil && !errors.Is(err, fs.ErrorDirNotFound) {
			return err
		}
		got := map[string]int64{}
		for _, dir := range gotDirs {
			got[dir.Remote()] = -1
		}
		for _, o := range objs {
			got[o.Remote()] = o.Size()
		}
		if !maps.Equal(got, want) {
			return fmt.Errorf("remote has %v, want %v", got, want)
		}
		return nil
	})
	if dirs == nil {
		dirs = []string{}
	}
	r.CheckRemoteListing(r.t, items, dirs)
}

// read returns the content of the file at name in the folder.
func (r *run) read(name string) string {
	r.t.Helper()
	content, err := os.ReadFile(r.path(name))
	require.NoError(r.t, err)
	return string(content)
}

func TestList(t *testing.T) {
	r := newRun(t)
	file1 := r.WriteObject(r.ctx, "one.txt", "one", t1)
	file2 := r.WriteObject(r.ctx, "sub/two.txt", "two two", t2)
	r.start()

	assert.Equal(t, []string{"one.txt", "sub"}, r.list(""))
	assert.Equal(t, []string{"two.txt"}, r.list("sub"))
	assert.NoError(t, r.check("one.txt", true))
	assert.NoError(t, r.check("sub/two.txt", true))
	info, err := os.Stat(r.path("sub/two.txt"))
	require.NoError(t, err)
	assert.Equal(t, int64(7), info.Size())
	fstest.AssertTimeEqualWithPrecision(t, "sub/two.txt", t2, info.ModTime(), r.Precision)
	r.waitRemote([]string{"sub"}, file1, file2)
}

func TestRead(t *testing.T) {
	r := newRun(t)
	content := random.String(3<<20 + 123)
	r.WriteObject(r.ctx, "big.bin", content, t1)
	r.WriteObject(r.ctx, "small.txt", "small", t1)
	r.start()
	require.Equal(t, []string{"big.bin", "small.txt"}, r.list(""))

	in, err := os.Open(r.path("big.bin"))
	require.NoError(t, err)
	buf := make([]byte, 1000)
	_, err = in.ReadAt(buf, 2<<20+7)
	require.NoError(t, err)
	assert.Equal(t, content[2<<20+7:][:1000], string(buf))
	require.NoError(t, in.Close())

	out := filepath.Join(t.TempDir(), "copy.bin")
	r.mustUser("copy /b %s %s", "big.bin", out)
	got, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.True(t, content == string(got), "copy of big.bin differs")
	r.waitInSync("big.bin", false)

	assert.Equal(t, "small", r.mustUser("type %s", "small.txt"))
	r.waitInSync("small.txt", false)
}

func TestRemoteChanges(t *testing.T) {
	r := newRun(t)
	r.opt.DirCacheTime = fs.Duration(time.Second)
	r.WriteObject(r.ctx, "changed.txt", "before", t1)
	r.WriteObject(r.ctx, "deleted.txt", "deleted", t1)
	r.WriteObject(r.ctx, "sub/deleted.txt", "deleted", t1)
	r.start()
	require.Equal(t, []string{"changed.txt", "deleted.txt", "sub"}, r.list(""))
	require.Equal(t, []string{"deleted.txt"}, r.list("sub"))
	assert.Equal(t, "before", r.read("changed.txt"))
	r.waitInSync("changed.txt", false)

	r.WriteObject(r.ctx, "changed.txt", "after it changed", t2)
	r.WriteObject(r.ctx, "added/new.txt", "new", t2)
	o, err := r.Fremote.NewObject(r.ctx, "deleted.txt")
	require.NoError(t, err)
	require.NoError(t, o.Remove(r.ctx))
	require.NoError(t, operations.Purge(r.ctx, r.Fremote, "sub"))

	want := []string{"added", "changed.txt"}
	r.wait("waiting for the changes to show", func() error {
		if got := r.list(""); !slices.Equal(got, want) {
			return fmt.Errorf("folder has %v, want %v", got, want)
		}
		return nil
	})
	assert.NoError(t, r.check("changed.txt", true))
	assert.Equal(t, "after it changed", r.read("changed.txt"))
	assert.Equal(t, []string{"new.txt"}, r.list("added"))
}

func TestUpload(t *testing.T) {
	r := newRun(t)
	r.start()

	r.mustUser("echo new>%s", "new.txt")
	r.waitInSync("new.txt", false)
	r.waitRemote(nil, r.item("new.txt", "new\r\n"))

	r.mustUser("echo more>>%s", "new.txt")
	r.waitInSync("new.txt", false)
	file1 := r.item("new.txt", "new\r\nmore\r\n")
	r.waitRemote(nil, file1)

	r.mustUser("mkdir %s", "dir/sub")
	r.mustUser("echo deep>%s", "dir/sub/deep.txt")
	r.waitInSync("dir/sub/deep.txt", false)
	file2 := r.item("dir/sub/deep.txt", "deep\r\n")
	r.waitRemote([]string{"dir", "dir/sub"}, file1, file2)

	r.stop()
	require.NoError(t, os.WriteFile(r.path("offline.txt"), []byte("offline"), 0666))
	r.start()
	r.waitInSync("offline.txt", false)
	r.waitRemote([]string{"dir", "dir/sub"}, file1, file2, r.item("offline.txt", "offline"))
}

func TestModify(t *testing.T) {
	r := newRun(t)
	r.WriteObject(r.ctx, "file.txt", "remote", t1)
	file2 := r.WriteObject(r.ctx, "touched.txt", "touched", t1)
	r.start()
	require.Equal(t, []string{"file.txt", "touched.txt"}, r.list(""))

	r.mustUser("echo local>>%s", "file.txt")
	r.waitInSync("file.txt", false)
	file1 := r.item("file.txt", "remotelocal\r\n")
	r.waitRemote(nil, file1, file2)

	out, err := exec.Command("powershell", "-NoProfile", "-Command", "(Get-Item '"+r.path("touched.txt")+"').LastWriteTimeUtc = [DateTime]::new(2015,6,7,8,9,10,[DateTimeKind]::Utc)").CombinedOutput()
	require.NoError(t, err, string(out))
	r.waitInSync("touched.txt", true)
	file2.ModTime = t3
	r.waitRemote(nil, file1, file2)
}

func TestRename(t *testing.T) {
	r := newRun(t)
	file1 := r.WriteObject(r.ctx, "one.txt", "one", t1)
	file2 := r.WriteObject(r.ctx, "sub/two.txt", "two", t2)
	r.start()
	require.Equal(t, []string{"one.txt", "sub"}, r.list(""))
	require.Equal(t, []string{"two.txt"}, r.list("sub"))

	r.mustUser("ren %s renamed.txt", "one.txt")
	file1.Path = "renamed.txt"
	r.waitRemote([]string{"sub"}, file1, file2)
	r.waitInSync("renamed.txt", true)

	r.mustUser("move %s %s", "renamed.txt", "sub/moved.txt")
	file1.Path = "sub/moved.txt"
	r.waitRemote([]string{"sub"}, file1, file2)
	r.waitInSync("sub/moved.txt", true)

	r.mustUser("ren %s dir", "sub")
	file1.Path = "dir/moved.txt"
	file2.Path = "dir/two.txt"
	r.waitRemote([]string{"dir"}, file1, file2)
	assert.Equal(t, "one", r.read("dir/moved.txt"))
}

func TestDelete(t *testing.T) {
	r := newRun(t)
	r.WriteObject(r.ctx, "one.txt", "one", t1)
	file2 := r.WriteObject(r.ctx, "sub/two.txt", "two", t2)
	file3 := r.WriteObject(r.ctx, "sub/deep/three.txt", "three", t2)
	file4 := r.WriteObject(r.ctx, "keep.txt", "keep", t1)
	r.start()
	require.Equal(t, []string{"keep.txt", "one.txt", "sub"}, r.list(""))

	r.mustUser("del %s", "one.txt")
	r.waitRemote([]string{"sub", "sub/deep"}, file2, file3, file4)

	r.mustUser("rmdir /s /q %s", "sub")
	r.waitRemote(nil, file4)
	assert.Equal(t, []string{"keep.txt"}, r.list(""))
}

func TestMoveOut(t *testing.T) {
	r := newRun(t)
	r.WriteObject(r.ctx, "one.txt", "one", t1)
	r.WriteObject(r.ctx, "sub/two.txt", "two", t2)
	file3 := r.WriteObject(r.ctx, "keep.txt", "keep", t1)
	r.start()
	require.Equal(t, []string{"keep.txt", "one.txt", "sub"}, r.list(""))
	outside := filepath.Dir(r.dir)

	r.mustUser("move %s %s", "one.txt", filepath.Join(outside, "one.txt"))
	content, err := os.ReadFile(filepath.Join(outside, "one.txt"))
	require.NoError(t, err)
	assert.Equal(t, "one", string(content))

	r.mustUser("move %s %s", "sub", filepath.Join(outside, "sub"))
	content, err = os.ReadFile(filepath.Join(outside, "sub", "two.txt"))
	require.NoError(t, err)
	assert.Equal(t, "two", string(content))

	r.waitRemote(nil, file3)
}

func TestConflict(t *testing.T) {
	r := newRun(t)
	r.WriteObject(r.ctx, "file.txt", "original", t1)
	r.start()
	require.Equal(t, []string{"file.txt"}, r.list(""))
	require.Equal(t, "original", r.read("file.txt"))

	file1 := r.WriteObject(r.ctx, "file.txt", "changed on the remote", t2)
	r.mustUser("echo changed in the folder>>%s", "file.txt")

	var conflict string
	r.wait("waiting for the conflict to be found", func() error {
		matches, err := filepath.Glob(r.path("file.conflict-*.txt"))
		if err != nil || len(matches) != 1 {
			return fmt.Errorf("found conflicts %v: %v", matches, err)
		}
		conflict = filepath.Base(matches[0])
		return r.check(conflict, false)
	})
	r.waitRemote(nil, file1, r.item(conflict, "originalchanged in the folder\r\n"))
	r.waitInSync("file.txt", true)
	assert.Equal(t, "changed on the remote", r.read("file.txt"))
}

func TestPin(t *testing.T) {
	r := newRun(t)
	r.WriteObject(r.ctx, "file.txt", "content", t1)
	r.WriteObject(r.ctx, "sub/deep/file.txt", "deep", t1)
	r.start()
	require.Equal(t, []string{"file.txt", "sub"}, r.list(""))

	r.mustUser("attrib +p %s", "file.txt")
	r.waitInSync("file.txt", false)
	r.mustUser("attrib -p +u %s", "file.txt")
	r.waitInSync("file.txt", true)

	r.mustUser("attrib +p %s", "sub")
	r.waitInSync("sub/deep/file.txt", false)
}

func TestReadOnly(t *testing.T) {
	r := newRun(t)
	r.opt.ReadOnly = true
	file1 := r.WriteObject(r.ctx, "one.txt", "one", t1)
	r.start()
	require.Equal(t, []string{"one.txt"}, r.list(""))

	_, _ = r.user("del %s", "one.txt")
	_, err := r.user("ren %s two.txt", "one.txt")
	assert.Error(t, err)
	r.mustUser("echo new>%s", "new.txt")
	time.Sleep(2 * time.Second)
	assert.Equal(t, []string{"new.txt", "one.txt"}, r.list(""))
	assert.Equal(t, "one", r.read("one.txt"))
	r.waitRemote(nil, file1)
}

func TestFilter(t *testing.T) {
	r := newRun(t)
	fi, err := filter.NewFilter(nil)
	require.NoError(t, err)
	require.NoError(t, fi.AddRule("- *.tmp"))
	r.ctx = filter.ReplaceConfig(r.ctx, fi)
	file1 := r.WriteObject(r.ctx, "one.txt", "one", t1)
	file2 := r.WriteObject(r.ctx, "remote.tmp", "tmp", t1)
	r.start()
	require.Equal(t, []string{"one.txt"}, r.list(""))

	r.mustUser("echo tmp>%s", "local.tmp")
	r.mustUser("echo new>%s", "new.txt")
	r.waitInSync("new.txt", false)
	time.Sleep(time.Second)
	r.waitRemote(nil, file1, file2, r.item("new.txt", "new\r\n"))
}

func TestRestart(t *testing.T) {
	r := newRun(t)
	r.WriteObject(r.ctx, "one.txt", "one", t1)
	r.start()
	require.Equal(t, []string{"one.txt"}, r.list(""))
	require.Equal(t, "one", r.read("one.txt"))
	r.waitInSync("one.txt", false)
	r.stop()

	assert.Equal(t, "one", r.read("one.txt"))
	r.WriteObject(r.ctx, "one.txt", "one changed", t2)
	r.WriteObject(r.ctx, "two.txt", "two", t2)
	r.start()
	assert.Equal(t, []string{"one.txt", "two.txt"}, r.list(""))
	assert.NoError(t, r.check("one.txt", true))
	assert.Equal(t, "one changed", r.read("one.txt"))
}

func TestUnregister(t *testing.T) {
	r := newRun(t)
	r.WriteObject(r.ctx, "one.txt", "one", t1)
	r.WriteObject(r.ctx, "two.txt", "two", t1)
	r.start()
	require.Equal(t, []string{"one.txt", "two.txt"}, r.list(""))
	require.Equal(t, "one", r.read("one.txt"))
	r.waitInSync("one.txt", false)
	key, sid, err := shellKey(r.s.root)
	require.NoError(t, err)
	roots, err := registry.OpenKey(registry.LOCAL_MACHINE, key+`\UserSyncRoots`, registry.QUERY_VALUE)
	require.NoError(t, err)
	root, _, err := roots.GetStringValue(sid)
	require.NoError(t, roots.Close())
	require.NoError(t, err)
	assert.Equal(t, r.s.root, root)
	r.stop()

	require.NoError(t, Unregister(r.dir))
	_, err = registry.OpenKey(registry.LOCAL_MACHINE, key, registry.QUERY_VALUE)
	assert.ErrorIs(t, err, registry.ErrNotExist)
	assert.Equal(t, []string{"one.txt"}, r.list(""))
	assert.Error(t, r.check("one.txt", false))
	assert.Equal(t, "one", r.read("one.txt"))
}
