package main

import (
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
)

func isExecutable(path string, _ os.FileInfo) bool {
	// Не давать CreateProcess искать файл с дописанным расширением.
	return strings.EqualFold(filepath.Ext(path), ".exe")
}

func startAndWait(cmd *exec.Cmd, _ io.Writer, afterStart func()) error {
	// Консоль доставляет Ctrl+C обоим процессам. Ждём результат agy,
	// не пересылая событие и не завершаясь раньше него.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	if err := cmd.Start(); err != nil {
		return err
	}
	afterStart()
	return cmd.Wait()
}

func exitStatus(exit *exec.ExitError) int {
	return exit.ExitCode()
}
