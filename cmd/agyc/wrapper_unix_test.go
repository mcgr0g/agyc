//go:build darwin || linux

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

const wrapperUnixTimeout = 5 * time.Second

func TestWrapperAddressedSignals(t *testing.T) {
	fixture := newWrapperFixture(t)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		for _, mode := range []string{"signals", "unhandled"} {
			t.Run(fmt.Sprintf("%s/%s", sig, mode), func(t *testing.T) {
				child := startWrapperUnix(t, fixture, mode, false)
				child.ready(t)
				// Signal agyc alone, not its process group or the helper.
				if err := child.cmd.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
				wantStatus, wantOutput := 128+int(sig), ""
				if mode == "signals" {
					wantStatus, wantOutput = 40+int(sig), fmt.Sprintf("signal %d\n", sig)
				}
				child.expectOutputEnd(t, wantOutput)
				child.expectExit(t, wantStatus)
				if got := child.stderr.String(); got != "" {
					t.Errorf("stderr: got %q, want empty", got)
				}
				child.expectHelperGone(t)
			})
		}
	}
}

func TestWrapperControllingTerminal(t *testing.T) {
	child := startWrapperUnix(t, newWrapperFixture(t), "tty", true)
	stderr := child.line(t)
	child.ready(t)
	if stderr != "tty stderr\r\n" {
		t.Fatalf("PTY stderr: got %q, want %q", stderr, "tty stderr\r\n")
	}

	child.writeTerminal(t, "interactive input\n")
	line := child.line(t)
	if line == "interactive input\r\n" { // Optional terminal echo.
		line = child.line(t)
	}
	if line != "input:interactive input\r\n" {
		t.Fatalf("PTY input: got %q, want %q", line, "input:interactive input\r\n")
	}

	child.writeTerminal(t, "\x03") // VINTR: the terminal, not the test, sends SIGINT.
	line = strings.TrimPrefix(child.line(t), "^C")
	if line != "signal 2\r\n" {
		t.Fatalf("PTY signal: got %q, want %q", line, "signal 2\r\n")
	}
	child.expectExit(t, 42) // The helper exits with 96 if it sees a duplicate signal.
	child.expectOutputEnd(t, "")
	child.expectHelperGone(t)
}

type wrapperUnixChild struct {
	cmd       *exec.Cmd
	output    *bufio.Reader
	stream    *wrapperUnixStream
	stderr    bytes.Buffer
	done      chan struct{}
	waitErr   error
	helperPID int
	complete  bool
}

func startWrapperUnix(t *testing.T, fixture wrapperFixture, mode string, terminal bool) *wrapperUnixChild {
	t.Helper()
	cmd := exec.Command(fixture.wrapper)
	cmd.Dir = fixture.cwd
	cmd.Env = append(append([]string(nil), fixture.env...), "WRAPPER_TEST_MODE="+mode)
	cmd.WaitDelay = time.Second
	child := &wrapperUnixChild{cmd: cmd, done: make(chan struct{})}

	var output *os.File
	if terminal {
		// Start gives agyc a new session and a controlling terminal on all three streams.
		master, err := pty.Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		output = master
	} else {
		// Own the read end independently of cmd.Wait, so it can drain after exit.
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		cmd.Stdout, cmd.Stderr = w, &child.stderr
		if err := cmd.Start(); err != nil {
			r.Close()
			t.Fatal(err)
		}
		output = r
	}
	child.stream = &wrapperUnixStream{fd: int(output.Fd()), terminal: terminal, deadline: time.Now().Add(wrapperUnixTimeout)}
	child.output = bufio.NewReader(child.stream)
	go func() {
		child.waitErr = cmd.Wait()
		close(child.done)
	}()
	t.Cleanup(func() {
		defer output.Close()
		child.cleanup(t)
	})
	if err := unix.SetNonblock(child.stream.fd, true); err != nil {
		t.Fatal(err)
	}
	return child
}

func (child *wrapperUnixChild) readLine() (string, error) {
	line, err := child.output.ReadString('\n')
	// Save the PID even if ready arrived where a different line was expected.
	if err == nil && child.helperPID == 0 {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "ready" {
			if pid, err := strconv.ParseInt(fields[1], 10, 32); err == nil && pid > 1 {
				child.helperPID = int(pid)
			}
		}
	}
	return line, err
}

func (child *wrapperUnixChild) line(t *testing.T) string {
	t.Helper()
	line, err := child.readLine()
	if err != nil {
		t.Fatalf("reading helper output: %v (partial line %q)", err, line)
	}
	return line
}

func (child *wrapperUnixChild) ready(t *testing.T) {
	t.Helper()
	line := child.line(t)
	if child.helperPID == 0 || strings.TrimSpace(line) != fmt.Sprintf("ready %d", child.helperPID) {
		t.Fatalf("expected helper ready PID, got %q", line)
	}
}

func (child *wrapperUnixChild) writeTerminal(t *testing.T, text string) {
	t.Helper()
	if n, err := unix.Write(child.stream.fd, []byte(text)); err != nil || n != len(text) {
		t.Fatalf("writing %q to PTY: wrote %d bytes: %v", text, n, err)
	}
}

func (child *wrapperUnixChild) expectOutputEnd(t *testing.T, want string) {
	t.Helper()
	if want != "" {
		if got := child.line(t); got != want {
			t.Fatalf("helper output: got %q, want %q", got, want)
		}
	}
	if extra, err := child.readLine(); extra != "" || !errors.Is(err, io.EOF) {
		t.Fatalf("expected end of helper output, got %q (%v)", extra, err)
	}
}

func (child *wrapperUnixChild) expectExit(t *testing.T, want int) {
	t.Helper()
	if !child.wait(time.Until(child.stream.deadline)) {
		t.Fatal("timed out waiting for agyc to exit")
	}
	if got := child.cmd.ProcessState.ExitCode(); got != want {
		t.Fatalf("agyc exit status: got %d, want %d (%v; stderr: %q)", got, want, child.waitErr, child.stderr.String())
	}
}

func (child *wrapperUnixChild) expectHelperGone(t *testing.T) {
	t.Helper()
	if err := unix.Kill(child.helperPID, 0); !errors.Is(err, unix.ESRCH) {
		t.Fatalf("helper PID %d still exists after agyc exited (kill(0): %v)", child.helperPID, err)
	}
	child.complete = true
}

func (child *wrapperUnixChild) wait(timeout time.Duration) bool {
	select {
	case <-child.done:
		return true
	default:
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-child.done:
		return true
	case <-timer.C:
		return false
	}
}

func (child *wrapperUnixChild) cleanup(t *testing.T) {
	if child.complete {
		return
	}
	if child.helperPID == 0 {
		// A failure before ready may still leave its PID in flight. If no PID
		// was ever reported, the helper's own watchdog bounds its lifetime.
		child.stream.deadline = time.Now().Add(250 * time.Millisecond)
		for child.helperPID == 0 {
			if _, err := child.readLine(); err != nil {
				break
			}
		}
	}
	if child.helperPID != 0 {
		if err := unix.Kill(child.helperPID, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
			t.Errorf("stopping helper PID %d: %v", child.helperPID, err)
		}
		// Let agyc reap its helper before killing agyc itself.
		if child.wait(time.Second) {
			return
		}
	}
	if err := child.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("stopping agyc: %v", err)
	}
	if !child.wait(2 * time.Second) {
		t.Error("timed out reaping agyc during cleanup")
	}
}

// Poll the descriptor directly: PTY masters need not support os.File deadlines.
// Keep it nonblocking so a readiness notification cannot bypass the deadline.
type wrapperUnixStream struct {
	fd       int
	terminal bool
	deadline time.Time
}

func (s *wrapperUnixStream) Read(p []byte) (int, error) {
	fds := []unix.PollFd{{Fd: int32(s.fd), Events: unix.POLLIN}}
	for {
		remaining := time.Until(s.deadline)
		if remaining <= 0 {
			return 0, os.ErrDeadlineExceeded
		}
		ready, err := unix.Poll(fds, int((remaining+time.Millisecond-1)/time.Millisecond))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if ready == 0 {
			return 0, os.ErrDeadlineExceeded
		}
		n, err := unix.Read(s.fd, p)
		switch {
		case errors.Is(err, unix.EINTR), errors.Is(err, unix.EAGAIN):
			continue
		case n == 0 && err == nil, s.terminal && errors.Is(err, unix.EIO):
			return 0, io.EOF
		case err != nil:
			return 0, err
		default:
			return n, nil
		}
	}
}
