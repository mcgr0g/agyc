package backup

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Masterminds/semver/v3"
)

func TestStoreArtifact(t *testing.T) {
	root := t.TempDir()
	target, _ := backupTestSource(t, "payload")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(target, 0o751|os.ModeSetuid|os.ModeSetgid); err != nil {
			t.Fatal(err)
		}
	}
	source := backupTestStat(t, target)
	version := semver.MustParse("1.5.25+local.1")
	if err := Store(root, target, version, source); err != nil {
		t.Fatal(err)
	}
	dir, executable := backupTestArtifact(root, version)
	if data := backupTestRead(t, executable); data != "payload" {
		t.Fatalf("backup bytes: %q", data)
	}
	copied := backupTestStat(t, executable)
	if os.SameFile(source, copied) || copied.Mode().Perm() != source.Mode().Perm() || copied.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		t.Fatalf("source mode %v, backup mode %v, same file %v", source.Mode(), copied.Mode(), os.SameFile(source, copied))
	}
	var fields map[string]string
	if err := json.Unmarshal([]byte(backupTestRead(t, filepath.Join(dir, "metadata.json"))), &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 5 || fields["version"] != "1.5.25+local.1" || fields["goos"] != runtime.GOOS ||
		fields["goarch"] != runtime.GOARCH || fields["origin"] != "local" || fields["sha256"] != fmt.Sprintf("%x", sha256.Sum256([]byte("payload"))) {
		t.Fatalf("unexpected metadata: %v", fields)
	}
	if err := Store(root, target, version, source); err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(copied, backupTestStat(t, executable)) {
		t.Fatal("reusing the backup replaced the executable")
	}
	backupTestNoStaging(t, dir, 1)
}

func TestStoreConflict(t *testing.T) {
	root := t.TempDir()
	first, firstInfo := backupTestSource(t, "old")
	second, secondInfo := backupTestSource(t, "new")
	version := semver.MustParse("1.5.25")
	if err := Store(root, first, version, firstInfo); err != nil {
		t.Fatal(err)
	}
	dir, executable := backupTestArtifact(root, version)
	meta := filepath.Join(dir, "metadata.json")
	oldMeta, oldExe := backupTestStat(t, meta), backupTestStat(t, executable)
	oldData := backupTestRead(t, meta)
	if err := Store(root, second, version, secondInfo); !errors.Is(err, errBackupConflict) {
		t.Fatalf("expected byte conflict, got %v", err)
	}
	if !os.SameFile(oldMeta, backupTestStat(t, meta)) || !os.SameFile(oldExe, backupTestStat(t, executable)) ||
		backupTestRead(t, meta) != oldData || backupTestRead(t, executable) != "old" {
		t.Fatal("conflict modified the existing backup")
	}
	backupTestNoStaging(t, dir, 1)
}

func TestStoreRejectsInvalidBackup(t *testing.T) {
	for _, damage := range []string{"binary", "foreign metadata", "missing metadata", "nonregular executable", "hard-linked executable", "empty directory"} {
		t.Run(damage, func(t *testing.T) {
			root := t.TempDir()
			target, source := backupTestSource(t, "original")
			version := semver.MustParse("1.5.25")
			dir, executable := backupTestArtifact(root, version)
			meta := filepath.Join(dir, "metadata.json")
			if damage == "empty directory" {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			} else if err := Store(root, target, version, source); err != nil {
				t.Fatal(err)
			}
			switch damage {
			case "binary":
				if err := os.WriteFile(executable, []byte("modified"), 0o700); err != nil {
					t.Fatal(err)
				}
			case "foreign metadata":
				var fields map[string]string
				if err := json.Unmarshal([]byte(backupTestRead(t, meta)), &fields); err != nil {
					t.Fatal(err)
				}
				fields["goarch"] = "foreign"
				data, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(meta, data, 0o600); err != nil {
					t.Fatal(err)
				}
			case "missing metadata":
				if err := os.Remove(meta); err != nil {
					t.Fatal(err)
				}
			case "nonregular executable":
				if err := os.Remove(executable); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(executable, 0o700); err != nil {
					t.Fatal(err)
				}
			case "hard-linked executable":
				if err := os.Remove(executable); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(target, executable); err != nil {
					if runtime.GOOS == "windows" {
						t.Skipf("hard links unavailable: %v", err)
					}
					t.Fatal(err)
				}
			}
			oldDir := backupTestStat(t, dir)
			if err := Store(root, target, version, source); !errors.Is(err, errBackupInvalid) {
				t.Fatalf("expected invalid existing backup, got %v", err)
			}
			if !os.SameFile(oldDir, backupTestStat(t, dir)) {
				t.Fatal("invalid backup directory was replaced")
			}
			backupTestNoStaging(t, dir, 1)
		})
	}
}

func TestStoreRejectsChangedSource(t *testing.T) {
	for _, change := range []string{"replacement", "symlink", "mtime", "size", "mode"} {
		t.Run(change, func(t *testing.T) {
			root := t.TempDir()
			target, before := backupTestSource(t, "original")
			var err error
			switch change {
			case "replacement", "symlink":
				old := target + ".old"
				if err := os.Rename(target, old); err != nil {
					t.Fatal(err)
				}
				if change == "symlink" {
					if err := os.Symlink(old, target); err != nil {
						if runtime.GOOS == "windows" {
							t.Skipf("symlinks unavailable: %v", err)
						}
						t.Fatal(err)
					}
				} else if err := os.WriteFile(target, []byte("original"), before.Mode().Perm()); err != nil {
					t.Fatal(err)
				}
				if change == "replacement" {
					err = os.Chtimes(target, before.ModTime(), before.ModTime())
				}
			case "mtime":
				past := before.ModTime().Add(-time.Hour)
				err = os.Chtimes(target, past, past)
			case "size":
				err = os.Truncate(target, before.Size()+1)
			case "mode":
				err = os.Chmod(target, 0o400)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := VerifySource(target, before); !errors.Is(err, ErrSourceChanged) {
				t.Fatalf("VerifySource: %v", err)
			}
			if err := Store(root, target, semver.MustParse("1.5.25"), before); !errors.Is(err, ErrSourceChanged) {
				t.Fatalf("Store: %v", err)
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatalf("changed source left backup artifacts: %v, %v", entries, err)
			}
		})
	}
}

func TestStoreConcurrent(t *testing.T) {
	for _, other := range []string{"first", "second"} {
		t.Run(other, func(t *testing.T) {
			root := t.TempDir()
			first, firstInfo := backupTestSource(t, "first")
			second, secondInfo := backupTestSource(t, other)
			version := semver.MustParse("1.5.25")
			start := make(chan struct{})
			a, b := make(chan error, 1), make(chan error, 1)
			go func() { <-start; a <- Store(root, first, version, firstInfo) }()
			go func() { <-start; b <- Store(root, second, version, secondInfo) }()
			close(start)
			firstErr, secondErr := <-a, <-b
			winner := "first"
			if other == "first" {
				if firstErr != nil || secondErr != nil {
					t.Fatalf("identical writers: %v, %v", firstErr, secondErr)
				}
			} else if firstErr == nil && errors.Is(secondErr, errBackupConflict) {
				winner = "first"
			} else if secondErr == nil && errors.Is(firstErr, errBackupConflict) {
				winner = "second"
			} else {
				t.Fatalf("conflicting writers: %v, %v", firstErr, secondErr)
			}
			dir, executable := backupTestArtifact(root, version)
			if data := backupTestRead(t, executable); data != winner {
				t.Fatalf("expected winner's bytes %q, got %q", winner, data)
			}
			var meta metadata
			if err := json.Unmarshal([]byte(backupTestRead(t, filepath.Join(dir, "metadata.json"))), &meta); err != nil {
				t.Fatal(err)
			}
			if meta.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(winner))) {
				t.Fatal("metadata and executable came from different writers")
			}
			backupTestNoStaging(t, dir, 1)
		})
	}
}

func TestPublishDirectoryDoesNotReplaceEmptyDestination(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(root, "stage")
	dest := filepath.Join(root, "dest")
	for _, path := range []string{stage, dest} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	before := backupTestStat(t, dest)
	if err := publishDirectory(stage, dest); err == nil {
		t.Fatal("publication replaced an empty destination")
	}
	if !os.SameFile(before, backupTestStat(t, dest)) {
		t.Fatal("failed publication changed the destination")
	}
	backupTestStat(t, stage)
}

func TestStoreCleansFailedStaging(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose executable permission bits")
	}
	root := t.TempDir()
	target, _ := backupTestSource(t, "non-executable")
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatal(err)
	}
	version := semver.MustParse("1.5.25")
	if err := Store(root, target, version, backupTestStat(t, target)); !errors.Is(err, errBackupWrite) {
		t.Fatalf("expected staging verification error, got %v", err)
	}
	dir, _ := backupTestArtifact(root, version)
	backupTestNoStaging(t, dir, 0)
}

func backupTestArtifact(root string, version *semver.Version) (string, string) {
	dir := filepath.Join(root, runtime.GOOS+"-"+runtime.GOARCH, version.String())
	name := "agy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return dir, filepath.Join(dir, name)
}

func backupTestSource(t *testing.T, data string) (string, os.FileInfo) {
	t.Helper()
	path := filepath.Join(t.TempDir(), executableName())
	if err := os.WriteFile(path, []byte(data), 0o700); err != nil {
		t.Fatal(err)
	}
	return path, backupTestStat(t, path)
}

func backupTestStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	// SameFile forces the identity snapshot on Windows, as in CLI target selection.
	if !os.SameFile(info, info) {
		t.Fatalf("could not capture file identity: %s", path)
	}
	return info
}

func backupTestRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func backupTestNoStaging(t *testing.T, dest string, count int) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != count || count == 1 && entries[0].Name() != filepath.Base(dest) {
		t.Fatalf("unexpected platform directory contents: %v", entries)
	}
}
