package installer

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fixture struct {
	bin, link, first, second string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	name := "agyc"
	if runtime.GOOS == "windows" {
		name += ".exe"
		probe := filepath.Join(root, "probe")
		err := os.Symlink(root, probe)
		if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.Errno(1314)) {
			t.Skip("Windows не разрешает создавать символические ссылки")
		}
		must(t, err)
		must(t, os.Remove(probe))
	}
	bin := filepath.Join(root, "bin")
	first, second := filepath.Join(root, "first-"+name), filepath.Join(root, "second-"+name)
	for _, p := range []string{first, second} {
		must(t, os.WriteFile(p, []byte("fixture"), 0o700))
	}
	return fixture{bin, filepath.Join(bin, name), first, second}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func checkLink(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.Readlink(path)
	must(t, err)
	if got != want {
		t.Fatalf("link target = %q, want %q", got, want)
	}
}

func checkNoStaging(t *testing.T, bin string) {
	t.Helper()
	entries, err := os.ReadDir(bin)
	must(t, err)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".agyc-install-stage-") {
			t.Errorf("staging remains: %s", entry.Name())
		}
	}
}

func TestEnsureMatchingDoesNotWrite(t *testing.T) {
	for _, managed := range []bool{true, false} {
		name := "foreign"
		if managed {
			name = "managed"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if managed {
				must(t, Ensure(f.bin, f.first))
			} else {
				must(t, os.Mkdir(f.bin, 0o700))
				must(t, os.Symlink(f.first, f.link))
			}
			checkLink(t, f.link, f.first)
			before, err := inspectLink(f.link)
			must(t, err)
			record := filepath.Join(f.bin, recordName)
			var stamp time.Time
			if managed {
				past := time.Unix(1700000000, 0)
				must(t, os.Chtimes(record, past, past))
				info, err := os.Stat(record)
				must(t, err)
				stamp = info.ModTime()
			}
			must(t, Ensure(f.bin, f.first))
			after, err := inspectLink(f.link)
			must(t, err)
			if !before.equals(after) {
				t.Fatal("matching link was replaced")
			}
			info, err := os.Lstat(record)
			if managed {
				must(t, err)
				if !info.ModTime().Equal(stamp) {
					t.Fatal("ownership record was rewritten")
				}
			} else {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("matching foreign link acquired an ownership record: %v", err)
				}
				if _, err := os.Lstat(filepath.Join(f.bin, lockName)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("matching foreign link created a lock: %v", err)
				}
				if err := Ensure(f.bin, f.second); err == nil {
					t.Fatal("foreign link was adopted")
				}
				checkLink(t, f.link, f.first)
			}
			for _, name := range []string{"agy", "agy.exe"} {
				if _, err := os.Lstat(filepath.Join(f.bin, name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected %s: %v", name, err)
				}
			}
			checkNoStaging(t, f.bin)
		})
	}
}

func TestEnsureUpdatesOwnedLink(t *testing.T) {
	f := newFixture(t)
	must(t, Ensure(f.bin, f.first))
	must(t, Ensure(f.bin, f.second))
	checkLink(t, f.link, f.second)
	must(t, os.Remove(f.second))
	must(t, Ensure(f.bin, f.first))
	checkLink(t, f.link, f.first)
	checkNoStaging(t, f.bin)
}

func TestEnsureRecreatesRemovedLink(t *testing.T) {
	f := newFixture(t)
	must(t, Ensure(f.bin, f.first))
	must(t, os.Remove(f.link))
	must(t, Ensure(f.bin, f.second))
	checkLink(t, f.link, f.second)
	must(t, Ensure(f.bin, f.first))
	checkLink(t, f.link, f.first)
	checkNoStaging(t, f.bin)
}

func TestEnsureLeavesUserObjects(t *testing.T) {
	f := newFixture(t)
	must(t, os.Mkdir(f.bin, 0o700))
	must(t, os.WriteFile(f.link, []byte("user file"), 0o600))
	if err := Ensure(f.bin, f.first); err == nil {
		t.Fatal("unexpected success over regular file")
	}
	data, err := os.ReadFile(f.link)
	must(t, err)
	if string(data) != "user file" {
		t.Fatal("user file was changed")
	}
	must(t, os.Remove(f.link))

	record := filepath.Join(f.bin, recordName)
	must(t, os.WriteFile(record, []byte("user data"), 0o600))
	if err := Ensure(f.bin, f.first); err == nil {
		t.Fatal("unexpected success with a foreign record")
	}
	if _, err := os.Lstat(f.link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected link with a foreign record: %v", err)
	}
	data, err = os.ReadFile(record)
	must(t, err)
	if string(data) != "user data" {
		t.Fatal("user record was changed")
	}
	must(t, os.Remove(record))

	must(t, Ensure(f.bin, f.first))
	// Create the replacement while the original inode is still in use.
	replacement := filepath.Join(f.bin, "user-link")
	must(t, os.Symlink(f.first, replacement))
	must(t, os.Rename(replacement, f.link))
	must(t, Ensure(f.bin, f.first))
	if err := Ensure(f.bin, f.second); err == nil {
		t.Fatal("a replacement with the same raw target was treated as owned")
	}
	checkLink(t, f.link, f.first)
	checkNoStaging(t, f.bin)
}

func TestEnsureMissingSelf(t *testing.T) {
	f := newFixture(t)
	must(t, os.Remove(f.first))
	if err := Ensure(f.bin, f.first); err == nil {
		t.Fatal("unexpected success for missing self")
	}
	if _, err := os.Lstat(f.bin); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bin created for missing self: %v", err)
	}
}

func TestEnsureConcurrent(t *testing.T) {
	f := newFixture(t)
	const workers = 8
	start, done := make(chan struct{}), make(chan error, workers)
	for range workers {
		go func() {
			<-start
			done <- Ensure(f.bin, f.first)
		}()
	}
	close(start)
	for range workers {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	checkLink(t, f.link, f.first)
	must(t, Ensure(f.bin, f.second))
	checkLink(t, f.link, f.second)
	checkNoStaging(t, f.bin)
}

func TestEnsureSelfAlreadyAtTarget(t *testing.T) {
	f := newFixture(t)
	must(t, os.Mkdir(f.bin, 0o700))
	must(t, os.WriteFile(f.link, []byte("self-binary"), 0o700))

	must(t, Ensure(f.bin, f.link))

	info, err := os.Lstat(f.link)
	must(t, err)
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected regular file to remain in place, got mode %v", info.Mode())
	}
	data, err := os.ReadFile(f.link)
	must(t, err)
	if string(data) != "self-binary" {
		t.Fatalf("self binary content changed: %q", data)
	}
	for _, aux := range []string{recordName, lockName} {
		if _, err := os.Lstat(filepath.Join(f.bin, aux)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected %s when self is already at target: %v", aux, err)
		}
	}
	checkNoStaging(t, f.bin)
}
