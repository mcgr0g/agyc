package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/things-go/go-socks5"
)

func TestProxyCLI(t *testing.T) {
	base := newWrapperFixture(t)

	t.Run("conflicting proxy_url and upstream_proxy rejected", func(t *testing.T) {
		root := t.TempDir()
		f := newProxyTestFixture(t, base, root)
		configWrite(t, filepath.Join(f.cwd, "config.yaml"), fmt.Sprintf(
			"target_path: %q\nproxy_url: \"http://127.0.0.1:8080\"\nupstream_proxy: \"socks5://127.0.0.1:1080\"\n",
			f.helper,
		))
		got := f.capture(t, f.wrapper, f.env, "", "--version")
		configFailure(t, got)
	})

	t.Run("unsupported upstream_proxy scheme hides secret", func(t *testing.T) {
		root := t.TempDir()
		f := newProxyTestFixture(t, base, root)
		const secret = "top-secret-pass-e4"
		configWrite(t, filepath.Join(f.cwd, "config.yaml"), fmt.Sprintf(
			"target_path: %q\nupstream_proxy: \"ftp://user:%s@127.0.0.1:1080\"\n",
			f.helper, secret,
		))
		got := f.capture(t, f.wrapper, f.env, "", "--version")
		configFailure(t, got)
		if strings.Contains(got.stderr, secret) {
			t.Fatalf("stderr leaked upstream secret: %q", got.stderr)
		}
	})

	t.Run("cleans proxy env sets exact NO_PROXY and routes child HTTP via SOCKS5 upstream", func(t *testing.T) {
		root := t.TempDir()
		f := newProxyTestFixture(t, base, root)

		var targetHits atomic.Int32
		httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			_, _ = io.WriteString(w, "child-via-upstream-ok")
		}))
		defer httpTarget.Close()

		_, targetPort, err := net.SplitHostPort(strings.TrimPrefix(httpTarget.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}

		var upstreamHits atomic.Int32
		upstreamAddr, stopUpstream := startIntegrationSOCKS5(t, "u-e4", "p-secret-e4", func(ctx context.Context, network, addr string) (net.Conn, error) {
			upstreamHits.Add(1)
			host, port, _ := net.SplitHostPort(addr)
			if host == "synthetic.test" {
				addr = net.JoinHostPort("127.0.0.1", port)
			}
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, addr)
		})
		defer stopUpstream()

		configWrite(t, filepath.Join(f.cwd, "config.yaml"), fmt.Sprintf(
			"target_path: %q\nupstream_proxy: %q\ninstall_symlink: false\n",
			f.helper, "socks5://u-e4:p-secret-e4@"+upstreamAddr,
		))

		dirtyEnv := append(append([]string(nil), f.env...),
			"HTTP_PROXY=http://127.0.0.1:9",
			"https_proxy=http://127.0.0.1:9",
			"ALL_PROXY=socks5://127.0.0.1:9",
			"all_proxy=socks5://127.0.0.1:9",
			"NO_PROXY=example.com",
			"no_proxy=example.org",
			"WRAPPER_TEST_MODE=env",
		)
		envResult := f.capture(t, f.wrapper, dirtyEnv, "")
		if envResult.code != 0 || envResult.stderr != "" {
			t.Fatalf("env check failed: %+v", envResult)
		}
		var gotEnv []string
		if err := json.Unmarshal([]byte(envResult.out), &gotEnv); err != nil {
			t.Fatalf("unmarshal child env failed: %v (%q)", err, envResult.out)
		}
		assertChildProxyEnv(t, gotEnv, "p-secret-e4")

		// Now verify actual traffic from child through companion's loopback proxy to upstream.
		reqEnv := append(append([]string(nil), dirtyEnv...),
			"WRAPPER_TEST_MODE=http-get",
			"WRAPPER_TEST_TARGET_URL=http://synthetic.test:"+targetPort,
		)
		reqResult := f.capture(t, f.wrapper, reqEnv, "")
		if reqResult.code != 0 || reqResult.stderr != "" {
			t.Fatalf("child http-get failed: %+v", reqResult)
		}
		if reqResult.out != "child-via-upstream-ok" {
			t.Fatalf("unexpected child response: %q", reqResult.out)
		}
		if upstreamHits.Load() == 0 || targetHits.Load() == 0 {
			t.Fatalf("expected traffic through upstream (%d) and target (%d)", upstreamHits.Load(), targetHits.Load())
		}
	})

	t.Run("upstream auth failure stops before child probe and before release replacement", func(t *testing.T) {
		root := t.TempDir()
		f := newProxyTestFixture(t, base, root)
		backupDir := filepath.Join(root, "backups")
		oldHelper := buildVersionedHelper(t, root, "1.0.0")
		newHelper := buildVersionedHelper(t, root, "2.0.0")

		// Seed backup for 1.0.0.
		seedConfig := filepath.Join(f.cwd, "config.yaml")
		configWrite(t, seedConfig, fmt.Sprintf("target_path: %q\nbackup_dir: %q\ninstall_symlink: false\n", oldHelper, backupDir))
		if res := f.capture(t, f.wrapper, f.env, "", "--version"); res.code != 0 {
			t.Fatalf("seed backup failed: %+v", res)
		}

		// Point target_path to 2.0.0 with target_version 1.0.0 and failing upstream auth.
		upstreamAddr, stopUpstream := startIntegrationSOCKS5(t, "u-e4", "right-pass", nil)
		defer stopUpstream()

		const badSecret = "wrong-secret-e4"
		configWrite(t, seedConfig, fmt.Sprintf(
			"target_path: %q\nbackup_dir: %q\ntarget_version: \"1.0.0\"\nupstream_proxy: %q\ninstall_symlink: false\n",
			newHelper, backupDir, "socks5://u-e4:"+badSecret+"@"+upstreamAddr,
		))

		probeMarker := filepath.Join(root, "probe-ran")
		probeEnv := append(append([]string(nil), f.env...), "WRAPPER_TEST_PROBE_MARKER="+probeMarker)
		got := f.capture(t, f.wrapper, probeEnv, "", "--version")
		configFailure(t, got)
		if strings.Contains(got.stderr, badSecret) {
			t.Fatalf("stderr leaked upstream password: %q", got.stderr)
		}
		if _, err := os.Stat(probeMarker); !os.IsNotExist(err) {
			t.Fatalf("child process must not be executed when upstream check fails")
		}
		// Target binary must remain 2.0.0 (not replaced by 1.0.0).
		rel := f.capture(t, newHelper, f.env, "", "release")
		if strings.TrimSpace(rel.out) != "2.0.0" {
			t.Fatalf("target binary was modified despite upstream failure: got %q", rel.out)
		}
	})
}

func newProxyTestFixture(t *testing.T, base wrapperFixture, root string) wrapperFixture {
	t.Helper()
	f := base
	f.cwd = filepath.Join(root, "cwd")
	home := filepath.Join(root, "home")
	userDir := filepath.Join(root, "user-config")
	wrapperMkdir(t, f.cwd)
	wrapperMkdir(t, home)
	f.env = append([]string(nil), base.env...)
	f.env = append(f.env, "HOME="+home, "USERPROFILE="+home, "XDG_CONFIG_HOME="+userDir, "APPDATA="+userDir)
	return f
}

func assertChildProxyEnv(t *testing.T, entries []string, secret string) {
	t.Helper()
	var httpProxy, httpsProxy, noProxy string
	for _, entry := range entries {
		if strings.Contains(entry, secret) {
			t.Fatalf("child env leaked upstream secret: %q", entry)
		}
		k, v, _ := strings.Cut(entry, "=")
		switch {
		case strings.EqualFold(k, "ALL_PROXY"):
			t.Fatalf("ALL_PROXY must be cleared, got %q", entry)
		case k == "HTTP_PROXY":
			httpProxy = v
		case k == "HTTPS_PROXY":
			httpsProxy = v
		case k == "NO_PROXY":
			noProxy = v
		}
	}
	u, err := url.Parse(httpProxy)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		t.Fatalf("unexpected HTTP_PROXY: %q", httpProxy)
	}
	if httpsProxy != httpProxy {
		t.Fatalf("HTTPS_PROXY (%q) != HTTP_PROXY (%q)", httpsProxy, httpProxy)
	}
	if noProxy != "localhost,127.0.0.1,::1" {
		t.Fatalf("unexpected NO_PROXY: %q", noProxy)
	}
	if runtime.GOOS != "windows" {
		wantLower := map[string]string{
			"http_proxy":  httpProxy,
			"https_proxy": httpProxy,
			"no_proxy":    "localhost,127.0.0.1,::1",
		}
		for _, entry := range entries {
			k, v, _ := strings.Cut(entry, "=")
			if want, ok := wantLower[k]; ok && v != want {
				t.Fatalf("unexpected %s: got %q want %q", k, v, want)
			}
		}
	}
}

func startIntegrationSOCKS5(t *testing.T, user, pass string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (string, func()) {
	t.Helper()
	opts := []socks5.Option{
		socks5.WithCredential(socks5.StaticCredentials{user: pass}),
	}
	if dial != nil {
		opts = append(opts, socks5.WithResolver(integrationPassthroughResolver{}), socks5.WithDial(dial))
	}
	srv := socks5.NewServer(opts...)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

type integrationPassthroughResolver struct{}

func (integrationPassthroughResolver) Resolve(ctx context.Context, _ string) (context.Context, net.IP, error) {
	return ctx, nil, nil
}

func buildVersionedHelper(t *testing.T, root, version string) string {
	t.Helper()
	out := filepath.Join(root, wrapperExe("helper-"+version))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-ldflags", "-X main.releaseVersion="+version, "-o", out, "./testdata/helper")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH,
		"GOTOOLCHAIN=local", "GOPROXY=off", "GONOPROXY=none", "GOSUMDB=off", "GOVCS=*:off", "GOWORK=off", "GOFLAGS=",
		"GOTELEMETRYDIR="+filepath.Join(root, "telemetry"))
	cmd.WaitDelay = time.Second
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./testdata/helper %s: %v\n%s", version, err, msg)
	}
	return out
}
