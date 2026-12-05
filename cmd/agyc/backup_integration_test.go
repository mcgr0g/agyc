package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestBackupCLI(t *testing.T) {
	f := newWrapperFixture(t)
	const input = "17\n"
	direct := f.capture(t, f.helper, f.env, input, "normal")
	writeConfig := func(t *testing.T, path, root string) {
		t.Helper()
		configWrite(t, path, fmt.Sprintf("target_path: %s\nbackup_dir: %s\ninstall_symlink: false\n", strconv.Quote(f.helper), strconv.Quote(root)))
	}

	t.Run("backup from real executable config without consuming stdin", func(t *testing.T) {
		cwdConfig := filepath.Join(f.cwd, "config.yaml")
		if err := os.Remove(cwdConfig); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.configure(t, f.helper, "") })
		dir := filepath.Dir(f.wrapper)
		config := filepath.Join(dir, "config.yaml")
		writeConfig(t, config, "archive")
		t.Cleanup(func() {
			if err := os.Remove(config); err != nil {
				t.Error(err)
			}
		})

		env := append(append([]string(nil), f.env...), "WRAPPER_TEST_VERSION=check", "AGY_CLI_DISABLE_AUTO_UPDATE=false")
		wantWrapperResult(t, f.capture(t, f.wrapper, env, input, "normal"), direct)
		archive := filepath.Join(dir, "archive", runtime.GOOS+"-"+runtime.GOARCH, "1.2.3", wrapperExe("agy"))
		original, err := os.ReadFile(f.helper)
		if err != nil {
			t.Fatal(err)
		}
		copy, err := os.ReadFile(archive)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(copy, original) {
			t.Fatal("байты бэкапа не совпали с запущенным бинарником")
		}
	})

	t.Run("unknown version does not publish or leak probe output", func(t *testing.T) {
		writeConfig(t, filepath.Join(f.cwd, "config.yaml"), "unknown-archive")
		env := append(append([]string(nil), f.env...), "WRAPPER_TEST_VERSION=opaque")
		got := f.capture(t, f.wrapper, env, input, "normal")
		if got.code != direct.code || got.out != direct.out || !strings.HasSuffix(got.stderr, direct.stderr) ||
			!strings.Contains(got.stderr, "запуск без резервной копии") || strings.Contains(got.stderr, "private-test-marker") {
			t.Fatalf("неизвестная версия: код=%d stdout=%q stderr=%q", got.code, got.out, got.stderr)
		}
		if _, err := os.Lstat(filepath.Join(f.cwd, "unknown-archive")); !os.IsNotExist(err) {
			t.Fatalf("при неизвестной версии архив не должен создаваться: %v", err)
		}
	})

	t.Run("archive publication failure stops before normal launch", func(t *testing.T) {
		configWrite(t, filepath.Join(f.cwd, "blocked"), "regular file")
		writeConfig(t, filepath.Join(f.cwd, "config.yaml"), "blocked/archive")
		got := f.capture(t, f.wrapper, f.env, input, "normal")
		if got.code == 0 || got.out != "" || got.stderr == "" || strings.Contains(got.stderr, "version stderr") {
			t.Fatalf("отказ архива: код=%d stdout=%q stderr=%q", got.code, got.out, got.stderr)
		}
	})
}

func TestReleaseSlotUnlockedAfterStart(t *testing.T) {
	f := newWrapperFixture(t)
	configWrite(t, filepath.Join(f.cwd, "config.yaml"), fmt.Sprintf("target_path: %s\ntarget_version: '1.2.3'\ninstall_symlink: false\n", strconv.Quote(f.helper)))
	f.duplex(t, func() {
		wantWrapperResult(t, f.capture(t, f.wrapper, f.env, "", "release"), wrapperResult{0, "1.2.3\n", ""})
	})
}
