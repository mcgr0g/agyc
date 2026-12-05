package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Masterminds/semver/v3"
)

var (
	errRestoreSymlink = errors.New("нельзя заменить agy через символическую ссылку; выберите сам исполняемый файл")
	errRestoreStage   = errors.New("не удалось подготовить замену agy; проверьте права доступа и свободное место")
	errRestoreReplace = errors.New("не удалось заменить agy; проверьте права доступа к файлу и каталогу")
)

// Restore replaces target with a verified local backup after Store has saved current.
// The caller must hold the slot lock. A nil result with no error means the desired backup is absent.
func Restore(root, slot, target string, current, desired *semver.Version, expected os.FileInfo) (os.FileInfo, error) {
	rootInfo, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !rootInfo.IsDir() || !os.SameFile(rootInfo, rootInfo) {
		return nil, errBackupInvalid
	}
	platform := filepath.Join(root, runtime.GOOS+"-"+runtime.GOARCH)
	platformInfo, err := os.Lstat(platform)
	if !backupDirectoryUnchanged(root, rootInfo) {
		return nil, errBackupInvalid
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !platformInfo.IsDir() || !os.SameFile(platformInfo, platformInfo) {
		return nil, errBackupInvalid
	}
	archive := filepath.Join(platform, desired.String())
	info, err := os.Lstat(archive)
	if !backupDirectoryUnchanged(platform, platformInfo) || !backupDirectoryUnchanged(root, rootInfo) {
		return nil, errBackupInvalid
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.IsDir() || !os.SameFile(info, info) {
		return nil, errBackupInvalid
	}

	var staged string
	var replacement os.FileInfo
	defer func() {
		if staged != "" {
			_ = os.Remove(staged)
		}
	}()
	want := metadata{Version: desired.String(), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Origin: localOrigin}
	_, err = verifyArchive(archive, want, func(file *os.File, before os.FileInfo) (string, int64, error) {
		stage, err := os.CreateTemp(filepath.Dir(target), ".agyc-restore-*")
		if err != nil {
			return "", 0, errRestoreStage
		}
		staged = stage.Name()
		hash := sha256.New()
		size, copyErr := io.Copy(io.MultiWriter(stage, hash), file)
		if copyErr != nil {
			stage.Close()
			return "", 0, errRestoreStage
		}
		chmodErr := stage.Chmod(before.Mode().Perm())
		syncErr := stage.Sync()
		written, statErr := stage.Stat()
		closeErr := stage.Close()
		if chmodErr != nil || syncErr != nil || statErr != nil || closeErr != nil {
			return "", 0, errRestoreStage
		}
		// Windows may finalize the modification time only after closing the writer.
		stagedFile, stagedInfo, err := openBackupEntry(staged)
		if err != nil {
			return "", 0, errRestoreStage
		}
		replacement, statErr = stagedFile.Stat()
		stagedFile.Close()
		if statErr != nil || !os.SameFile(written, replacement) || !sameFileState(stagedInfo, replacement) ||
			replacement.Mode().Perm() != before.Mode().Perm() || replacement.Size() != size {
			return "", 0, errRestoreStage
		}
		return hex.EncodeToString(hash.Sum(nil)), size, nil
	})
	if err != nil {
		return nil, err
	}
	if !backupDirectoryUnchanged(archive, info) {
		return nil, errBackupInvalid
	}
	if err := verifyRestoreSlot(slot, target, expected); err != nil {
		return nil, err
	}

	want.Version = current.String()
	currentDigest, err := verifyArchive(filepath.Join(platform, want.Version), want, nil)
	if err != nil {
		return nil, err
	}
	if !backupDirectoryUnchanged(platform, platformInfo) || !backupDirectoryUnchanged(root, rootInfo) {
		return nil, errBackupInvalid
	}

	digest, size, err := hashRestoreSource(target, expected)
	if err != nil {
		return nil, err
	}
	if digest != currentDigest || size != expected.Size() {
		return nil, ErrSourceChanged
	}
	if err := VerifySource(staged, replacement); err != nil {
		return nil, errRestoreStage
	}
	if err := verifyRestoreSlot(slot, target, expected); err != nil {
		return nil, err
	}
	if err := replaceExecutable(staged, target); err != nil {
		return nil, err
	}
	staged = ""
	return replacement, nil
}

func hashRestoreSource(target string, expected os.FileInfo) (string, int64, error) {
	source, err := openBackupFile(target)
	if err != nil {
		if changed := VerifySource(target, expected); changed != nil {
			return "", 0, changed
		}
		return "", 0, errSourceRead
	}
	defer source.Close()
	if err := verifyOpenSource(source, target, expected); err != nil {
		return "", 0, err
	}
	digest, size, hashErr := hashFile(source)
	if err := verifyOpenSource(source, target, expected); err != nil {
		return "", 0, err
	}
	if hashErr != nil {
		return "", 0, errSourceRead
	}
	return digest, size, nil
}

func backupDirectoryUnchanged(path string, expected os.FileInfo) bool {
	actual, err := os.Lstat(path)
	return err == nil && actual.IsDir() && os.SameFile(expected, actual)
}

func verifyRestoreSlot(slot, target string, expected os.FileInfo) error {
	info, err := os.Lstat(slot)
	if errors.Is(err, os.ErrNotExist) {
		return ErrSourceChanged
	}
	if err != nil {
		return errSourceRead
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errRestoreSymlink
	}
	if !sameFileState(expected, info) {
		return ErrSourceChanged
	}
	resolved, err := filepath.EvalSymlinks(slot)
	if err != nil || resolved != target {
		return ErrSourceChanged
	}
	return VerifySource(target, expected)
}
