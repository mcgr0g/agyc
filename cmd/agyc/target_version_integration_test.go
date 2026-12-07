package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTargetVersionCLI(t *testing.T) {
	const current, older = "1.2.3", "1.2.2"
	f := newWrapperFixture(t)
	oldHelper := filepath.Join(filepath.Dir(f.helper), wrapperExe("helper-old"))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-ldflags", "-X main.releaseVersion="+older, "-o", oldHelper, "./testdata/helper")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH,
		"GOTOOLCHAIN=local", "GOPROXY=off", "GONOPROXY=none", "GOSUMDB=off", "GOVCS=*:off", "GOWORK=off", "GOFLAGS=",
		"GOTELEMETRYDIR="+filepath.Join(filepath.Dir(f.helper), "telemetry"))
	build.WaitDelay = time.Second
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build ./testdata/helper для версии %s: %v\n%s", older, err, out)
	}

	read := func(t *testing.T, path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	write := func(t *testing.T, path string, data []byte, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, data, mode); err != nil {
			t.Fatal(err)
		}
	}
	stat := func(t *testing.T, path string) os.FileInfo {
		t.Helper()
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		// SameFile forces the identity snapshot on Windows before the slot is replaced.
		if !os.SameFile(info, info) {
			t.Fatalf("не удалось зафиксировать идентичность %q", path)
		}
		return info
	}
	currentBytes, olderBytes := read(t, f.helper), read(t, oldHelper)
	archiveFile := func(f wrapperFixture, version, name string) string {
		return filepath.Join(f.cwd, "archive", runtime.GOOS+"-"+runtime.GOARCH, version, name)
	}
	configure := func(t *testing.T, f wrapperFixture, target, version string) {
		t.Helper()
		configWrite(t, filepath.Join(f.cwd, "config.yaml"), fmt.Sprintf("target_path: %s\nbackup_dir: archive\ntarget_version: %s\ninstall_symlink: false\n", strconv.Quote(target), strconv.Quote(version)))
	}
	checkResult := func(t *testing.T, got wrapperResult, version string, diagnostic bool) {
		t.Helper()
		if version == "" {
			if got.code == 0 || got.out != "" {
				t.Fatalf("ожидался отказ без запуска: %+v", got)
			}
		} else if got.code != 0 || got.out != version+"\n" {
			t.Fatalf("ожидался запуск версии %s: %+v", version, got)
		}
		if (got.stderr != "") != diagnostic || strings.Contains(got.stderr, "private-test-marker") || strings.Contains(got.stderr, "version stderr") {
			t.Fatalf("неожиданная диагностика: %q", got.stderr)
		}
	}
	newSlot := func(t *testing.T, archive bool) (wrapperFixture, string) {
		t.Helper()
		f := f
		f.cwd = t.TempDir()
		slot := filepath.Join(f.cwd, wrapperExe("agy"))
		if archive {
			write(t, slot, olderBytes, 0o700)
			configure(t, f, slot, "")
			checkResult(t, f.capture(t, f.wrapper, f.env, "", "release"), older, false)
		}
		write(t, slot, currentBytes, 0o700)
		return f, slot
	}
	checkSlot := func(t *testing.T, slot string, before os.FileInfo, replaced bool) {
		t.Helper()
		wantBytes := currentBytes
		if replaced {
			wantBytes = olderBytes
		}
		if os.SameFile(before, stat(t, slot)) == replaced || !bytes.Equal(read(t, slot), wantBytes) {
			t.Fatalf("неожиданное состояние слота %q после запуска (ожидалась замена: %t)", slot, replaced)
		}
	}

	for _, tc := range []struct {
		name, target, launched string
		archive, diagnostic    bool
		alter, probe           string
	}{
		{name: "empty", launched: current},
		{name: "equal", target: current, launched: current},
		{name: "higher", target: "1.2.4", launched: current, diagnostic: true},
		{name: "missing older release", target: older, launched: current, diagnostic: true},
		{name: "verified older release", target: older, launched: older, archive: true, diagnostic: true},
		{name: "corrupt older release", target: older, archive: true, diagnostic: true, alter: "bytes"},
		{name: "foreign older release", target: older, archive: true, diagnostic: true, alter: "platform"},
		{name: "invalid target before probing", target: "not-semver", diagnostic: true, probe: "forbidden"},
		{name: "unknown current release", target: older, diagnostic: true, probe: "opaque"},
		{name: "symlink is not a replacement slot", target: older, archive: true, diagnostic: true, alter: "symlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, slot := newSlot(t, tc.archive)
			before := stat(t, slot)
			target := slot
			var oldLink os.FileInfo
			switch tc.alter {
			case "bytes":
				write(t, archiveFile(f, older, wrapperExe("agy")), currentBytes, 0o700)
			case "platform":
				path := archiveFile(f, older, "metadata.json")
				var metadata map[string]any
				if err := json.Unmarshal(read(t, path), &metadata); err != nil {
					t.Fatal(err)
				}
				metadata["goarch"] = "foreign-architecture"
				data, err := json.Marshal(metadata)
				if err != nil {
					t.Fatal(err)
				}
				write(t, path, data, 0o600)
			case "symlink":
				target = filepath.Join(f.cwd, wrapperExe("link"))
				wrapperSymlink(t, slot, target)
				oldLink = stat(t, target)
			}
			configure(t, f, target, tc.target)
			env := f.env
			marker := filepath.Join(f.cwd, "probe-marker")
			if tc.probe != "" {
				env = append(append([]string(nil), env...), "WRAPPER_TEST_PROBE_MARKER="+marker, "WRAPPER_TEST_VERSION=opaque")
			}
			checkResult(t, f.capture(t, f.wrapper, env, "", "release"), tc.launched, tc.diagnostic)
			checkSlot(t, slot, before, tc.launched == older)
			switch tc.probe {
			case "forbidden":
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("неверная цель должна быть отклонена до --version: %v", err)
				}
			case "opaque":
				stat(t, marker)
				if _, err := os.Stat(filepath.Join(f.cwd, "archive")); !os.IsNotExist(err) {
					t.Fatalf("неизвестная версия не должна публиковать бэкап: %v", err)
				}
			}
			if tc.launched == older && !bytes.Equal(read(t, archiveFile(f, current, wrapperExe("agy"))), currentBytes) {
				t.Fatal("архив исходной версии не совпадает с исходным бинарником")
			}
			if oldLink != nil {
				link, err := os.Readlink(target)
				if err != nil || link != slot || !os.SameFile(oldLink, stat(t, target)) {
					t.Fatalf("симлинк был изменён: target=%q, error=%v", link, err)
				}
			}
		})
	}

	t.Run("concurrent launches share the restored slot", func(t *testing.T) {
		f, slot := newSlot(t, true)
		before := stat(t, slot)
		configure(t, f, slot, older)
		ctx, cancel := context.WithTimeout(t.Context(), wrapperTimeout)
		defer cancel()
		type result struct {
			wrapperResult
			info os.FileInfo
			err  error
		}
		start := make(chan struct{})
		done := make(chan result, 2)
		for range cap(done) {
			go func() {
				cmd := f.command(ctx, f.wrapper, f.env, "release")
				var out, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &out, &stderr
				<-start
				err := cmd.Run()
				got := result{wrapperResult: wrapperResult{cmd.ProcessState.ExitCode(), out.String(), stderr.String()}, err: err}
				if err == nil {
					got.info, got.err = os.Lstat(slot)
					if got.err == nil {
						_ = os.SameFile(got.info, got.info)
					}
				}
				done <- got
			}()
		}
		close(start)
		first, second := <-done, <-done
		restores := 0
		for _, got := range []result{first, second} {
			if got.err != nil {
				t.Fatalf("конкурентный запуск: %v, stdout=%q stderr=%q", got.err, got.out, got.stderr)
			}
			restored := strings.Contains(got.stderr, "восстановлен из локального бэкапа")
			if restored {
				restores++
			}
			checkResult(t, got.wrapperResult, older, restored)
		}
		if restores != 1 {
			t.Fatalf("ожидался ровно один откат: первый stderr=%q, второй stderr=%q", first.stderr, second.stderr)
		}
		checkSlot(t, slot, before, true)
		if !os.SameFile(first.info, second.info) {
			t.Fatal("конкурентные запуски увидели разные inode после отката")
		}
		checkResult(t, f.capture(t, f.wrapper, f.env, "", "release"), older, false)
		if !os.SameFile(first.info, stat(t, slot)) {
			t.Fatal("повторный запуск заменил уже восстановленный слот")
		}
	})
}
