package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"agy-companion/internal/backup"

	"github.com/Masterminds/semver/v3"
)

func requestedVersion(value string) (*semver.Version, error) {
	if value == "" {
		return nil, nil
	}
	version, err := semver.StrictNewVersion(value)
	if err != nil {
		return nil, errors.New("target_version должен быть точной версией SemVer, например 1.2.3")
	}
	return version, nil
}

func prepareRelease(target targetFile, root string, desired *semver.Version, env []string, log io.Writer) error {
	if err := backup.VerifySource(target.path, target.info); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	version, err := backup.ReadVersion(ctx, target.path, env)
	cancel()
	if err != nil {
		if changed := backup.VerifySource(target.path, target.info); changed != nil {
			return changed
		}
		if desired != nil {
			return err
		}
		fmt.Fprintf(log, "agyc: предупреждение: %v; запуск без резервной копии\n", err)
		return nil
	}
	if root == "" {
		root, err = defaultBackupDir()
		if err != nil {
			return err
		}
	}
	if err := backup.Store(root, target.path, version, target.info); err != nil {
		return err
	}
	if desired != nil {
		switch desired.Compare(version) {
		case 1:
			fmt.Fprintln(log, "agyc: предупреждение: запрошенная версия новее установленной; запускается текущая версия")
		case -1:
			restored, err := backup.Restore(root, target.slot, target.path, version, desired, target.info)
			if err != nil {
				return err
			}
			if restored != nil {
				if err := backup.VerifySource(target.path, restored); err != nil {
					return err
				}
				fmt.Fprintln(log, "agyc: agy восстановлен из локального бэкапа")
				return nil
			}
			fmt.Fprintln(log, "agyc: предупреждение: локальный бэкап запрошенной версии не найден; запускается текущая версия")
		}
	}
	return backup.VerifySource(target.path, target.info)
}

func defaultBackupDir() (string, error) {
	var base string
	if runtime.GOOS == "windows" {
		base = os.Getenv("LOCALAPPDATA")
		if !filepath.IsAbs(base) {
			base, _ = os.UserConfigDir()
		}
	} else {
		base = os.Getenv("XDG_DATA_HOME")
		if !filepath.IsAbs(base) {
			home, err := os.UserHomeDir()
			if err == nil && filepath.IsAbs(home) {
				base = filepath.Join(home, ".local", "share")
			}
		}
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("не удалось определить каталог бэкапа; укажите backup_dir в config.yaml")
	}
	return filepath.Join(base, "agyc", "backups"), nil
}
