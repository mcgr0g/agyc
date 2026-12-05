package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"agy-companion/internal/installer"
)

func installUserLink(self string) error {
	if runtime.GOOS == "windows" {
		if base := windowsUserData(); filepath.IsAbs(base) {
			return installer.Ensure(filepath.Join(base, "agyc", "bin"), self)
		}
	} else if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		return installer.Ensure(filepath.Join(home, ".local", "bin"), self)
	}
	return errors.New("не удалось определить пользовательский каталог для ссылки agyc; проверьте настройки окружения")
}

func windowsUserData() string {
	base := os.Getenv("LOCALAPPDATA")
	if !filepath.IsAbs(base) {
		base, _ = os.UserConfigDir()
	}
	return base
}
