package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

const configProbeSecret = "e2-private-probe-8cf2"

func TestConfigCLI(t *testing.T) {
	base := newWrapperFixture(t)
	version := wrapperResult{0, "1.2.3\n", "version stderr\n"}
	realDir := filepath.Dir(base.wrapper)

	caseRun := func(name string, run func(*testing.T, wrapperFixture, string, string)) {
		t.Run(name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			f := base
			f.cwd = filepath.Join(root, "cwd")
			home, userDir := filepath.Join(root, "home"), filepath.Join(root, "user-config")
			wrapperMkdir(t, f.cwd)
			wrapperMkdir(t, home)
			f.env = append([]string(nil), base.env...)
			f.env = append(f.env, "HOME="+home, "USERPROFILE="+home, "XDG_CONFIG_HOME="+userDir, "APPDATA="+userDir)
			run(t, f, home, filepath.Join(userDir, "agyc", "config.yaml"))
		})
	}
	invoke := func(t *testing.T, f wrapperFixture) wrapperResult {
		t.Helper()
		return f.capture(t, f.wrapper, f.env, "", "--version")
	}
	caseRun("cwd then real executable directory through symlink", func(t *testing.T, f wrapperFixture, _, userConfig string) {
		links := filepath.Join(filepath.Dir(f.cwd), "links")
		wrapperMkdir(t, links)
		entry := filepath.Join(links, wrapperExe("agyc"))
		wrapperSymlink(t, f.wrapper, entry)
		configWrite(t, filepath.Join(links, "config.yaml"), configYAML(t, "missing-from-link-dir", ""))
		configWrite(t, userConfig, configYAML(t, "missing-from-user-dir", ""))
		realConfig := filepath.Join(realDir, "config.yaml")
		t.Cleanup(func() { configRemove(t, realConfig) })
		configWrite(t, realConfig, configYAML(t, "missing-from-real-dir", filepath.Join(links, "not-merged.log")))
		f.configure(t, f.helper, "")
		wantWrapperResult(t, f.capture(t, entry, f.env, "", "--version"), version)

		configRemove(t, filepath.Join(f.cwd, "config.yaml"))
		configWrite(t, realConfig, configYAML(t, f.helper, ""))
		wantWrapperResult(t, f.capture(t, entry, f.env, "", "--version"), version)
	})

	caseRun("relative target and log from user config", func(t *testing.T, f wrapperFixture, _, userConfig string) {
		dir := filepath.Dir(userConfig)
		relTarget, relLog := filepath.Join("bin", wrapperExe("helper")), filepath.Join("logs", "agyc.log")
		configWrite(t, userConfig, configYAML(t, relTarget, relLog))
		wrapperMkdir(t, filepath.Join(dir, "bin"))
		wrapperHardlink(t, f.helper, filepath.Join(dir, relTarget))
		logFile := filepath.Join(dir, relLog)

		args, input := []string{"client-argument"}, "17\n"
		direct := f.capture(t, f.helper, f.env, input, args...)
		got := f.capture(t, f.wrapper, f.env, input, args...)
		if got.code != direct.code || got.out != direct.out || !strings.HasSuffix(got.stderr, direct.stderr) {
			t.Fatalf("child streams/status changed: got %+v, direct %+v", got, direct)
		}
		announcement := strings.TrimSuffix(got.stderr, direct.stderr)
		if !strings.Contains(announcement, strconv.Quote(logFile)) {
			t.Fatalf("log path %q not announced in stderr: %q", logFile, announcement)
		}
		info, err := os.Stat(logFile)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("log permissions expose file: %v", info.Mode())
		}
		configAbsent(t, filepath.Join(f.cwd, relLog))
		if log := configRead(t, logFile); strings.Contains(log, "stdout:") || strings.Contains(log, "stderr:") || strings.Contains(log, "client-argument") {
			t.Fatalf("companion log captured child streams: %q", log)
		}

		const prior = "prior session\n"
		configWrite(t, logFile, prior)
		configWrite(t, userConfig, configYAML(t, configProbeSecret, relLog))
		failure := f.capture(t, f.wrapper, f.env, input, configProbeSecret+"-arg")
		configFailure(t, failure)
		if failure.stderr != announcement {
			t.Fatalf("stderr should contain the log announcement only: %q", failure.stderr)
		}
		log := configRead(t, logFile)
		if strings.Contains(log, configProbeSecret) {
			t.Fatal("companion log leaked a secret marker")
		}
		if !strings.HasPrefix(log, prior) || !strings.Contains(strings.TrimPrefix(log, prior), "agy") ||
			strings.Contains(log, "stdout:") || strings.Contains(log, "stderr:") || strings.Contains(log, "client-argument") {
			t.Fatalf("expected appended companion diagnostic without child streams: %q", log)
		}
	})

	caseRun("unopenable log stops before child", func(t *testing.T, f wrapperFixture, _, userConfig string) {
		logFile := filepath.Join(filepath.Dir(userConfig), "directory-not-log-file")
		configWrite(t, userConfig, configYAML(t, f.helper, logFile))
		wrapperMkdir(t, logFile)
		got := invoke(t, f)
		configFailure(t, got)
		if !strings.Contains(got.stderr, strconv.Quote(logFile)) || strings.Contains(got.stderr, version.stderr) {
			t.Fatalf("expected a log failure in stderr and no child stderr: %q", got.stderr)
		}
	})

	caseRun("concurrent first launch creates once and preserves edits", func(t *testing.T, f wrapperFixture, _, userConfig string) {
		// Run from two working directories against the same absent user config.
		neighbor := filepath.Join(realDir, wrapperExe("agy"))
		wrapperHardlink(t, f.helper, neighbor)
		t.Cleanup(func() { configRemove(t, neighbor) })
		other := f
		other.cwd = filepath.Join(filepath.Dir(f.cwd), "other-cwd")
		wrapperMkdir(t, other.cwd)

		launchTogether := func() int {
			t.Helper()
			type launch struct {
				cmd         *exec.Cmd
				out, stderr bytes.Buffer
			}
			ctx, cancel := context.WithTimeout(t.Context(), wrapperTimeout)
			defer cancel()
			var launches [8]launch
			for i := range launches {
				fixture := f
				if i%2 != 0 {
					fixture = other
				}
				r := &launches[i]
				r.cmd = fixture.command(ctx, fixture.wrapper, fixture.env, "--version")
				r.cmd.Stdout, r.cmd.Stderr = &r.out, &r.stderr
				if err := r.cmd.Start(); err != nil {
					cancel()
					for j := range i {
						_ = launches[j].cmd.Wait()
					}
					t.Fatal(err)
				}
			}
			announcements := 0
			for i := range launches {
				r := &launches[i]
				err := r.cmd.Wait()
				if err != nil || r.out.String() != version.out || !strings.HasSuffix(r.stderr.String(), version.stderr) {
					t.Errorf("launch %d: err=%v stdout=%q stderr=%q", i, err, r.out.String(), r.stderr.String())
				}
				for line := range strings.SplitSeq(strings.TrimSuffix(r.stderr.String(), version.stderr), "\n") {
					if line == "" {
						continue
					}
					if strings.Contains(line, strconv.Quote(userConfig)) {
						announcements++
						continue
					}
					if runtime.GOOS == "windows" && strings.HasPrefix(line, "agyc: предупреждение:") && strings.Contains(strings.ToLower(line), "режим разработчика") {
						continue
					}
					t.Errorf("launch %d: wrong creation diagnostic: %q", i, line)
				}
			}
			return announcements
		}

		if got := launchTogether(); got != 1 {
			t.Fatalf("creation announcements: got %d, want 1", got)
		}
		configAbsent(t, filepath.Join(f.cwd, "config.yaml"))
		configAbsent(t, filepath.Join(other.cwd, "config.yaml"))
		original := configRead(t, userConfig)
		if strings.TrimSpace(original) == "" {
			t.Fatal("first launch left an empty config file")
		}
		edited := original + "\n# keep this user edit\n"
		configWrite(t, userConfig, edited)
		if got := launchTogether(); got != 0 {
			t.Errorf("announced config creation %d times for existing config", got)
		}
		if configRead(t, userConfig) != edited {
			t.Fatal("concurrent launches overwrote the existing config")
		}
	})

	caseRun("dangling config link does not fall back", func(t *testing.T, f wrapperFixture, _, userConfig string) {
		configWrite(t, userConfig, configYAML(t, f.helper, ""))
		missing := filepath.Join(f.cwd, "missing.yaml")
		wrapperSymlink(t, missing, filepath.Join(f.cwd, "config.yaml"))
		configFailure(t, invoke(t, f))
		configAbsent(t, missing)
	})

	caseRun("unreadable config does not fall back", func(t *testing.T, f wrapperFixture, _, userConfig string) {
		if runtime.GOOS == "windows" {
			t.Skip("chmod cannot remove Windows read permission")
		}
		configWrite(t, userConfig, configYAML(t, f.helper, ""))
		blocked := filepath.Join(f.cwd, "config.yaml")
		configWrite(t, blocked, configYAML(t, f.helper, ""))
		if err := os.Chmod(blocked, 0); err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(blocked)
		if err == nil {
			_ = file.Close()
			t.Skip("current credentials can read mode 000 files")
		}
		if !errors.Is(err, os.ErrPermission) {
			t.Fatal(err)
		}
		configFailure(t, invoke(t, f))
	})

	caseRun("strict YAML without secret echoes", func(t *testing.T, f wrapperFixture, _, userConfig string) {
		// A working neighbor ensures that accepting a coerced target or an
		// otherwise malformed document cannot fail merely on target lookup.
		neighbor := filepath.Join(realDir, wrapperExe("agy"))
		wrapperHardlink(t, f.helper, neighbor)
		t.Cleanup(func() { configRemove(t, neighbor) })
		configWrite(t, userConfig, configYAML(t, f.helper, ""))
		valid := configYAML(t, f.helper, "")
		for _, tc := range []struct{ name, yaml string }{
			{"unknown key", configProbeSecret + ": valid\n"},
			{"duplicate key", "target_path: " + configProbeSecret + "\ntarget_path: other\n"},
			{"integer value", "target_path: 42 # " + configProbeSecret + "\n"},
			{"sequence value", "proxy_url: [" + configProbeSecret + "]\n"},
			{"extra document", valid + "\n---\n# " + configProbeSecret + "\n{}\n"},
			{"size limit", valid + "\n# " + configProbeSecret + strings.Repeat("x", 64*1024) + "\n"},
			{"invalid proxy URL", "proxy_url: 'http://user:" + configProbeSecret + "@[bad'\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				configWrite(t, filepath.Join(f.cwd, "config.yaml"), tc.yaml)
				got := invoke(t, f)
				configFailure(t, got)
				if strings.Contains(got.stderr, version.stderr) {
					t.Fatalf("child ran with invalid config: %q", got.stderr)
				}
			})
		}
	})

	caseRun("Unix XDG absolute and HOME fallback", func(t *testing.T, f wrapperFixture, home, userConfig string) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows uses its own user config directory")
		}
		fallback := filepath.Join(home, ".config", "agyc", "config.yaml")
		configWrite(t, userConfig, configYAML(t, f.helper, ""))
		configWrite(t, fallback, configYAML(t, "missing-from-home", ""))
		wantWrapperResult(t, invoke(t, f), version)

		configWrite(t, fallback, configYAML(t, f.helper, ""))
		configWrite(t, filepath.Join(f.cwd, "relative-xdg", "agyc", "config.yaml"), configYAML(t, "missing-from-relative-xdg", ""))
		for _, xdg := range []string{"relative-xdg", ""} {
			f.env = append(f.env, "XDG_CONFIG_HOME="+xdg)
			wantWrapperResult(t, invoke(t, f), version)
		}
	})

	caseRun("official terminal slot without PATH", func(t *testing.T, f wrapperFixture, home, _ string) {
		configWrite(t, filepath.Join(f.cwd, "config.yaml"), "")
		var bin string
		if runtime.GOOS == "windows" {
			localAppData := filepath.Join(home, "AppData", "Local")
			f.env = append(f.env, "LOCALAPPDATA="+localAppData, "PATH=")
			bin = filepath.Join(localAppData, "agy", "bin")
		} else {
			f.env = append(f.env, "PATH=")
			bin = filepath.Join(home, ".local", "bin")
		}
		configFailure(t, invoke(t, f))
		if err := os.MkdirAll(bin, 0o700); err != nil {
			t.Fatal(err)
		}
		wrapperHardlink(t, f.helper, filepath.Join(bin, wrapperExe("agy")))
		wantWrapperResult(t, invoke(t, f), version)
	})
}

func configFailure(t *testing.T, got wrapperResult) {
	t.Helper()
	if strings.Contains(got.out, configProbeSecret) || strings.Contains(got.stderr, configProbeSecret) {
		t.Fatal("CLI diagnostic leaked a secret marker")
	}
	if got.code == 0 || got.out != "" || strings.TrimSpace(got.stderr) == "" {
		t.Fatalf("expected companion failure with clean stdout and stderr diagnostic: %+v", got)
	}
}

func configYAML(t *testing.T, target, log string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"target_path": target, "log_output": log, "install_symlink": false})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func configWrite(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func configRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func configRemove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Error(err)
	}
}

func configAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be absent, stat error: %v", path, err)
	}
}
