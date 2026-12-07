// Package installer manages the user-facing symlink to agyc.
package installer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

const (
	recordName  = ".agyc-install-v1.json"
	lockName    = ".agyc-install-v1.lock"
	recordLimit = 32 << 10
)

var (
	errSelf     = errors.New("не удалось проверить исполняемый файл agyc; проверьте его расположение и права")
	errWrite    = errors.New("не удалось установить ссылку agyc; проверьте каталог и права записи")
	errConflict = errors.New("не удалось подтвердить владение ссылкой agyc; проверьте ссылку и запись об установке вручную")
	errLock     = errors.New("не удалось заблокировать установку ссылки agyc; проверьте каталог или повторите запуск")
)

// An object key identifies the link itself. The stamp protects against reuse
// of an inode or file index after the old link has been removed.
type identity struct {
	Volume  uint64
	Index   uint64
	Seconds int64
	Nanos   int64
}

type installation struct {
	Target   []byte
	Identity identity
}

func (a installation) equals(b installation) bool {
	return a.Identity == b.Identity && bytes.Equal(a.Target, b.Target)
}

func (a installation) sameObject(b installation) bool {
	return a.Identity.Volume == b.Identity.Volume && a.Identity.Index == b.Identity.Index && bytes.Equal(a.Target, b.Target)
}

// Ensure installs a symlink in the absolute binDir to the real executable self.
func Ensure(binDir, self string) error {
	if !filepath.IsAbs(binDir) {
		return errWrite
	}
	if !validSelf(self) {
		return errSelf
	}
	name := "agyc"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(binDir, name)
	before, err := os.Lstat(path)
	if err == nil {
		if matches(path, self, before) {
			return nil
		}
		if before.Mode()&os.ModeSymlink == 0 {
			return errConflict
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errWrite
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return errWrite
	}

	lock, err := acquire(filepath.Join(binDir, lockName))
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()

	before, err = os.Lstat(path)
	if err == nil && matches(path, self, before) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errWrite
	}

	statePath := filepath.Join(binDir, recordName)
	var old installation
	var stateInfo os.FileInfo
	if before != nil {
		if before.Mode()&os.ModeSymlink == 0 {
			return errConflict
		}
		old, err = inspectLink(path)
		if err != nil {
			return errConflict
		}
		var recorded installation
		recorded, stateInfo, err = readRecord(statePath)
		if err != nil || !recorded.equals(old) {
			return errConflict
		}
	} else if _, err := os.Lstat(statePath); !errors.Is(err, os.ErrNotExist) {
		// A removed link can be recreated, but never discard unknown state.
		old, stateInfo, err = readRecord(statePath)
		if err != nil {
			return errConflict
		}
	}

	stage, err := os.MkdirTemp(binDir, ".agyc-install-stage-")
	if err != nil {
		return errWrite
	}
	defer os.RemoveAll(stage)
	candidate := filepath.Join(stage, name)
	if !validSelf(self) {
		return errSelf
	}
	if err := os.Symlink(self, candidate); err != nil {
		if runtime.GOOS == "windows" {
			return errors.New("не удалось создать ссылку agyc; включите режим разработчика Windows или предоставьте разрешение на создание символических ссылок")
		}
		return errWrite
	}
	prepared, err := inspectLink(candidate)
	if err != nil {
		return errWrite
	}

	if stateInfo != nil {
		if !recordStillMatches(statePath, old, stateInfo) {
			return errConflict
		}
	} else if _, err := os.Lstat(statePath); !errors.Is(err, os.ErrNotExist) {
		return errConflict
	}
	if before == nil {
		if err := publishNew(candidate, path); err != nil {
			return errWrite
		}
	} else {
		current, err := inspectLink(path)
		if err != nil || !old.equals(current) {
			return errConflict
		}
		// The lock serializes our writers, not independent changes by the user.
		if err := os.Rename(candidate, path); err != nil {
			return errWrite
		}
	}

	// Capture the identity after publication: rename can change the Unix ctime.
	// If publishing the record fails, future replacements fail closed.
	installed, err := inspectLink(path)
	if err != nil || !prepared.sameObject(installed) {
		return errConflict
	}
	data, err := json.Marshal(installed)
	if err != nil {
		return errWrite
	}
	stagedRecord := filepath.Join(stage, recordName)
	if err := os.WriteFile(stagedRecord, data, 0o600); err != nil {
		return errWrite
	}
	current, err := inspectLink(path)
	if err != nil || !installed.equals(current) {
		return errConflict
	}
	if stateInfo == nil {
		err = publishNew(stagedRecord, statePath)
	} else if recordStillMatches(statePath, old, stateInfo) {
		err = os.Rename(stagedRecord, statePath)
	} else {
		return errConflict
	}
	if err != nil {
		return errWrite
	}
	return nil
}

func validSelf(self string) bool {
	if !filepath.IsAbs(self) {
		return false
	}
	info, err := os.Lstat(self)
	return err == nil && info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0)
}

func matches(path, self string, info os.FileInfo) bool {
	if info.Mode()&os.ModeSymlink == 0 {
		if !info.Mode().IsRegular() {
			return false
		}
		selfInfo, err := os.Lstat(self)
		return err == nil && os.SameFile(info, selfInfo)
	}
	if target, err := os.Readlink(path); err == nil && target == self {
		return true
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	if target == self {
		return true
	}
	if runtime.GOOS == "windows" && strings.EqualFold(target, self) {
		a, e1 := os.Stat(target)
		b, e2 := os.Stat(self)
		return e1 == nil && e2 == nil && os.SameFile(a, b)
	}
	return false
}

func readRecord(path string) (installation, os.FileInfo, error) {
	var record installation
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return record, nil, errConflict
	}
	file, err := openRecord(path)
	if err != nil {
		return record, nil, errConflict
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		return record, nil, errConflict
	}
	data, err := io.ReadAll(io.LimitReader(file, recordLimit+1))
	if err != nil || len(data) > recordLimit || json.Unmarshal(data, &record) != nil {
		return record, nil, errConflict
	}
	// Accept only the layout emitted by this installer, not arbitrary JSON.
	canonical, err := json.Marshal(record)
	if err != nil || !bytes.Equal(data, canonical) || !validRecordedTarget(record.Target) {
		return record, nil, errConflict
	}
	return record, info, nil
}

func recordStillMatches(path string, want installation, before os.FileInfo) bool {
	record, after, err := readRecord(path)
	return err == nil && os.SameFile(before, after) && want.equals(record)
}

func acquire(path string) (*flock.Flock, error) {
	before, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) || before != nil && !before.Mode().IsRegular() {
		return nil, errLock
	}
	lock := flock.New(path)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	locked, err := lock.TryLockContext(ctx, 25*time.Millisecond)
	if err == nil && locked {
		after, err := os.Lstat(path)
		if err == nil && after.Mode().IsRegular() && (before == nil || os.SameFile(before, after)) {
			return lock, nil
		}
	}
	_ = lock.Close()
	return nil, errLock
}
