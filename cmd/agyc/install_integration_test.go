package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestInstallSymlinkCLI(t *testing.T) {
	base := newWrapperFixture(t)
	wrapperHardlink(t, base.helper, filepath.Join(filepath.Dir(base.wrapper), wrapperExe("agy")))
	version := wrapperResult{0, "1.2.3\n", "version stderr\n"}

	caseRun := func(name string, run func(*testing.T, wrapperFixture, string)) {
		t.Run(name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			f := base
			f.cwd = filepath.Join(root, "cwd")
			wrapperMkdir(t, f.cwd)
			home := filepath.Join(root, "home")
			wrapperMkdir(t, home)
			data := filepath.Join(root, "data")
			config := filepath.Join(root, "config")
			f.env = append(append([]string(nil), base.env...),
				"HOME="+home, "USERPROFILE="+home,
				"XDG_CONFIG_HOME="+config, "XDG_DATA_HOME="+data,
				"LOCALAPPDATA="+data, "APPDATA="+config)
			bin := filepath.Join(home, ".local", "bin")
			if runtime.GOOS == "windows" {
				bin = filepath.Join(data, "agyc", "bin")
			}
			run(t, f, filepath.Join(bin, wrapperExe("agyc")))
		})
	}
	configure := func(t *testing.T, f wrapperFixture, extra string) {
		t.Helper()
		configWrite(t, filepath.Join(f.cwd, "config.yaml"), "backup_dir: backup\n"+extra)
	}
	invoke := func(t *testing.T, f wrapperFixture, entry string) wrapperResult {
		t.Helper()
		return f.capture(t, entry, f.env, "", "--version")
	}

	if runtime.GOOS == "windows" {
		caseRun("Windows installation warning does not stop agy", func(t *testing.T, f wrapperFixture, entry string) {
			// Exercise native privilege failure where applicable. With symlink privileges,
			// make the bin path unavailable instead so the warning is still exercised.
			probe := filepath.Join(f.cwd, "probe.exe")
			err := os.Symlink(f.wrapper, probe)
			if err == nil {
				configRemove(t, probe)
				configWrite(t, filepath.Dir(entry), "not a directory")
			} else if !errors.Is(err, os.ErrPermission) && !errors.Is(err, syscall.Errno(1314)) {
				t.Fatalf("checking Windows symlink privileges: %v", err)
			}
			configure(t, f, "install_symlink: true\nlog_output: install.log\n")
			logPath := filepath.Join(f.cwd, "install.log")
			want := version
			want.stderr = fmt.Sprintf("agyc: журнал %q\n", logPath) + want.stderr
			wantWrapperResult(t, invoke(t, f, f.wrapper), want)
			log := configRead(t, logPath)
			if !strings.Contains(log, "предупреждение:") {
				t.Fatalf("expected installation warning in the configured log, got %q", log)
			}
		})
		return
	}

	caseRun("false leaves user bin absent", func(t *testing.T, f wrapperFixture, entry string) {
		configure(t, f, "install_symlink: false\n")
		wantWrapperResult(t, invoke(t, f, f.wrapper), version)
		configAbsent(t, filepath.Dir(entry))
	})
	caseRun("non-boolean fails before agy", func(t *testing.T, f wrapperFixture, entry string) {
		configure(t, f, "install_symlink: \"true\"\n")
		configFailure(t, invoke(t, f, f.wrapper))
		configAbsent(t, filepath.Dir(entry))
		configAbsent(t, filepath.Join(f.cwd, "backup"))
	})
	for _, tc := range []struct{ name, yaml string }{
		{"true installs the link", "install_symlink: true\n"},
		{"omitted in existing YAML installs the link", ""},
	} {
		caseRun(tc.name, func(t *testing.T, f wrapperFixture, entry string) {
			configure(t, f, tc.yaml)
			wantWrapperResult(t, invoke(t, f, f.wrapper), version)
			assertInstallLink(t, entry, f.wrapper)

			// An executable next to the link is not the real agyc's sibling.
			decoy := filepath.Join(filepath.Dir(entry), wrapperExe("agy"))
			configWrite(t, decoy, "#!/bin/sh\nprintf 'wrong sibling\\n'\nexit 42\n")
			if err := os.Chmod(decoy, 0o700); err != nil {
				t.Fatal(err)
			}
			wantWrapperResult(t, invoke(t, f, entry), version)
			assertInstallLink(t, entry, f.wrapper)
		})
	}
	caseRun("foreign file stays intact", func(t *testing.T, f wrapperFixture, entry string) {
		const contents = "unrelated file"
		configWrite(t, entry, contents)
		configure(t, f, "install_symlink: true\n")
		got := invoke(t, f, f.wrapper)
		if got.code != version.code || got.out != version.out {
			t.Fatalf("foreign file blocked agy: %+v", got)
		}
		info, err := os.Lstat(entry)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("expected foreign regular file at %s: %v", entry, err)
		}
		if got := configRead(t, entry); got != contents {
			t.Fatalf("foreign file changed: got %q, want %q", got, contents)
		}
	})
	caseRun("foreign link stays intact", func(t *testing.T, f wrapperFixture, entry string) {
		if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
			t.Fatal(err)
		}
		const target = "unrelated-missing-file"
		wrapperSymlink(t, target, entry)
		configure(t, f, "install_symlink: true\n")
		got := invoke(t, f, f.wrapper)
		if got.code != version.code || got.out != version.out {
			t.Fatalf("foreign link blocked agy: %+v", got)
		}
		assertInstallLink(t, entry, target)
	})
}

func assertInstallLink(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.Readlink(path); err != nil || got != want {
		t.Fatalf("readlink %s = %q, %v; want %q", path, got, err, want)
	}
}
