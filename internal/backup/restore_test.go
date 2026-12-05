package backup

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Masterminds/semver/v3"
)

const restoreCurrentBytes = "current"
const restoreDesiredBytes = "previous release"

type restoreFixture struct {
	root, target     string
	current, desired *semver.Version
	expected         os.FileInfo
}

func newRestoreFixture(t *testing.T, haveDesired bool) restoreFixture {
	t.Helper()
	root := t.TempDir()
	target, expected := backupTestSource(t, restoreCurrentBytes)
	target, err := filepath.EvalSymlinks(target)
	restoreTestCheck(t, err)
	f := restoreFixture{root, target, semver.MustParse("1.2.3"), semver.MustParse("1.2.2"), expected}
	restoreTestCheck(t, Store(root, target, f.current, expected))
	if haveDesired {
		previous, info := backupTestSource(t, restoreDesiredBytes)
		if runtime.GOOS != "windows" {
			restoreTestCheck(t, os.Chmod(previous, 0o751))
			info = backupTestStat(t, previous)
		}
		restoreTestCheck(t, Store(root, previous, f.desired, info))
	}
	return f
}

func (f restoreFixture) restore(slot string) (os.FileInfo, error) {
	return Restore(f.root, slot, f.target, f.current, f.desired, f.expected)
}

func TestRestoreReplacesExecutableAndKeepsArchives(t *testing.T) {
	f := newRestoreFixture(t, true)
	_, current := backupTestArtifact(f.root, f.current)
	_, desired := backupTestArtifact(f.root, f.desired)
	oldArchive, newArchive := backupTestStat(t, current), backupTestStat(t, desired)
	replaced, err := f.restore(f.target)
	restoreTestCheck(t, err)
	f.assertTarget(t, restoreDesiredBytes, replaced)
	if os.SameFile(f.expected, replaced) || os.SameFile(newArchive, replaced) || replaced.Mode().Perm() != newArchive.Mode().Perm() {
		t.Fatal("restored executable is not an independent copy with the original backup permissions")
	}
	if !os.SameFile(oldArchive, backupTestStat(t, current)) || backupTestRead(t, current) != restoreCurrentBytes ||
		!os.SameFile(newArchive, backupTestStat(t, desired)) || backupTestRead(t, desired) != restoreDesiredBytes {
		t.Fatal("restoration changed a backup")
	}
}

func TestRestoreMissingCopyDoesNotUseOtherPlatform(t *testing.T) {
	f := newRestoreFixture(t, false)
	foreign := filepath.Join(f.root, "other-platform", f.desired.String())
	restoreTestCheck(t, os.MkdirAll(foreign, 0o700))
	restoreTestCheck(t, os.WriteFile(filepath.Join(foreign, executableName()), []byte("foreign"), 0o700))
	got, err := f.restore(f.target)
	if got != nil || err != nil {
		t.Fatalf("expected missing backup, got %v, %v", got, err)
	}
	f.assertTarget(t, restoreCurrentBytes, f.expected)
}

func TestRestoreRejectsInvalidArchive(t *testing.T) {
	for _, damage := range []string{"binary", "permissions", "foreign metadata", "duplicate metadata", "extra entry", "archive symlink", "executable symlink", "current archive missing"} {
		t.Run(damage, func(t *testing.T) {
			f := newRestoreFixture(t, true)
			dir, executable := backupTestArtifact(f.root, f.desired)
			meta := filepath.Join(dir, metadataName)
			switch damage {
			case "binary":
				restoreTestCheck(t, os.WriteFile(executable, []byte("corrupt"), 0o700))
			case "permissions":
				if runtime.GOOS == "windows" {
					t.Skip("Windows has no executable permission bit")
				}
				restoreTestCheck(t, os.Chmod(executable, 0o600))
			case "foreign metadata":
				data := strings.Replace(backupTestRead(t, meta), `"goarch":"`+runtime.GOARCH+`"`, `"goarch":"foreign"`, 1)
				restoreTestCheck(t, os.WriteFile(meta, []byte(data), 0o600))
			case "duplicate metadata":
				data := `{"version":"0.0.0",` + strings.TrimPrefix(backupTestRead(t, meta), "{")
				restoreTestCheck(t, os.WriteFile(meta, []byte(data), 0o600))
			case "extra entry":
				restoreTestCheck(t, os.WriteFile(filepath.Join(dir, "extra"), nil, 0o600))
			case "archive symlink":
				moved := filepath.Join(t.TempDir(), "moved")
				restoreTestCheck(t, os.Rename(dir, moved))
				restoreTestSymlink(t, moved, dir)
			case "executable symlink":
				moved := filepath.Join(t.TempDir(), executableName())
				restoreTestCheck(t, os.Rename(executable, moved))
				restoreTestSymlink(t, moved, executable)
			case "current archive missing":
				current, _ := backupTestArtifact(f.root, f.current)
				restoreTestCheck(t, os.RemoveAll(current))
			}
			got, err := f.restore(f.target)
			if got != nil || !errors.Is(err, errBackupInvalid) {
				t.Fatalf("expected invalid backup, got %v, %v", got, err)
			}
			f.assertTarget(t, restoreCurrentBytes, f.expected)
		})
	}
}

func TestRestoreRejectsChangedSource(t *testing.T) {
	for _, inPlace := range []bool{false, true} {
		name := "substituted file"
		if inPlace {
			name = "in place with preserved metadata"
		}
		t.Run(name, func(t *testing.T) {
			f := newRestoreFixture(t, true)
			if !inPlace {
				restoreTestCheck(t, os.Rename(f.target, filepath.Join(t.TempDir(), executableName())))
			}
			const changed = "changed"
			restoreTestCheck(t, os.WriteFile(f.target, []byte(changed), f.expected.Mode().Perm()))
			if inPlace {
				mtime := f.expected.ModTime()
				restoreTestCheck(t, os.Chtimes(f.target, mtime, mtime))
				if VerifySource(f.target, f.expected) != nil {
					t.Skip("filesystem cannot preserve source metadata exactly")
				}
			}
			before := backupTestStat(t, f.target)
			got, err := f.restore(f.target)
			if got != nil || !errors.Is(err, ErrSourceChanged) {
				t.Fatalf("expected changed source, got %v, %v", got, err)
			}
			f.assertTarget(t, changed, before)
		})
	}
}

func TestRestoreRejectsLeafSymlinkOnlyWithBackup(t *testing.T) {
	f := newRestoreFixture(t, true)
	slot := filepath.Join(t.TempDir(), executableName())
	restoreTestSymlink(t, f.target, slot)
	got, err := f.restore(slot)
	if got != nil || !errors.Is(err, errRestoreSymlink) {
		t.Fatalf("expected symlink refusal, got %v, %v", got, err)
	}
	archive, _ := backupTestArtifact(f.root, f.desired)
	restoreTestCheck(t, os.RemoveAll(archive))
	got, err = f.restore(slot)
	if got != nil || err != nil {
		t.Fatalf("expected missing backup, got %v, %v", got, err)
	}
	if link, err := os.Readlink(slot); err != nil || link != f.target {
		t.Fatalf("changed slot link: %q, %v", link, err)
	}
	f.assertTarget(t, restoreCurrentBytes, f.expected)
}

func TestRestoreChecksCanonicalPathEvenForSameFile(t *testing.T) {
	f := newRestoreFixture(t, true)
	slot := filepath.Join(t.TempDir(), executableName())
	if err := os.Link(f.target, slot); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("hard links unavailable: %v", err)
		}
		t.Fatal(err)
	}
	got, err := f.restore(slot)
	if got != nil || !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("expected canonical-path mismatch, got %v, %v", got, err)
	}
	f.assertTarget(t, restoreCurrentBytes, f.expected)
}

func TestRestoreAllowsUnchangedParentAlias(t *testing.T) {
	f := newRestoreFixture(t, true)
	alias := filepath.Join(t.TempDir(), "alias")
	restoreTestSymlink(t, filepath.Dir(f.target), alias)
	got, err := f.restore(filepath.Join(alias, executableName()))
	restoreTestCheck(t, err)
	f.assertTarget(t, restoreDesiredBytes, got)
}

func (f restoreFixture) assertTarget(t *testing.T, data string, expected os.FileInfo) {
	t.Helper()
	if expected == nil || !sameFileState(expected, backupTestStat(t, f.target)) || backupTestRead(t, f.target) != data {
		t.Fatalf("target does not have expected identity and bytes %q", data)
	}
	entries, err := os.ReadDir(filepath.Dir(f.target))
	restoreTestCheck(t, err)
	if len(entries) != 1 || entries[0].Name() != filepath.Base(f.target) {
		t.Fatalf("unexpected target directory contents: %v", entries)
	}
}

func restoreTestSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Fatal(err)
	}
}

func restoreTestCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
