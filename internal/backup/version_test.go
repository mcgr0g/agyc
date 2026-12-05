package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

const versionHelperMode = "AGYC_TEST_VERSION_HELPER_MODE"

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		if mode := os.Getenv(versionHelperMode); mode != "" {
			os.Exit(runVersionHelper(mode))
		}
	}
	os.Exit(m.Run())
}

func runVersionHelper(mode string) int {
	var input [1]byte
	if _, err := os.Stdin.Read(input[:]); err != io.EOF {
		return 2
	}
	fmt.Fprintln(os.Stderr, "private diagnostic")
	const version = "1.5.25-rc.1+build.7"
	switch mode {
	case "valid":
		fmt.Fprintln(os.Stdout, " \t"+version+"\r")
	case "extra":
		fmt.Fprintln(os.Stdout, version+"\n1.5.24")
	case "loose":
		fmt.Fprintln(os.Stdout, "v1.5.25")
	case "failure":
		fmt.Fprintln(os.Stdout, version)
		return 1
	case "limit", "overflow":
		size := maxVersionOutput
		if mode == "overflow" {
			size++
		}
		fmt.Fprint(os.Stdout, version+strings.Repeat(" ", size-len(version)))
	case "timeout":
		time.Sleep(30 * time.Second)
		fmt.Fprintln(os.Stdout, version)
	default:
		return 2
	}
	return 0
}

func TestReadVersion(t *testing.T) {
	target, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		mode string
		want string
	}{
		{mode: "valid", want: "1.5.25-rc.1+build.7"},
		{mode: "extra"},
		{mode: "loose"},
		{mode: "failure"},
		{mode: "limit", want: "1.5.25-rc.1+build.7"},
		{mode: "overflow"},
		{mode: "timeout"},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			timeout := 5 * time.Second
			if tt.mode == "timeout" {
				timeout = 200 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			version, err := ReadVersion(ctx, target, append(os.Environ(), versionHelperMode+"="+tt.mode))
			if tt.want != "" {
				if err != nil || version == nil || version.String() != tt.want {
					t.Fatalf("ReadVersion() = %v, %v; want %s", version, err, tt.want)
				}
				return
			}
			if version != nil || err == nil {
				t.Fatalf("ReadVersion() = %v, %v; want nil version and error", version, err)
			}
			if strings.Contains(err.Error(), "private diagnostic") || strings.Contains(err.Error(), "1.5.25") {
				t.Fatalf("ReadVersion() exposed child output: %v", err)
			}
			if tt.mode == "timeout" && ctx.Err() != context.DeadlineExceeded {
				t.Fatalf("ReadVersion() failed before the deadline: %v", err)
			}
			if tt.mode == "overflow" && !errors.Is(err, errVersionOutputTooLarge) {
				t.Fatalf("ReadVersion() error = %v; want output limit error", err)
			}
		})
	}
}
