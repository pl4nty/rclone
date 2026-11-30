//go:build windows && (amd64 || arm64)

// Package ondemand implements the ondemand command, which shows a
// remote in a folder as files which download on demand using the
// Windows Cloud Files API.
package ondemand

import (
	"context"
	"time"

	"github.com/rclone/rclone/cmd"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/flags"
	"github.com/rclone/rclone/lib/atexit"
	"github.com/spf13/cobra"
)

// OptionsInfo describes the Options in use
var OptionsInfo = fs.Options{{
	Name:    "dir_cache_time",
	Default: fs.Duration(5 * time.Minute),
	Help:    "Time to cache directory entries for",
}, {
	Name:    "poll_interval",
	Default: fs.Duration(time.Minute),
	Help:    "Time to wait between polling for changes, must be smaller than dir-cache-time and only on supported remotes (set 0 to disable)",
}, {
	Name:    "write_back",
	Default: fs.Duration(5 * time.Second),
	Help:    "Time to wait after a file was last written before uploading it",
}, {
	Name:    "read_only",
	Default: false,
	Help:    "Only allow read-only access",
}}

// Options contains options for the ondemand command
type Options struct {
	DirCacheTime fs.Duration `config:"dir_cache_time"`
	PollInterval fs.Duration `config:"poll_interval"`
	WriteBack    fs.Duration `config:"write_back"`
	ReadOnly     bool        `config:"read_only"`
}

// Opt is the default set of ondemand options
var Opt Options

var unregister bool

func init() {
	fs.RegisterGlobalOptions(fs.OptionsInfo{Name: "ondemand", Opt: &Opt, Options: OptionsInfo})
	cmdFlags := commandDefinition.Flags()
	flags.AddFlagsFromOptions(cmdFlags, "", OptionsInfo)
	flags.BoolVarP(cmdFlags, &unregister, "unregister", "", false, "Stop using the folder for on-demand files and exit", "")
	cmd.Root.AddCommand(commandDefinition)
}

var commandDefinition = &cobra.Command{
	Use:   "ondemand remote:path /path/to/folder",
	Short: `Show a remote in a folder as files which download on demand.`,
	Long: `Rclone ondemand shows the files of a remote in a folder on Windows.
It uses the Windows Cloud Files API, which is what OneDrive uses for
Files On-Demand, so it needs Windows 10 version 1709 or later and a
folder on an NTFS volume. It needs neither WinFsp nor administrator
rights.

    rclone ondemand remote:path C:\Users\me\Remote

The files in the folder are placeholders. A placeholder takes up no
disk space, and Windows asks rclone for its data when a program opens
it. Windows keeps the downloaded data in the file, so opening it again
reads from the disk. Explorer shows whether a file is on the disk in
its status column.

The command runs until it is stopped. While it isn't running the files
which are on the disk can still be used, and opening the others fails
with "The cloud file provider is not running".

### Directory listings

A directory is read from the remote the first time something lists it
or opens a file in it. Rclone reads it again on the next access after
` + "`--dir-cache-time`" + ` has passed, and straight away if the remote
supports polling for changes and reports one, see
` + "`--poll-interval`" + `. A file which has changed on the remote loses
its downloaded data, and a file which was deleted on the remote is
removed from the folder.

Filter flags apply to the directory listings and to uploads.

### Downloading

A program which reads a file waits for the whole file to download.

"Always keep on this device" downloads a file and keeps it downloaded.
"Free up space" removes the downloaded data of a file.

### Changes made in the folder

New and changed files are uploaded once they have not been written to
for ` + "`--write-back`" + ` and no program has them open for writing.
New directories are created on the remote.

Renaming and moving within the folder is done on the remote before
Windows completes the rename, and the rename fails if the remote
can't do it.

Deleting a file or directory deletes it from the remote, including
when Explorer moves it to the Recycle Bin. Moving it out of the folder
downloads it first and then deletes it from the remote.

If a file changed both in the folder and on the remote, rclone keeps
both. It renames the local file to include ` + "`.conflict-`" + ` and the
time, uploads it under that name, and shows the remote file under the
original name.

Use ` + "`--read-only`" + ` to refuse deletes and renames and to upload
nothing.

### Limitations

Deletes and renames made in the folder while rclone isn't running are
not sent to the remote. The next directory refresh shows the remote's
files again.

Files of unknown size can't be shown.

Empty directories created in the folder aren't stored on remotes which
can't store empty directories, but they stay in the folder.

### Stopping

Stopping the command leaves the folder as it is, ready for the next
run. To stop using the folder for on-demand files use

    rclone ondemand --unregister C:\Users\me\Remote

This removes the placeholders which aren't downloaded and turns the
downloaded ones into ordinary files.
`,
	Annotations: map[string]string{
		"versionIntroduced": "v1.77",
		"groups":            "Filter",
	},
	Run: func(command *cobra.Command, args []string) {
		if unregister {
			cmd.CheckArgs(1, 1, command, args)
			cmd.Run(false, false, command, func() error {
				return Unregister(args[0])
			})
			return
		}
		cmd.CheckArgs(2, 2, command, args)
		f := cmd.NewFsDir(args)
		cmd.Run(false, true, command, func() error {
			s, err := newSyncRoot(context.Background(), f, args[1], &Opt)
			if err != nil {
				return err
			}
			fnHandle := atexit.Register(s.close)
			defer atexit.Unregister(fnHandle)
			defer s.close()
			return s.wait()
		})
	},
}
