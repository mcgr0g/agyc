package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"agy-companion/internal/proxy"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	self, err := executablePath()
	if err != nil {
		return fail(os.Stderr, err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fail(os.Stderr, errors.New("не удалось определить рабочий каталог; запустите agyc из доступного каталога"))
	}
	cfg, err := loadConfig(cwd, filepath.Dir(self))
	if err != nil {
		return fail(os.Stderr, err)
	}
	if cfg.Created {
		fmt.Fprintf(os.Stderr, "agyc: создан конфиг %q\n", cfg.Path)
	}
	log, err := openDiagnosticLog(cfg.LogOutput)
	if err != nil {
		return fail(os.Stderr, err)
	}
	if log != os.Stderr {
		defer log.Close()
	}
	desired, err := requestedVersion(cfg.TargetVersion)
	if err != nil {
		return fail(log, err)
	}
	target, err := resolveTarget(self, cfg.TargetPath)
	if err != nil {
		return fail(log, err)
	}
	if cfg.InstallSymlink {
		if err := installUserLink(self); err != nil {
			fmt.Fprintf(log, "agyc: предупреждение: %v\n", err)
		}
	}

	proxyForChild := cfg.ProxyURL
	if cfg.UpstreamProxy != "" {
		localProxy, err := proxy.Start(context.Background(), proxy.Config{
			UpstreamURL: cfg.UpstreamProxy,
		})
		if err != nil {
			return fail(log, err)
		}
		defer func() { _ = localProxy.Close() }()
		proxyForChild = localProxy.HTTPProxyURL()
	}

	release := func() {}
	if desired != nil {
		release, err = lockReleaseSlot(target.path, log)
		if err != nil {
			return fail(log, err)
		}
		defer release()
		// Пока ожидали блокировку, другой agyc мог заменить бинарник.
		checked, err := resolveTarget(self, cfg.TargetPath)
		if err != nil {
			return fail(log, err)
		}
		if checked.path != target.path || checked.slot != target.slot {
			return fail(log, errors.New("путь к agy изменился во время ожидания; повторите запуск"))
		}
		target = checked
	}
	env := childEnvironment(proxyForChild)
	if err := prepareRelease(target, cfg.BackupDir, desired, env, log); err != nil {
		return fail(log, err)
	}
	cmd := exec.CommandContext(context.Background(), target.path, args...) //nolint:gosec // G702: target.path проверен до запуска, args передаются напрямую без shell
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = env
	if err := startAndWait(cmd, log, release); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exitStatus(exit)
		}
		return fail(log, errors.New("не удалось запустить или дождаться agy; проверьте права и совместимость бинарника"))
	}
	return 0
}

func fail(log io.Writer, err error) int {
	fmt.Fprintln(log, "agyc:", err)
	return 1
}

func openDiagnosticLog(path string) (*os.File, error) {
	if path == "" || path == "stderr" {
		return os.Stderr, nil
	}
	fmt.Fprintf(os.Stderr, "agyc: журнал %q\n", path)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, errors.New("не удалось создать каталог журнала; проверьте log_output и права доступа")
	}
	log, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, errors.New("не удалось открыть журнал; проверьте log_output и права доступа")
	}
	return log, nil
}

func executablePath() (string, error) {
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		return "", errors.New("не удалось определить реальный путь agyc; проверьте файл и ссылки")
	}
	return self, nil
}

type targetFile struct {
	slot string
	path string
	info os.FileInfo
}

func resolveTarget(self, explicit string) (targetFile, error) {
	selfInfo, err := os.Stat(self)
	if err != nil {
		return targetFile{}, errors.New("не удалось проверить файл agyc; проверьте права доступа")
	}

	name := "agy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	neighbor := filepath.Join(filepath.Dir(self), name)
	if _, err := os.Lstat(neighbor); err == nil {
		target, same, err := checkTarget(neighbor, self, selfInfo)
		if err != nil {
			return targetFile{}, err
		}
		if !same {
			return target, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return targetFile{}, errors.New("не удалось проверить agy рядом с agyc; проверьте права и ссылки")
	}

	if explicit != "" {
		target, same, err := checkTarget(explicit, self, selfInfo)
		if same {
			return targetFile{}, errors.New("target_path указывает на сам agyc; укажите отдельный бинарник agy")
		}
		return target, err
	}
	if preset, ok := defaultTargetPath(name); ok {
		if _, err := os.Lstat(preset); !errors.Is(err, os.ErrNotExist) {
			target, same, err := checkTarget(preset, self, selfInfo)
			if same {
				return targetFile{}, errors.New("путь стандартной установки agy указывает на сам agyc; задайте target_path в config.yaml")
			}
			return target, err
		}
	}
	return targetFile{}, errors.New("не найден отдельный agy; укажите target_path в config.yaml")
}

func defaultTargetPath(name string) (string, bool) {
	if runtime.GOOS == "windows" {
		dir := os.Getenv("LOCALAPPDATA")
		if !filepath.IsAbs(dir) {
			return "", false
		}
		return filepath.Join(dir, "agy", "bin", name), true
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", false
	}
	return filepath.Join(home, ".local", "bin", name), true
}

func checkTarget(candidate, self string, selfInfo os.FileInfo) (targetFile, bool, error) {
	path, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return targetFile{}, false, errors.New("не удалось разрешить путь к agy; проверьте файл, права и ссылки")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return targetFile{}, false, errors.New("не удалось проверить файл agy; проверьте файл и права доступа")
	}
	if path == self || os.SameFile(info, selfInfo) {
		return targetFile{}, true, nil
	}
	if !info.Mode().IsRegular() || !isExecutable(path, info) {
		return targetFile{}, false, errors.New("цель не является обычным исполняемым файлом; укажите бинарник agy")
	}
	return targetFile{slot: candidate, path: path, info: info}, false, nil
}

func childEnvironment(proxyURL string) []string {
	inherited := os.Environ()
	env := inherited[:0]
	for _, entry := range inherited {
		key, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, "AGY_CLI_DISABLE_AUTO_UPDATE") {
			continue
		}
		if proxyURL != "" && (strings.EqualFold(key, "HTTP_PROXY") || strings.EqualFold(key, "HTTPS_PROXY") ||
			strings.EqualFold(key, "ALL_PROXY") || strings.EqualFold(key, "NO_PROXY")) {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "AGY_CLI_DISABLE_AUTO_UPDATE=true")
	if proxyURL != "" {
		const bypass = "localhost,127.0.0.1,::1"
		env = append(env, "HTTP_PROXY="+proxyURL, "HTTPS_PROXY="+proxyURL, "NO_PROXY="+bypass)
		if runtime.GOOS != "windows" {
			env = append(env, "http_proxy="+proxyURL, "https_proxy="+proxyURL, "no_proxy="+bypass)
		}
	}
	return env
}
