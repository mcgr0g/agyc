package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var releaseVersion = "1.2.3"

func run() int {
	// Keep the stand bounded even if a broken wrapper leaves the helper behind.
	time.AfterFunc(15*time.Second, func() { os.Exit(99) })
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		if marker := os.Getenv("WRAPPER_TEST_PROBE_MARKER"); marker != "" {
			if err := os.WriteFile(marker, []byte("checked\n"), 0o600); err != nil {
				return 88
			}
		}
		if os.Getenv("WRAPPER_TEST_VERSION") == "opaque" {
			fmt.Println("private-test-marker: not a version")
			return 0
		}
		if os.Getenv("WRAPPER_TEST_VERSION") == "check" {
			var b [1]byte
			if n, err := os.Stdin.Read(b[:]); n != 0 || err != io.EOF || os.Getenv("AGY_CLI_DISABLE_AUTO_UPDATE") != "true" {
				return 89
			}
		}
		fmt.Println(releaseVersion)
		fmt.Fprintln(os.Stderr, "version stderr")
		return 0
	}
	if len(os.Args) == 2 && os.Args[1] == "release" {
		fmt.Println(releaseVersion)
		return 0
	}
	in := bufio.NewReader(os.Stdin)
	switch os.Getenv("WRAPPER_TEST_MODE") {
	case "duplex":
		for _, want := range []string{"first\n", "second\n"} {
			line, err := in.ReadString('\n')
			if err != nil || line != want {
				return 91
			}
			fmt.Print("reply:", line)
		}
		if line, err := in.ReadString('\n'); line != "" || err != io.EOF {
			return 92
		}
	case "signals", "unhandled", "tty":
		mode := os.Getenv("WRAPPER_TEST_MODE")
		var signals chan os.Signal
		if mode != "unhandled" {
			signals = make(chan os.Signal, 2)
			signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
			defer signal.Stop(signals)
		}
		if mode == "tty" {
			for _, file := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
				info, err := file.Stat()
				if err != nil || info.Mode()&os.ModeCharDevice == 0 {
					return 93
				}
			}
			tty, err := os.Open("/dev/tty")
			if err != nil {
				return 94
			}
			tty.Close()
			fmt.Fprintln(os.Stderr, "tty stderr")
		}
		fmt.Println("ready", os.Getpid())
		if mode == "tty" {
			line, err := in.ReadString('\n')
			if err != nil || line != "interactive input\n" {
				return 95
			}
			fmt.Print("input:", line)
		}
		sig := (<-signals).(syscall.Signal)
		fmt.Println("signal", int(sig))
		select {
		case again := <-signals:
			fmt.Fprintln(os.Stderr, "duplicate signal", again)
			return 96
		case <-time.After(250 * time.Millisecond):
			return 40 + int(sig)
		}
	case "env":
		var entries []string
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			switch strings.ToUpper(key) {
			case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "AGY_CLI_DISABLE_AUTO_UPDATE":
				entries = append(entries, entry)
			}
		}
		if err := json.NewEncoder(os.Stdout).Encode(entries); err != nil {
			return 97
		}
	case "http-get":
		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyFromEnvironment},
			Timeout:   5 * time.Second,
		}
		resp, err := client.Get(os.Getenv("WRAPPER_TEST_TARGET_URL"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 98
		}
		defer resp.Body.Close()
		if _, err := io.Copy(os.Stdout, resp.Body); err != nil {
			return 98
		}
	case "":
		cwd, err := os.Getwd()
		if err != nil {
			return 97
		}
		if err := json.NewEncoder(os.Stdout).Encode(struct {
			Cwd  string   `json:"cwd"`
			Args []string `json:"args"`
		}{cwd, os.Args[1:]}); err != nil {
			return 97
		}
		line, err := in.ReadString('\n')
		if err != nil {
			return 98
		}
		fmt.Fprint(os.Stdout, "\x00\xffstdout:", line)
		fmt.Fprint(os.Stderr, "\x00\xfestderr:\r\n")
		code, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || (code != 0 && code != 17) {
			return 98
		}
		return code
	default:
		return 90
	}
	return 0
}

func main() {
	os.Exit(run())
}
