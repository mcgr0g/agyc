package installer

import (
	"encoding/binary"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

func inspectLink(path string) (installation, error) {
	fd, err := openObject(path, 0)
	if err != nil {
		return installation{}, err
	}
	defer windows.CloseHandle(fd)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(fd, &info); err != nil {
		return installation{}, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		return installation{}, errConflict
	}
	var raw [windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE]byte
	var size uint32
	if err := windows.DeviceIoControl(fd, windows.FSCTL_GET_REPARSE_POINT, nil, 0, &raw[0], uint32(len(raw)), &size, nil); err != nil {
		return installation{}, err
	}
	if size < 20 || size > uint32(len(raw)) || binary.LittleEndian.Uint32(raw[:4]) != windows.IO_REPARSE_TAG_SYMLINK {
		return installation{}, errConflict
	}
	index := uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)
	// Preserve the raw reparse data; os.Readlink normalizes Windows paths.
	return installation{Target: raw[:size], Identity: identity{uint64(info.VolumeSerialNumber), index, int64(info.CreationTime.HighDateTime), int64(info.CreationTime.LowDateTime)}}, nil
}

func openRecord(path string) (*os.File, error) {
	fd, err := openObject(path, windows.GENERIC_READ)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(fd, &info); err != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		windows.CloseHandle(fd)
		return nil, errConflict
	}
	return os.NewFile(uintptr(fd), path), nil
}

func openObject(path string, access uint32) (windows.Handle, error) {
	name, err := windowsPath(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

func publishNew(from, to string) error {
	src, err := windowsPath(from)
	if err != nil {
		return err
	}
	dest, err := windowsPath(to)
	if err != nil {
		return err
	}
	return windows.MoveFile(src, dest)
}

func windowsPath(path string) (*uint16, error) {
	if len(path) >= 248 && !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if tail, ok := strings.CutPrefix(path, `\\`); ok {
			path = `\\?\UNC\` + tail
		} else {
			path = `\\?\` + path
		}
	}
	return windows.UTF16PtrFromString(path)
}

func validRecordedTarget(target []byte) bool {
	return len(target) >= 20 && len(target) <= windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE &&
		binary.LittleEndian.Uint32(target[:4]) == windows.IO_REPARSE_TAG_SYMLINK
}
