package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
)

func lockReleaseSlot(target string, log io.Writer) (func(), error) {
	path := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".agyc.lock")
	before, err := os.Lstat(path)
	if (err == nil && !before.Mode().IsRegular()) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
		return nil, errors.New("не удалось проверить файл блокировки agy; проверьте каталог целевого бинарника")
	}

	lock := flock.New(path)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ok, err := lock.TryLockContext(ctx, 25*time.Millisecond)
	if !ok || err != nil {
		_ = lock.Close()
		if ctx.Err() != nil {
			return nil, errors.New("слот agy занят другим запуском; повторите попытку после его запуска")
		}
		return nil, errors.New("не удалось заблокировать слот agy; проверьте права в каталоге целевого бинарника")
	}
	if after, err := os.Lstat(path); err != nil || !after.Mode().IsRegular() || (before != nil && !os.SameFile(before, after)) {
		_ = lock.Close()
		return nil, errors.New("файл блокировки agy изменился; повторите запуск")
	}
	return func() {
		if lock == nil {
			return
		}
		// Файл остаётся на месте: удаление допускает две блокировки на разных inode.
		if err := lock.Close(); err != nil {
			fmt.Fprintln(log, "agyc: не удалось снять блокировку слота agy")
		}
		lock = nil
	}, nil
}
