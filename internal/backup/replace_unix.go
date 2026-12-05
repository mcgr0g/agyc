//go:build darwin || linux

package backup

import "os"

func replaceExecutable(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return errRestoreReplace
	}
	return nil
}
