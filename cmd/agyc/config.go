package main

import (
	"bytes"
	_ "embed"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"

	"agy-companion/internal/proxy"

	"go.yaml.in/yaml/v3"
)

//go:embed default-config.yaml
var defaultConfig string

const maxConfigSize = 64 * 1024

type config struct {
	TargetPath     string
	ProxyURL       string
	UpstreamProxy  string
	LogOutput      string
	BackupDir      string
	TargetVersion  string
	InstallSymlink bool
}

type loadedConfig struct {
	config
	Path    string
	Created bool
}

func loadConfig(cwd, executableDir string) (loadedConfig, error) {
	for _, dir := range [...]string{cwd, executableDir} {
		cfg, err := readConfigCandidate(filepath.Join(dir, "config.yaml"))
		if err != nil || cfg.Path != "" {
			return cfg, err
		}
	}

	base, err := userConfigBase()
	if err != nil {
		return loadedConfig{}, errors.New("не удалось определить пользовательский каталог для config.yaml; проверьте настройки окружения")
	}
	dir := filepath.Join(base, "agyc")
	path := filepath.Join(dir, "config.yaml")
	cfg, err := readConfigCandidate(path)
	if err != nil || cfg.Path != "" {
		return cfg, err
	}
	created, err := publishDefaultConfig(dir, path)
	if err != nil {
		return loadedConfig{}, err
	}
	cfg, err = readConfigCandidate(path)
	if err != nil {
		return loadedConfig{}, err
	}
	if cfg.Path == "" {
		return loadedConfig{}, errors.New("config.yaml исчез после создания; проверьте пользовательский каталог")
	}
	cfg.Created = created
	return cfg, nil
}

func userConfigBase() (string, error) {
	if runtime.GOOS == "windows" {
		return os.UserConfigDir()
	}
	if dir := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config"), nil
}

func readConfigCandidate(path string) (loadedConfig, error) {
	checkErr := errors.New("не удалось проверить config.yaml; проверьте путь, ссылки и права доступа")
	path, err := filepath.Abs(path)
	if err != nil {
		return loadedConfig{}, checkErr
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) && configParentExistsOrMissing(filepath.Dir(path)) {
		return loadedConfig{}, nil
	}
	if err != nil {
		return loadedConfig{}, checkErr
	}
	if info.Mode()&os.ModeSymlink != 0 {
		info, err = os.Stat(path)
		if err != nil {
			return loadedConfig{}, checkErr
		}
	}
	sizeErr := errors.New("config.yaml должен быть обычным файлом размером не больше 64 КиБ")
	if !info.Mode().IsRegular() || info.Size() > maxConfigSize {
		return loadedConfig{}, sizeErr
	}
	readErr := errors.New("не удалось прочитать config.yaml; проверьте файл и права доступа")
	f, err := os.Open(path)
	if err != nil {
		return loadedConfig{}, readErr
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxConfigSize+1))
	if err != nil {
		return loadedConfig{}, readErr
	}
	if len(data) > maxConfigSize {
		return loadedConfig{}, sizeErr
	}
	cfg, err := parseConfig(data)
	if err != nil {
		return loadedConfig{}, err
	}
	dir := filepath.Dir(path)
	if cfg.TargetPath != "" && !filepath.IsAbs(cfg.TargetPath) {
		cfg.TargetPath = filepath.Join(dir, cfg.TargetPath)
	}
	if cfg.LogOutput != "" && cfg.LogOutput != "stderr" && !filepath.IsAbs(cfg.LogOutput) {
		cfg.LogOutput = filepath.Join(dir, cfg.LogOutput)
	}
	if cfg.BackupDir != "" && !filepath.IsAbs(cfg.BackupDir) {
		cfg.BackupDir = filepath.Join(dir, cfg.BackupDir)
	}
	return loadedConfig{config: cfg, Path: path}, nil
}

// Lstat returns ENOENT for both missing parents and dangling parent links.
func configParentExistsOrMissing(dir string) bool {
	for {
		_, err := os.Lstat(dir)
		if err == nil {
			info, err := os.Stat(dir)
			return err == nil && info.IsDir()
		}
		parent := filepath.Dir(dir)
		if !errors.Is(err, os.ErrNotExist) || parent == dir {
			return false
		}
		dir = parent
	}
}

func parseConfig(data []byte) (config, error) {
	cfg := config{InstallSymlink: true}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return cfg, nil
		}
		return config{}, errors.New("не удалось разобрать config.yaml; проверьте синтаксис YAML")
	}
	var extra yaml.Node
	if !errors.Is(decoder.Decode(&extra), io.EOF) {
		return config{}, errors.New("config.yaml должен содержать только один документ YAML")
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" && root.Value == "" && root.Style == 0 {
		return cfg, nil
	}
	if root.Kind != yaml.MappingNode || root.Tag != "!!map" {
		return config{}, errors.New("config.yaml должен содержать словарь полей")
	}

	var seen uint8
	for i := 0; i < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return config{}, errors.New("имена полей config.yaml должны быть строками")
		}
		var field *string
		var bit uint8
		switch key.Value {
		case "target_path":
			field, bit = &cfg.TargetPath, 1
		case "proxy_url":
			field, bit = &cfg.ProxyURL, 2
		case "upstream_proxy":
			field, bit = &cfg.UpstreamProxy, 64
		case "log_output":
			field, bit = &cfg.LogOutput, 4
		case "backup_dir":
			field, bit = &cfg.BackupDir, 8
		case "target_version":
			field, bit = &cfg.TargetVersion, 16
		case "install_symlink":
			bit = 32
		default:
			return config{}, errors.New("неизвестное поле в config.yaml; проверьте имена настроек")
		}
		if seen&bit != 0 {
			return config{}, errors.New("повторяющееся поле в config.yaml; задайте каждое поле только один раз")
		}
		seen |= bit
		if field == nil {
			if value.Kind != yaml.ScalarNode || value.Tag != "!!bool" || value.Decode(&cfg.InstallSymlink) != nil {
				return config{}, errors.New("install_symlink должен быть логическим значением true или false без кавычек")
			}
			continue
		}
		if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
			return config{}, errors.New("значения полей config.yaml должны быть строками; заключите их в кавычки")
		}
		*field = value.Value
	}
	if cfg.ProxyURL != "" && cfg.UpstreamProxy != "" {
		return config{}, errors.New("нельзя одновременно задать proxy_url и upstream_proxy; выберите только один режим прокси")
	}
	if cfg.ProxyURL != "" {
		parsed, err := url.Parse(cfg.ProxyURL)
		if err != nil || parsed.Scheme != "http" || parsed.Hostname() == "" {
			return config{}, errors.New("proxy_url должен быть абсолютным URL HTTP-прокси")
		}
	}
	if cfg.UpstreamProxy != "" {
		if err := proxy.ValidateUpstreamURL(cfg.UpstreamProxy); err != nil {
			return config{}, err
		}
	}
	return cfg, nil
}

func publishDefaultConfig(dir, path string) (bool, error) {
	createErr := errors.New("не удалось создать config.yaml; проверьте права доступа к пользовательскому каталогу")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false, createErr
	}
	f, err := os.CreateTemp(dir, ".config-*.yaml")
	if err != nil {
		return false, createErr
	}
	defer os.Remove(f.Name())
	_, writeErr := f.WriteString(defaultConfig)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		return false, createErr
	}
	// Link publishes the complete file without replacing a concurrent winner.
	if err := os.Link(f.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, createErr
	}
	return true, nil
}
