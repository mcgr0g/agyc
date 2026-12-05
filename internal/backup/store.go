package backup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Masterminds/semver/v3"
)

// ErrSourceChanged means the executable no longer matches the file checked before the version probe.
var ErrSourceChanged = errors.New("исходный agy изменился; повторите запуск после завершения обновления")

var (
	errSourceRead     = errors.New("не удалось прочитать исходный agy; проверьте права доступа")
	errBackupWrite    = errors.New("не удалось сохранить бэкап agy; проверьте каталог бэкапов, права доступа и свободное место")
	errBackupInvalid  = errors.New("существующий бэкап agy повреждён или имеет неподходящие метаданные; проверьте его вручную")
	errBackupConflict = errors.New("существующий бэкап той же версии agy содержит другие байты; проверьте его вручную")
)

const (
	metadataName = "metadata.json"
	localOrigin  = "local"
)

type metadata struct {
	Version string `json:"version"`
	GOOS    string `json:"goos"`
	GOARCH  string `json:"goarch"`
	SHA256  string `json:"sha256"`
	Origin  string `json:"origin"`
}

func executableName() string {
	if runtime.GOOS == "windows" {
		return "agy.exe"
	}
	return "agy"
}

func sameFileState(expected, actual os.FileInfo) bool {
	return actual.Mode().IsRegular() && os.SameFile(expected, actual) &&
		expected.Size() == actual.Size() && expected.ModTime().Equal(actual.ModTime()) &&
		expected.Mode() == actual.Mode()
}

// VerifySource checks the resolved executable path without following a final symlink.
// The caller must capture expected's file identity before probing the version.
func VerifySource(target string, expected os.FileInfo) error {
	actual, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return ErrSourceChanged
	}
	if err != nil {
		return errSourceRead
	}
	if !sameFileState(expected, actual) {
		return ErrSourceChanged
	}
	return nil
}

func verifyOpenSource(source *os.File, target string, expected os.FileInfo) error {
	actual, err := source.Stat()
	if err != nil {
		return errSourceRead
	}
	if !sameFileState(expected, actual) {
		return ErrSourceChanged
	}
	return VerifySource(target, expected)
}

// Store publishes a verified local copy, without replacing any existing backup.
func Store(root, target string, version *semver.Version, expected os.FileInfo) error {
	if err := VerifySource(target, expected); err != nil {
		return err
	}
	source, err := openBackupFile(target)
	if err != nil {
		if changed := VerifySource(target, expected); changed != nil {
			return changed
		}
		return errSourceRead
	}
	defer source.Close()
	if err := verifyOpenSource(source, target, expected); err != nil {
		return err
	}

	platform := filepath.Join(root, runtime.GOOS+"-"+runtime.GOARCH)
	want := metadata{Version: version.String(), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Origin: localOrigin}
	dest := filepath.Join(platform, want.Version)
	if err := os.MkdirAll(platform, 0o700); err != nil {
		return errBackupWrite
	}
	platformInfo, err := os.Lstat(platform)
	if err != nil || !platformInfo.IsDir() {
		return errBackupWrite
	}

	if info, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		if err != nil || !info.IsDir() {
			return errBackupInvalid
		}
		digest, size, err := hashFile(source)
		if stateErr := verifyOpenSource(source, target, expected); stateErr != nil {
			return stateErr
		}
		if err != nil {
			return errSourceRead
		}
		if size != expected.Size() {
			return ErrSourceChanged
		}
		want.SHA256 = digest
		if err := verifyBackup(dest, want); err != nil {
			return err
		}
		return verifyOpenSource(source, target, expected)
	}

	stage, err := os.MkdirTemp(platform, ".staging-")
	if err != nil {
		return errBackupWrite
	}
	defer func() {
		if stage != "" {
			_ = os.RemoveAll(stage)
		}
	}()
	path := filepath.Join(stage, executableName())
	copyFile, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return errBackupWrite
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(copyFile, hash), source)
	chmodErr := copyFile.Chmod(expected.Mode().Perm())
	closeErr := copyFile.Close()
	if err := verifyOpenSource(source, target, expected); err != nil {
		return err
	}
	if copyErr != nil || chmodErr != nil || closeErr != nil {
		return errBackupWrite
	}
	if written != expected.Size() {
		return ErrSourceChanged
	}
	want.SHA256 = hex.EncodeToString(hash.Sum(nil))
	data, err := json.Marshal(want)
	if err != nil {
		return errBackupWrite
	}
	if err := os.WriteFile(filepath.Join(stage, metadataName), data, 0o600); err != nil {
		return errBackupWrite
	}
	if err := verifyBackup(stage, want); err != nil {
		return errBackupWrite
	}
	if err := verifyOpenSource(source, target, expected); err != nil {
		return err
	}
	if err := publishDirectory(stage, dest); err != nil {
		if _, statErr := os.Lstat(dest); errors.Is(statErr, os.ErrNotExist) {
			return errBackupWrite
		}
		if err := verifyBackup(dest, want); err != nil {
			return err
		}
		return verifyOpenSource(source, target, expected)
	}
	stage = ""
	return nil
}

func hashFile(file *os.File) (digest string, size int64, err error) {
	hash := sha256.New()
	size, err = io.Copy(hash, file)
	if err != nil {
		return "", size, err
	}
	return hex.EncodeToString(hash.Sum(nil)), size, nil
}

func verifyBackup(dir string, want metadata) error {
	digest, err := verifyArchive(dir, want, nil)
	if err == nil && digest != want.SHA256 {
		return errBackupConflict
	}
	return err
}

func verifyArchive(dir string, want metadata, consume func(*os.File, os.FileInfo) (string, int64, error)) (string, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return "", errBackupInvalid
	}
	folder, err := os.Open(dir)
	if err != nil {
		return "", errBackupInvalid
	}
	opened, statErr := folder.Stat()
	entries, err := folder.ReadDir(3)
	folder.Close()
	if statErr != nil || !sameDirState(info, opened) || err != nil || len(entries) != 2 {
		return "", errBackupInvalid
	}
	metaPath := filepath.Join(dir, metadataName)
	metaInfo, err := os.Lstat(metaPath)
	if err != nil || !metaInfo.Mode().IsRegular() || !os.SameFile(metaInfo, metaInfo) {
		return "", errBackupInvalid
	}
	stored, err := readBackupMetadata(metaPath)
	if err != nil {
		return "", err
	}
	want.SHA256 = stored.SHA256
	if stored != want {
		return "", errBackupInvalid
	}
	file, before, err := openBackupEntry(filepath.Join(dir, executableName()))
	if err != nil {
		return "", err
	}
	defer file.Close()
	if before.Size() == 0 || (runtime.GOOS != "windows" && (before.Mode().Perm()&0o111 == 0 || before.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0)) {
		return "", errBackupInvalid
	}
	if consume == nil {
		consume = func(file *os.File, _ os.FileInfo) (string, int64, error) {
			digest, size, err := hashFile(file)
			if err != nil {
				err = errBackupInvalid
			}
			return digest, size, err
		}
	}
	digest, size, err := consume(file, before)
	if err != nil {
		return "", err
	}
	if size != before.Size() || digest != stored.SHA256 || !backupEntryUnchanged(file, before) {
		return "", errBackupInvalid
	}
	if after, err := os.Lstat(metaPath); err != nil || !sameFileState(metaInfo, after) {
		return "", errBackupInvalid
	}
	if after, err := os.Lstat(dir); err != nil || !sameDirState(info, after) {
		return "", errBackupInvalid
	}
	return digest, nil
}

func sameDirState(expected, actual os.FileInfo) bool {
	return actual.IsDir() && os.SameFile(expected, actual) && expected.ModTime().Equal(actual.ModTime())
}

func readBackupMetadata(path string) (metadata, error) {
	var stored metadata
	file, before, err := openBackupEntry(path)
	if err != nil {
		return stored, err
	}
	defer file.Close()
	const maxMetadata = 4096
	data, err := io.ReadAll(io.LimitReader(file, maxMetadata+1))
	if err != nil || len(data) > maxMetadata || int64(len(data)) != before.Size() || !backupEntryUnchanged(file, before) {
		return stored, errBackupInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return stored, errBackupInvalid
	}
	fields := map[string]*string{
		"version": &stored.Version, "goos": &stored.GOOS, "goarch": &stored.GOARCH,
		"sha256": &stored.SHA256, "origin": &stored.Origin,
	}
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		dest := fields[key]
		if err != nil || !ok || dest == nil {
			return stored, errBackupInvalid
		}
		token, err = decoder.Token()
		value, ok := token.(string)
		if err != nil || !ok {
			return stored, errBackupInvalid
		}
		*dest = value
		delete(fields, key)
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') || len(fields) != 0 {
		return stored, errBackupInvalid
	}
	if _, err := decoder.Token(); err != io.EOF {
		return stored, errBackupInvalid
	}
	return stored, nil
}

func openBackupEntry(path string) (*os.File, os.FileInfo, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || !os.SameFile(before, before) {
		return nil, nil, errBackupInvalid
	}
	file, err := openBackupFile(path)
	if err != nil {
		return nil, nil, errBackupInvalid
	}
	if !backupEntryUnchanged(file, before) {
		file.Close()
		return nil, nil, errBackupInvalid
	}
	return file, before, nil
}

func backupEntryUnchanged(file *os.File, before os.FileInfo) bool {
	actual, err := file.Stat()
	if err != nil || !sameFileState(before, actual) || !backupFileSingleLink(file, actual) {
		return false
	}
	actual, err = os.Lstat(file.Name())
	return err == nil && sameFileState(before, actual)
}
