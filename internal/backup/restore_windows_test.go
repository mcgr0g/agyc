package backup

import (
	"errors"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRestoreWindowsSharingLockLeavesOriginal(t *testing.T) {
	f := newRestoreFixture(t, true)
	path, err := backupWindowsPath(f.target)
	restoreTestCheck(t, err)
	got, restoreErr := func() (bool, error) {
		lock, err := windows.CreateFile(path, windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
		restoreTestCheck(t, err)
		defer windows.CloseHandle(lock)
		info, err := f.restore(f.target)
		return info != nil, err
	}()
	if got || !errors.Is(restoreErr, errRestoreSharing) {
		t.Fatalf("expected sharing violation, got %v, %v", got, restoreErr)
	}
	f.assertTarget(t, restoreCurrentBytes, f.expected)
	replacement, err := f.restore(f.target)
	restoreTestCheck(t, err)
	f.assertTarget(t, restoreDesiredBytes, replacement)
}
