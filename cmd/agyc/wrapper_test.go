package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

const wrapperTimeout = 5 * time.Second

type wrapperFixture struct {
	wrapper, helper, cwd string
	env                  []string
}

func newWrapperFixture(t *testing.T) wrapperFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := wrapperFixture{
		wrapper: filepath.Join(root, "real", wrapperExe("agyc")),
		helper:  filepath.Join(root, wrapperExe("helper")),
		cwd:     filepath.Join(root, "cwd"),
		env: []string{
			"HOME=" + root, "USERPROFILE=" + root,
			"XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
			"XDG_DATA_HOME=" + filepath.Join(root, "data"),
			"APPDATA=" + filepath.Join(root, "config"),
			"LOCALAPPDATA=" + filepath.Join(root, "data"),
			"TMPDIR=" + root, "TEMP=" + root, "TMP=" + root,
			"GOMAXPROCS=2",
		},
	}
	if runtime.GOOS == "windows" {
		f.env = append(f.env, "SystemRoot="+os.Getenv("SystemRoot"))
	}
	wrapperMkdir(t, f.cwd)
	wrapperMkdir(t, filepath.Dir(f.wrapper))

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	for _, build := range []struct{ output, pkg string }{
		{f.wrapper, "."}, {f.helper, "./testdata/helper"},
	} {
		cmd := exec.CommandContext(ctx, "go", "build", "-o", build.output, build.pkg)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH,
			"GOTOOLCHAIN=local", "GOPROXY=off", "GONOPROXY=none", "GOSUMDB=off", "GOVCS=*:off", "GOWORK=off", "GOFLAGS=",
			"GOTELEMETRYDIR="+filepath.Join(root, "telemetry"))
		cmd.WaitDelay = time.Second
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s (нужны локальные Go и кэш зависимостей): %v\n%s", build.pkg, err, out)
		}
	}
	f.configure(t, f.helper, "")
	return f
}

func wrapperExe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func wrapperMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func wrapperSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.Errno(1314))) {
			t.Skipf("нет прав для создания символической ссылки: %v", err)
		}
		t.Fatal(err)
	}
}

func wrapperHardlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Link(target, link); err != nil {
		t.Fatal(err)
	}
}

func (f wrapperFixture) configure(t *testing.T, target, proxy string) {
	t.Helper()
	cfg := map[string]any{"install_symlink": false}
	if target != "" {
		cfg["target_path"] = target
	}
	if proxy != "" {
		cfg["proxy_url"] = proxy
	}
	data, err := json.Marshal(cfg) // YAML принимает JSON; пути могут содержать кавычки и обратные слеши.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.cwd, "config.yaml"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f wrapperFixture) command(ctx context.Context, entry string, env []string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, entry, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = f.cwd, env, time.Second
	return cmd
}

type wrapperResult struct {
	code        int
	out, stderr string
}

func (f wrapperFixture) capture(t *testing.T, entry string, env []string, input string, args ...string) wrapperResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wrapperTimeout)
	defer cancel()
	cmd := f.command(ctx, entry, env, args...)
	var out, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(input), &out, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if ctx.Err() != nil || (err != nil && !errors.As(err, &exit)) {
		t.Fatalf("%s %q: %v (context: %v), stdout=%q stderr=%q", entry, args, err, ctx.Err(), out.String(), stderr.String())
	}
	return wrapperResult{cmd.ProcessState.ExitCode(), out.String(), stderr.String()}
}

func wantWrapperResult(t *testing.T, got, want wrapperResult) {
	t.Helper()
	if got != want {
		t.Fatalf("получено код=%d stdout=%q stderr=%q; ожидалось код=%d stdout=%q stderr=%q",
			got.code, got.out, got.stderr, want.code, want.out, want.stderr)
	}
}

func TestWrapperProtocol(t *testing.T) {
	f := newWrapperFixture(t)
	root := filepath.Dir(f.cwd)
	links := filepath.Join(root, "links")
	wrapperMkdir(t, links)
	link := filepath.Join(links, wrapperExe("agyc"))
	version := wrapperResult{0, "1.2.3\n", "version stderr\n"}

	streamCases := func(t *testing.T, entry string) {
		for _, args := range [][]string{nil, {"--", "строка с пробелом", "", "日本語"}} {
			for _, code := range []int{0, 17} {
				input := strconv.Itoa(code) + "\n"
				direct := f.capture(t, f.helper, f.env, input, args...)
				metadata, payload, _ := strings.Cut(direct.out, "\n")
				var got struct {
					Cwd  string   `json:"cwd"`
					Args []string `json:"args"`
				}
				if err := json.Unmarshal([]byte(metadata), &got); err != nil || got.Cwd != f.cwd || !slices.Equal(got.Args, args) {
					t.Fatalf("метаданные helper %q: ожидались cwd=%q args=%q (ошибка JSON: %v)", metadata, f.cwd, args, err)
				}
				wantWrapperResult(t, wrapperResult{direct.code, payload, direct.stderr}, wrapperResult{code, "\x00\xffstdout:" + input, "\x00\xfestderr:\r\n"})
				wantWrapperResult(t, f.capture(t, entry, f.env, input, args...), direct)
			}
		}
	}
	t.Run("argv-cwd-streams-exit", func(t *testing.T) { streamCases(t, f.wrapper) })
	t.Run("symlink-entry", func(t *testing.T) {
		wrapperSymlink(t, f.wrapper, link)
		t.Cleanup(func() {
			if err := os.Remove(link); err != nil {
				t.Error(err)
			}
		})
		streamCases(t, link)
	})
	t.Run("version", func(t *testing.T) {
		wantWrapperResult(t, f.capture(t, f.helper, f.env, "", "--version"), version)
		wantWrapperResult(t, f.capture(t, f.wrapper, f.env, "", "--version"), version)
	})
	t.Run("duplex-before-eof", func(t *testing.T) { f.duplex(t, nil) })
	t.Run("proxy-environment", func(t *testing.T) { f.proxyEnvironment(t) })
	t.Run("missing-target", func(t *testing.T) {
		f.configure(t, filepath.Join(root, "отсутствующий helper"), "")
		f.refused(t, f.env, false)
	})
	for _, symbolic := range []bool{false, true} {
		name := "hardlink"
		if symbolic {
			name = "symlink"
		}
		t.Run("recursive-"+name, func(t *testing.T) {
			dir := t.TempDir()
			alias := filepath.Join(dir, wrapperExe("alias"))
			wrapperHardlink(t, f.wrapper, alias)
			// Если проверка идентичности сломается, копия agyc найдёт настоящего
			// соседа: максимум один лишний agyc, без цепочки рекурсивных запусков.
			wrapperHardlink(t, f.helper, filepath.Join(dir, wrapperExe("agy")))
			if symbolic {
				target := filepath.Join(dir, wrapperExe("symbolic"))
				wrapperSymlink(t, alias, target)
				alias = target
			}
			f.configure(t, alias, "")
			f.refused(t, f.env, true)
		})
	}
	t.Run("real-neighbor-before-config", func(t *testing.T) {
		neighbor := filepath.Join(filepath.Dir(f.wrapper), wrapperExe("agy"))
		wrapperHardlink(t, f.helper, neighbor)
		t.Cleanup(func() {
			if err := os.Remove(neighbor); err != nil {
				t.Error(err)
			}
		})
		f.configure(t, filepath.Join(root, "missing"), "")
		wantWrapperResult(t, f.capture(t, f.wrapper, f.env, "", "--version"), version)
		t.Run("through-symlink", func(t *testing.T) {
			wrapperSymlink(t, f.wrapper, link)
			wrapperSymlink(t, f.wrapper, filepath.Join(links, wrapperExe("agy")))
			wantWrapperResult(t, f.capture(t, link, f.env, "", "--version"), version)
		})
	})
	t.Run("alias-neighbor-falls-back-to-relative-target", func(t *testing.T) {
		neighbor := filepath.Join(filepath.Dir(f.wrapper), wrapperExe("agy"))
		wrapperHardlink(t, f.wrapper, neighbor)
		t.Cleanup(func() {
			if err := os.Remove(neighbor); err != nil {
				t.Error(err)
			}
		})
		rel, err := filepath.Rel(f.cwd, f.helper)
		if err != nil {
			t.Fatal(err)
		}
		f.configure(t, rel, "")
		wantWrapperResult(t, f.capture(t, f.wrapper, f.env, "", "--version"), version)
	})
	t.Run("no-path-search", func(t *testing.T) {
		pathBin := filepath.Join(root, "path-bin")
		wrapperMkdir(t, pathBin)
		wrapperHardlink(t, f.helper, filepath.Join(pathBin, wrapperExe("agy")))
		f.configure(t, "", "")
		f.refused(t, append(slices.Clone(f.env), "PATH="+pathBin), false)
	})
}

func (f wrapperFixture) duplex(t *testing.T, afterFirstReply func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wrapperTimeout)
	defer cancel()
	cmd := f.command(ctx, f.wrapper, append(slices.Clone(f.env), "WRAPPER_TEST_MODE=duplex"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdout.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := context.AfterFunc(ctx, func() {
		stdin.Close()
		stdout.Close()
	})
	defer stop()
	waited := false
	defer func() {
		if !waited {
			cancel()
			cmd.Wait()
		}
	}()
	reader := bufio.NewReader(stdout)
	for i, request := range []string{"first\n", "second\n"} {
		if _, err := stdin.Write([]byte(request)); err != nil {
			t.Fatal(err)
		}
		if line, err := reader.ReadString('\n'); err != nil || line != "reply:"+request {
			t.Fatalf("ответ до EOF на %q: %q, %v", request, line, err)
		}
		if i == 0 && afterFirstReply != nil {
			afterFirstReply()
		}
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if b, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("ожидался EOF после закрытия stdin, получено: байт=%q, ошибка=%v", b, err)
	}
	err = cmd.Wait()
	waited = true
	if err != nil || ctx.Err() != nil || stderr.Len() != 0 {
		t.Fatalf("после EOF: %v (context: %v), stderr=%q", err, ctx.Err(), stderr.String())
	}
}

func (f wrapperFixture) proxyEnvironment(t *testing.T) {
	t.Helper()
	const proxy = "http://127.0.0.1:43123"
	const update = "AGY_CLI_DISABLE_AUTO_UPDATE"
	f.configure(t, f.helper, proxy)
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY"} {
		mixed := strings.ToLower(key[:1]) + key[1:]
		variants := []string{mixed}
		if runtime.GOOS != "windows" {
			variants = append(variants, key, strings.ToLower(key), key[:1]+strings.ToLower(key[1:]))
		}
		for _, variant := range variants {
			t.Setenv(variant, "old-"+variant)
		}
	}
	t.Setenv(update, "false")
	before := os.Environ()
	env := append(slices.Clone(f.env), "WRAPPER_TEST_MODE=env")
	for _, entry := range before {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", update:
			env = append(env, entry)
		}
	}
	result := f.capture(t, f.wrapper, env, "")
	if result.code != 0 || result.stderr != "" {
		t.Fatalf("ожидалось окружение helper: %+v", result)
	}
	var got []string
	if err := json.Unmarshal([]byte(result.out), &got); err != nil {
		t.Fatal(err)
	}
	want := []string{update + "=true"}
	for _, entry := range []string{"HTTP_PROXY=" + proxy, "HTTPS_PROXY=" + proxy, "NO_PROXY=localhost,127.0.0.1,::1"} {
		want = append(want, entry)
		if runtime.GOOS != "windows" {
			key, value, _ := strings.Cut(entry, "=")
			want = append(want, strings.ToLower(key)+"="+value)
		}
	}
	if runtime.GOOS == "windows" {
		for i, entry := range got {
			key, value, _ := strings.Cut(entry, "=")
			got[i] = strings.ToUpper(key) + "=" + value
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("окружение helper: получено %q, ожидалось %q", got, want)
	}
	after := os.Environ()
	slices.Sort(before)
	slices.Sort(after)
	if !slices.Equal(before, after) {
		t.Fatal("окружение родителя изменилось")
	}
}

func (f wrapperFixture) refused(t *testing.T, env []string, recursion bool) {
	t.Helper()
	result := f.capture(t, f.wrapper, env, "")
	diagnostic := strings.ToLower(result.stderr)
	if result.code <= 0 || result.out != "" || !utf8.ValidString(result.stderr) || !strings.ContainsFunc(diagnostic, func(r rune) bool { return r >= 'а' && r <= 'я' }) {
		t.Fatalf("ожидался отказ с русской диагностикой только в stderr: %+v", result)
	}
	if recursion && !slices.ContainsFunc([]string{"сам agyc", "рекурси", "самого себя", "совпада"}, func(word string) bool {
		return strings.Contains(diagnostic, word)
	}) {
		t.Fatalf("непонятная диагностика рекурсии: %q", result.stderr)
	}
}
