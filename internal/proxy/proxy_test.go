package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elazarl/goproxy"
	"github.com/things-go/go-socks5"
	xproxy "golang.org/x/net/proxy"
)

func TestMixedProxyDirect(t *testing.T) {
	httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "direct-http-ok")
	}))
	defer httpTarget.Close()

	echoAddr, stopEcho := startEchoServer(t)
	defer stopEcho()

	srv, err := Start(context.Background(), Config{DialTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	// 1. HTTP forward proxy.
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(mustParseURL(t, srv.HTTPProxyURL())),
		},
		Timeout: 3 * time.Second,
	}
	resp, err := client.Get(httpTarget.URL)
	if err != nil {
		t.Fatalf("HTTP GET via proxy failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "direct-http-ok" {
		t.Fatalf("unexpected HTTP body: %q", body)
	}

	// 2. HTTPS CONNECT tunnel.
	verifyHTTPTunnelEcho(t, srv.Addr(), echoAddr, "connect-direct")

	// 3. SOCKS5 CONNECT tunnel.
	verifySOCKS5Echo(t, srv.Addr(), echoAddr, "socks5-direct")
}

func TestMixedProxyUpstreamSOCKS5AndRouting(t *testing.T) {
	httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "via-upstream-http")
	}))
	defer httpTarget.Close()

	echoAddr, stopEcho := startEchoServer(t)
	defer stopEcho()

	var upstreamHits atomic.Int32
	var seenFQDN atomic.Bool
	upstreamAddr, stopUpstream := startTestSOCKS5Server(t, "alice", "s3cr3t", func(ctx context.Context, network, addr string) (net.Conn, error) {
		upstreamHits.Add(1)
		host, _, _ := net.SplitHostPort(addr)
		if host == "synthetic.invalid" {
			seenFQDN.Store(true)
			addr = echoAddr
		}
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, addr)
	})
	defer stopUpstream()

	srv, err := Start(context.Background(), Config{
		UpstreamURL: "socks5://alice:s3cr3t@" + upstreamAddr,
		DialTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("Start with upstream failed: %v", err)
	}
	defer srv.Close()

	// 1. HTTP forward via upstream.
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(mustParseURL(t, srv.HTTPProxyURL())),
		},
		Timeout: 3 * time.Second,
	}
	resp, err := client.Get(httpTarget.URL)
	if err != nil {
		t.Fatalf("HTTP GET via upstream failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "via-upstream-http" {
		t.Fatalf("unexpected HTTP body: %q", body)
	}

	// 2. HTTP CONNECT via upstream.
	verifyHTTPTunnelEcho(t, srv.Addr(), echoAddr, "connect-upstream")

	// 3. SOCKS5 CONNECT via upstream, including FQDN passthrough without local DNS.
	_, echoPort, _ := net.SplitHostPort(echoAddr)
	verifySOCKS5Echo(t, srv.Addr(), net.JoinHostPort("synthetic.invalid", echoPort), "socks5-upstream")

	if upstreamHits.Load() < 3 {
		t.Fatalf("expected >= 3 upstream dials, got %d", upstreamHits.Load())
	}
	if !seenFQDN.Load() {
		t.Fatalf("expected FQDN to be forwarded to upstream without local DNS resolution")
	}
}

func TestUpstreamPreflightFailuresAndNoDirectFallback(t *testing.T) {
	t.Run("auth failed", func(t *testing.T) {
		upstreamAddr, stopUpstream := startTestSOCKS5Server(t, "alice", "right-pass", nil)
		defer stopUpstream()

		_, err := Start(context.Background(), Config{
			UpstreamURL: "socks5://alice:wrong-pass@" + upstreamAddr,
			DialTimeout: 2 * time.Second,
		})
		if !errors.Is(err, ErrUpstreamAuthFailed) {
			t.Fatalf("expected ErrUpstreamAuthFailed, got %v", err)
		}
	})

	t.Run("incompatible auth method", func(t *testing.T) {
		upstreamAddr, stopUpstream := startTestSOCKS5Server(t, "alice", "right-pass", nil)
		defer stopUpstream()

		_, err := Start(context.Background(), Config{
			UpstreamURL: "socks5://" + upstreamAddr,
			DialTimeout: 2 * time.Second,
		})
		if !errors.Is(err, ErrUpstreamAuthMethod) {
			t.Fatalf("expected ErrUpstreamAuthMethod, got %v", err)
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closedAddr := ln.Addr().String()
		ln.Close()

		_, err = Start(context.Background(), Config{
			UpstreamURL: "socks5://" + closedAddr,
			DialTimeout: time.Second,
		})
		if !errors.Is(err, ErrUpstreamUnreachable) {
			t.Fatalf("expected ErrUpstreamUnreachable, got %v", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		done := make(chan struct{})
		defer close(done)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					<-done
				}(c)
			}
		}()

		_, err = Start(context.Background(), Config{
			UpstreamURL: "socks5://" + ln.Addr().String(),
			DialTimeout: 100 * time.Millisecond,
		})
		if !errors.Is(err, ErrUpstreamTimeout) {
			t.Fatalf("expected ErrUpstreamTimeout, got %v", err)
		}
	})

	t.Run("destination refused via upstream without direct fallback", func(t *testing.T) {
		// Direct target that would succeed if companion ever tried direct dial.
		var directHits atomic.Int32
		directTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			directHits.Add(1)
			_, _ = io.WriteString(w, "should-never-happen")
		}))
		defer directTarget.Close()

		var upstreamHits atomic.Int32
		upstreamAddr, stopUpstream := startTestSOCKS5Server(t, "", "", func(ctx context.Context, network, addr string) (net.Conn, error) {
			upstreamHits.Add(1)
			return nil, errors.New("connection refused by upstream policy")
		})
		defer stopUpstream()

		srv, err := Start(context.Background(), Config{
			UpstreamURL: "socks5://" + upstreamAddr,
			DialTimeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		defer srv.Close()

		client := &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyURL(mustParseURL(t, srv.HTTPProxyURL())),
			},
			Timeout: 2 * time.Second,
		}
		resp, err := client.Get(directTarget.URL)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				t.Fatalf("expected failure when upstream refuses destination")
			}
		}
		if upstreamHits.Load() == 0 {
			t.Fatalf("expected request to be routed through upstream")
		}
		if directHits.Load() != 0 {
			t.Fatalf("companion must not fall back to direct dial, got %d direct hits", directHits.Load())
		}
	})
}

func TestSOCKS4RejectedAndUnsupportedSOCKS5CommandsRejected(t *testing.T) {
	srv, err := Start(context.Background(), Config{DialTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer srv.Close()

	// SOCKS4 CONNECT request: VN=4, CD=1, PORT=80, IP=127.0.0.1, USERID=""
	conn, err := net.DialTimeout("tcp", srv.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	_, err = conn.Write([]byte{0x04, 0x01, 0x00, 0x50, 127, 0, 0, 1, 0x00})
	if err != nil {
		t.Fatalf("write SOCKS4 failed: %v", err)
	}
	var reply [8]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		t.Fatalf("read SOCKS4 reply failed: %v", err)
	}
	if reply[0] != 0x00 || reply[1] != 0x5b {
		t.Fatalf("expected SOCKS4 reject (0x00 0x5b), got %x %x", reply[0], reply[1])
	}

	// SOCKS5 BIND command (0x02) must be rejected by PermitCommand{EnableConnect: true}.
	s5conn, err := net.DialTimeout("tcp", srv.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer s5conn.Close()
	_, _ = s5conn.Write([]byte{0x05, 0x01, 0x00})
	var authReply [2]byte
	if _, err := io.ReadFull(s5conn, authReply[:]); err != nil {
		t.Fatal(err)
	}
	if authReply != [2]byte{0x05, 0x00} {
		t.Fatalf("unexpected SOCKS5 auth reply: %x", authReply)
	}
	_, _ = s5conn.Write([]byte{0x05, 0x02, 0x00, 0x01, 127, 0, 0, 1, 0x00, 0x50})
	var cmdReply [4]byte
	if _, err := io.ReadFull(s5conn, cmdReply[:]); err != nil {
		t.Fatal(err)
	}
	if cmdReply[1] == 0x00 {
		t.Fatalf("expected SOCKS5 BIND to be rejected, got success")
	}
}

func TestCloseTerminatesListenerAndActiveTunnels(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	accepted := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		close(accepted)
		defer c.Close()
		_, _ = io.Copy(io.Discard, c)
	}()

	srv, err := Start(context.Background(), Config{DialTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	conn, err := net.DialTimeout("tcp", srv.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer conn.Close()

	_, err = io.WriteString(conn, "CONNECT "+ln.Addr().String()+" HTTP/1.1\r\nHost: "+ln.Addr().String()+"\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("CONNECT failed: %v", err)
	}
	if statusLine != "HTTP/1.1 200 Connection established\r\n" {
		t.Fatalf("unexpected CONNECT status: %q", statusLine)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil || line == "\r\n" {
			break
		}
	}
	<-accepted

	if err := srv.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Active tunnel must be terminated promptly.
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 1)
	if _, err := br.Read(buf); err == nil {
		t.Fatalf("expected active tunnel to close after Server.Close()")
	}

	// Listener must no longer accept connections.
	if c, err := net.DialTimeout("tcp", srv.Addr(), 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatalf("expected listener to be closed")
	}
}

func TestMixedProxyUpstreamHTTPAndHTTPS(t *testing.T) {
	httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "via-http-upstream-ok")
	}))
	defer httpTarget.Close()

	echoAddr, stopEcho := startEchoServer(t)
	defer stopEcho()

	const wantAuth = "Basic " + "dTpw" // u:p

	runMode := func(t *testing.T, useTLS bool) {
		var upstreamHits atomic.Int32
		gp := goproxy.NewProxyHttpServer()
		gp.Verbose = false
		gp.Logger = discardLogger{}
		gp.Tr = &http.Transport{Proxy: nil}
		gp.OnRequest().DoFunc(func(req *http.Request, ctx *goproxy.ProxyCtx) (*http.Request, *http.Response) {
			if req.Header.Get("Proxy-Authorization") != wantAuth {
				return req, goproxy.NewResponse(req, goproxy.ContentTypeText, http.StatusProxyAuthRequired, "auth required")
			}
			upstreamHits.Add(1)
			return req, nil
		})
		gp.ConnectDialWithReq = func(req *http.Request, network, addr string) (net.Conn, error) {
			if req.Header.Get("Proxy-Authorization") != wantAuth {
				return nil, errors.New("proxy auth required")
			}
			upstreamHits.Add(1)
			return (&net.Dialer{Timeout: 2 * time.Second}).Dial(network, addr)
		}

		var upstreamURL string
		var tlsCfg *tls.Config
		if useTLS {
			ts := httptest.NewTLSServer(gp)
			defer ts.Close()
			u, _ := url.Parse(ts.URL)
			upstreamURL = "https://u:p@" + u.Host
			tlsCfg = ts.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			tlsCfg.InsecureSkipVerify = true
		} else {
			ts := httptest.NewServer(gp)
			defer ts.Close()
			u, _ := url.Parse(ts.URL)
			upstreamURL = "http://u:p@" + u.Host
		}

		srv, err := Start(context.Background(), Config{
			UpstreamURL:       upstreamURL,
			DialTimeout:       2 * time.Second,
			UpstreamTLSConfig: tlsCfg,
		})
		if err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		defer srv.Close()

		// 1. HTTP forward via HTTP/HTTPS upstream.
		client := &http.Client{
			Transport: &http.Transport{
				Proxy: http.ProxyURL(mustParseURL(t, srv.HTTPProxyURL())),
			},
			Timeout: 3 * time.Second,
		}
		resp, err := client.Get(httpTarget.URL)
		if err != nil {
			t.Fatalf("HTTP GET via upstream failed: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "via-http-upstream-ok" {
			t.Fatalf("unexpected HTTP body: %q", body)
		}

		// 2. HTTP CONNECT via HTTP/HTTPS upstream.
		verifyHTTPTunnelEcho(t, srv.Addr(), echoAddr, "connect-http-upstream")

		// 3. SOCKS5 CONNECT via HTTP/HTTPS upstream.
		verifySOCKS5Echo(t, srv.Addr(), echoAddr, "socks5-http-upstream")

		if upstreamHits.Load() < 3 {
			t.Fatalf("expected >= 3 hits on upstream, got %d", upstreamHits.Load())
		}
	}

	t.Run("http upstream", func(t *testing.T) { runMode(t, false) })
	t.Run("https upstream", func(t *testing.T) { runMode(t, true) })

	// Verify base64 constant matches u:p.
	if got := "Basic " + base64.StdEncoding.EncodeToString([]byte("u:p")); got != wantAuth {
		t.Fatalf("auth mismatch: %s", got)
	}
}

func startEchoServer(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func startTestSOCKS5Server(t *testing.T, user, pass string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (string, func()) {
	t.Helper()
	opts := []socks5.Option{
		socks5.WithLogger(discardLogger{}),
	}
	if user != "" {
		opts = append(opts, socks5.WithCredential(socks5.StaticCredentials{user: pass}))
	}
	if dial != nil {
		opts = append(opts, socks5.WithResolver(passthroughResolver{}), socks5.WithDial(dial))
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

func verifyHTTPTunnelEcho(t *testing.T, proxyAddr, targetAddr, payload string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	_, err = io.WriteString(conn, "CONNECT "+targetAddr+" HTTP/1.1\r\nHost: "+targetAddr+"\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read CONNECT status failed: %v", err)
	}
	if status != "HTTP/1.1 200 Connection established\r\n" {
		t.Fatalf("unexpected CONNECT status: %q", status)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}

	if _, err := io.WriteString(conn, payload); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(br, got); err != nil {
		t.Fatalf("read tunnel echo failed: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("unexpected tunnel echo: got %q want %q", got, payload)
	}
}

func verifySOCKS5Echo(t *testing.T, proxyAddr, targetAddr, payload string) {
	t.Helper()
	d, err := xproxy.SOCKS5("tcp", proxyAddr, nil, &net.Dialer{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("SOCKS5 dialer init failed: %v", err)
	}
	conn, err := d.Dial("tcp", targetAddr)
	if err != nil {
		t.Fatalf("SOCKS5 Dial(%q) failed: %v", targetAddr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	if _, err := io.WriteString(conn, payload); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("read SOCKS5 echo failed: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("unexpected SOCKS5 echo: got %q want %q", got, payload)
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
