//go:build darwin || linux

package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

func isExecutable(_ string, info os.FileInfo) bool {
	return info.Mode().Perm()&0111 != 0
}

func startAndWait(cmd *exec.Cmd, log io.Writer, afterStart func()) error {
	// В отдельной группе ребёнок получает Ctrl+C от терминала ровно один
	// раз; SIGINT/SIGTERM, адресованные agyc, передаём явно.
	attr := &syscall.SysProcAttr{Setpgid: true}
	cmd.SysProcAttr = attr
	if tty, err := os.Open("/dev/tty"); err == nil {
		defer tty.Close()
		fd := int(tty.Fd())
		group := unix.Getpgrp()
		if foreground, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP); err == nil && foreground == group {
			attr.Foreground, attr.Ctty = true, fd
			defer restoreForeground(fd, group, log)
		}
	}

	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return err
	}
	afterStart()

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case err := <-done:
			return err
		case sig := <-signals:
			_ = cmd.Process.Signal(sig)
		}
	}
}

func restoreForeground(fd, group int, log io.Writer) {
	if foreground, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP); err == nil && foreground == group {
		return
	}
	// Пока терминал принадлежит ребёнку, TIOCSPGRP из группы agyc
	// иначе останавливает саму обёртку через SIGTTOU.
	signal.Ignore(syscall.SIGTTOU)
	defer signal.Reset(syscall.SIGTTOU)
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, group); err != nil {
		fmt.Fprintln(log, "agyc: не удалось вернуть терминал исходной группе процессов")
	}
}

func exitStatus(exit *exec.ExitError) int {
	if status := exit.Sys().(syscall.WaitStatus); status.Signaled() {
		return 128 + int(status.Signal())
	}
	return exit.ExitCode()
}
