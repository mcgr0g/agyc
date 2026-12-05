package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"go.yaml.in/yaml/v3"
)

type config struct {
	TargetPath string `yaml:"target_path"`
	ProxyURL   string `yaml:"proxy_url"`
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	cfg, err := readConfig()
	if err != nil {
		return fail(err)
	}
	target, err := resolveTarget(cfg.TargetPath)
	if err != nil {
		return fail(err)
	}

	cmd := exec.Command(target, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = childEnvironment(cfg.ProxyURL)
	if err := startAndWait(cmd); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exitStatus(exit)
		}
		return fail(errors.New("не удалось запустить или дождаться agy; проверьте права и совместимость бинарника"))
	}
	return 0
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "agyc:", err)
	return 1
}

// В E1 читаем только явно подготовленный config.yaml из доверенного cwd.
func readConfig() (config, error) {
	var cfg config
	info, err := os.Stat("config.yaml")
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, errors.New("не удалось проверить config.yaml; проверьте файл и права доступа")
	}
	const maxConfigSize = 64 * 1024
	if !info.Mode().IsRegular() || info.Size() > maxConfigSize {
		return cfg, errors.New("config.yaml должен быть обычным файлом не больше 64 КиБ")
	}
	f, err := os.Open("config.yaml")
	if err != nil {
		return cfg, errors.New("не удалось открыть config.yaml; проверьте файл и права доступа")
	}
	defer f.Close()
	record := &io.LimitedReader{R: f, N: maxConfigSize + 1}
	decoder := yaml.NewDecoder(record)
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil && err != io.EOF {
		return cfg, errors.New("не удалось прочитать config.yaml; проверьте YAML и поля target_path, proxy_url")
	}
	var extra yaml.Node
	if decoder.Decode(&extra) != io.EOF || record.N == 0 {
		return cfg, errors.New("config.yaml должен содержать не больше одного документа размером до 64 КиБ")
	}
	if cfg.ProxyURL != "" {
		proxy, err := url.Parse(cfg.ProxyURL)
		if err != nil || proxy.Scheme != "http" || proxy.Hostname() == "" {
			return cfg, errors.New("proxy_url должен быть абсолютным URL HTTP-прокси")
		}
	}
	return cfg, nil
}

func resolveTarget(explicit string) (string, error) {
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		return "", errors.New("не удалось определить реальный путь agyc; проверьте файл и ссылки")
	}
	selfInfo, err := os.Stat(self)
	if err != nil {
		return "", errors.New("не удалось проверить файл agyc; проверьте права доступа")
	}

	name := "agy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	neighbor := filepath.Join(filepath.Dir(self), name)
	if _, err := os.Lstat(neighbor); err == nil {
		path, same, err := checkTarget(neighbor, self, selfInfo)
		if err != nil {
			return "", err
		}
		if !same {
			return path, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("не удалось проверить agy рядом с agyc; проверьте права и ссылки")
	}

	if explicit == "" {
		return "", errors.New("не найден отдельный agy рядом с agyc; укажите target_path в config.yaml")
	}
	path, same, err := checkTarget(explicit, self, selfInfo)
	if same {
		return "", errors.New("target_path указывает на сам agyc; укажите отдельный бинарник agy")
	}
	return path, err
}

func checkTarget(candidate, self string, selfInfo os.FileInfo) (string, bool, error) {
	path, err := filepath.Abs(candidate)
	if err == nil {
		path, err = filepath.EvalSymlinks(path)
	}
	if err != nil {
		return "", false, errors.New("не удалось разрешить путь к agy; проверьте файл, права и ссылки")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", false, errors.New("не удалось проверить файл agy; проверьте файл и права доступа")
	}
	if path == self || os.SameFile(info, selfInfo) {
		return "", true, nil
	}
	if !info.Mode().IsRegular() || !isExecutable(path, info) {
		return "", false, errors.New("цель не является обычным исполняемым файлом; укажите бинарник agy")
	}
	return path, false, nil
}

func childEnvironment(proxy string) []string {
	inherited := os.Environ()
	env := inherited[:0]
	for _, entry := range inherited {
		key, _, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, "AGY_CLI_DISABLE_AUTO_UPDATE") {
			continue
		}
		if proxy != "" && (strings.EqualFold(key, "HTTP_PROXY") || strings.EqualFold(key, "HTTPS_PROXY") ||
			strings.EqualFold(key, "ALL_PROXY") || strings.EqualFold(key, "NO_PROXY")) {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "AGY_CLI_DISABLE_AUTO_UPDATE=true")
	if proxy != "" {
		const bypass = "localhost,127.0.0.1,::1"
		env = append(env, "HTTP_PROXY="+proxy, "HTTPS_PROXY="+proxy, "NO_PROXY="+bypass)
		if runtime.GOOS != "windows" {
			env = append(env, "http_proxy="+proxy, "https_proxy="+proxy, "no_proxy="+bypass)
		}
	}
	return env
}
