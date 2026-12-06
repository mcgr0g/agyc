//go:build darwin || linux

package installer

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func inspectLink(path string) (installation, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return installation{}, err
	}
	if before.Mode()&os.ModeSymlink == 0 {
		return installation{}, errConflict
	}
	id := linkIdentity(before)
	target, err := os.Readlink(path)
	if err != nil {
		return installation{}, err
	}
	after, err := os.Lstat(path)
	if err != nil || after.Mode()&os.ModeSymlink == 0 || id != linkIdentity(after) {
		return installation{}, errConflict
	}
	return installation{Target: []byte(target), Identity: id}, nil
}

func openRecord(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func validRecordedTarget(target []byte) bool {
	return filepath.IsAbs(string(target))
}
