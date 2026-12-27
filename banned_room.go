package main

import (
	"cmp"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// databaseDir is where SQLite keeps the -wal of the database at db: beside the
// file a symlink leads to.
func databaseDir(db string) (string, error) {
	path, err := filepath.EvalSymlinks(db)
	return filepath.Dir(path), err
}

// checkRoom says how much free room clearing the deleted names of the database
// in dir needs and where, and fails when a file system has less: beside bytes
// in dir and temp in SQLite's temporary directory, both of them where the two
// are on one file system. free is what a directory's file system has.
func checkRoom(dir string, beside, temp int64, free func(dir string) (int64, error), log *slog.Logger) error {
	type room struct {
		dirs []string
		need int64
	}
	rooms := []room{{[]string{dir}, beside}, {[]string{sqliteTempDir()}, temp}}
	same, err := sameFileSystem(rooms[0].dirs[0], rooms[1].dirs[0])
	if err != nil {
		return err
	}
	if same {
		rooms = []room{{append(rooms[0].dirs, rooms[1].dirs...), beside + temp}}
	}
	var short error
	for _, r := range rooms {
		dirs := strings.Join(r.dirs, " and ")
		n, err := free(r.dirs[0])
		if err != nil {
			return fmt.Errorf("free room in %s: %w", dirs, err)
		}
		log.Info("free room needed to clear the deleted names", "directories", dirs, "need_bytes", r.need, "free_bytes", n)
		if n < r.need {
			short = cmp.Or(short, fmt.Errorf("not enough free room in %s: %d bytes needed, %d free", dirs, r.need, n))
		}
	}
	return short
}

// freeRoom is how many bytes the file system of dir lets this process write.
func freeRoom(dir string) (int64, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return 0, err
	}
	return int64(fs.Bavail) * int64(fs.Bsize), nil
}

// sqliteTempDir is the directory SQLite writes a VACUUM's copy to, chosen as
// its unixTempFileDir chooses it: the first of these that is a directory it
// may write, or else the working directory.
func sqliteTempDir() string {
	for _, dir := range []string{os.Getenv("SQLITE_TMPDIR"), os.Getenv("TMPDIR"), "/var/tmp", "/usr/tmp", "/tmp"} {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() && unix.Access(dir, unix.W_OK|unix.X_OK) == nil {
			return dir
		}
	}
	dir, err := filepath.Abs(".")
	if err != nil {
		return "."
	}
	return dir
}

func sameFileSystem(a, b string) (bool, error) {
	var devs [2]any
	for i, dir := range []string{a, b} {
		fi, err := os.Stat(dir)
		if err != nil {
			return false, err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return false, fmt.Errorf("%s: no device", dir)
		}
		devs[i] = st.Dev
	}
	return devs[0] == devs[1], nil
}
