//go:build darwin || linux

package backup

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func openBackupFile(path string) (*os.File, error) {
	// A replaced path must not follow a symlink or block on opening a FIFO.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func backupFileSingleLink(_ *os.File, info os.FileInfo) bool {
	return info.Sys().(*syscall.Stat_t).Nlink == 1
}
