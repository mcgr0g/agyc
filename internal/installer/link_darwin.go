package installer

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func linkIdentity(info os.FileInfo) identity {
	st := info.Sys().(*syscall.Stat_t)
	return identity{uint64(st.Dev), st.Ino, st.Birthtimespec.Sec, st.Birthtimespec.Nsec}
}

func publishNew(from, to string) error {
	return unix.RenamexNp(from, to, unix.RENAME_EXCL)
}
