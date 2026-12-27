package sniff

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"sarak.sh/mikluko/sniffarr/internal/rules"
)

// BannedSeeds returns how many torrents of the seed directory dir are
// rules.Banned, or with remove, how many of them it deleted the info and data of.
// It reads the info kept of each, listed in the seeder's state or not.
func BannedSeeds(dir string, remove bool) (int, error) {
	infos := filepath.Join(dir, "info")
	entries, err := os.ReadDir(infos)
	if errors.Is(err, fs.ErrNotExist) {
		_, err = os.Stat(dir)
		return 0, err
	}
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, e := range entries {
		info, err := os.ReadFile(filepath.Join(infos, e.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		reason, err := judgeInfo(info)
		if err != nil {
			errs = append(errs, err)
		}
		if reason != rules.Banned {
			continue
		}
		if remove {
			// The info goes last: without it the data would not be found again.
			err := os.RemoveAll(filepath.Join(dir, "data", e.Name()))
			if err == nil {
				err = os.Remove(filepath.Join(infos, e.Name()))
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
		}
		n++
	}
	return n, errors.Join(errs...)
}
