package backup

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

func publishDirectory(from, to string) error {
	src, err := backupWindowsPath(from)
	if err != nil {
		return err
	}
	dest, err := backupWindowsPath(to)
	if err != nil {
		return err
	}
	return windows.MoveFile(src, dest)
}

func openBackupFile(path string) (*os.File, error) {
	name, err := backupWindowsPath(path)
	if err != nil {
		return nil, err
	}
	fd, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func backupFileSingleLink(file *os.File, _ os.FileInfo) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info) == nil && info.NumberOfLinks == 1
}

func backupWindowsPath(path string) (*uint16, error) {
	// Like Go's os package, use an extended-length prefix for long absolute paths.
	if len(path) >= 248 && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if tail, ok := strings.CutPrefix(path, `\\`); ok {
			path = `\\?\UNC\` + tail
		} else {
			path = `\\?\` + path
		}
	}
	return windows.UTF16PtrFromString(path)
}
