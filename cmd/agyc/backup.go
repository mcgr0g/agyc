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
)

func prepareBackup(target targetFile, root string, env []string, log io.Writer) error {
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
