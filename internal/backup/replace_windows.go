package backup

import (
	"errors"

	"golang.org/x/sys/windows"
)

var errRestoreSharing = errors.New("не удалось заменить agy: файл заблокирован; закройте работающие экземпляры и повторите запуск")

func replaceExecutable(from, to string) error {
	src, err := backupWindowsPath(from)
	if err != nil {
		return errRestoreReplace
	}
	dest, err := backupWindowsPath(to)
	if err != nil {
		return errRestoreReplace
	}
	err = windows.MoveFileEx(src, dest, windows.MOVEFILE_REPLACE_EXISTING)
	if isRestoreSharingError(err) || (errors.Is(err, windows.ERROR_ACCESS_DENIED) && restoreTargetSharingDenied(dest)) {
		return errRestoreSharing
	}
	if err != nil {
		return errRestoreReplace
	}
	return nil
}

func isRestoreSharingError(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

func restoreTargetSharingDenied(path *uint16) bool {
	// MoveFileEx can report access denied for a destination opened without delete sharing.
	handle, err := windows.CreateFile(path, windows.DELETE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err == nil {
		windows.CloseHandle(handle)
	}
	return isRestoreSharingError(err)
}
