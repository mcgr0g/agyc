package backup

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
)

const maxVersionOutput = 4 * 1024

var errVersionOutputTooLarge = errors.New("вывод agy --version превысил 4 КиБ")

// ReadVersion runs an already validated target with the caller's environment and deadline.
func ReadVersion(ctx context.Context, target string, env []string) (*semver.Version, error) {
	var stdout versionOutput
	cmd := exec.CommandContext(ctx, target, "--version")
	cmd.Env = env
	cmd.Stdout = &stdout
	cmd.WaitDelay = time.Second
	// Nil Stdin and Stderr connect to the null device rather than the user's streams.
	err := cmd.Run()
	if stdout.overflow {
		return nil, errVersionOutputTooLarge
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("проверка версии agy отменена или превысила время ожидания")
		}
		return nil, errors.New("не удалось выполнить проверку версии agy")
	}
	version, err := semver.StrictNewVersion(strings.TrimSpace(string(stdout.data[:stdout.size])))
	if err != nil {
		return nil, errors.New("agy --version не вернул единственный корректный SemVer")
	}
	return version, nil
}

type versionOutput struct {
	data     [maxVersionOutput]byte
	size     int
	overflow bool
}

func (w *versionOutput) Write(p []byte) (int, error) {
	n := copy(w.data[w.size:], p)
	w.size += n
	if n != len(p) {
		w.overflow = true
		return n, errVersionOutputTooLarge
	}
	return n, nil
}
