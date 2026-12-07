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
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/elazarl/goproxy"
	"github.com/things-go/go-socks5"
	xproxy "golang.org/x/net/proxy"
)

const defaultDialTimeout = 10 * time.Second

var (
	// ErrUpstreamUnreachable indicates the configured upstream proxy refused or failed TCP connection.
	ErrUpstreamUnreachable = errors.New("upstream-прокси недоступен; проверьте адрес и состояние прокси")
	// ErrUpstreamTimeout indicates connecting to or handshaking with the upstream proxy timed out.
	ErrUpstreamTimeout = errors.New("превышено время ожидания ответа от upstream-прокси")
	// ErrUpstreamAuthMethod indicates the upstream proxy rejected the required authentication method.
	ErrUpstreamAuthMethod = errors.New("upstream-прокси не поддерживает требуемый метод авторизации")
	// ErrUpstreamAuthFailed indicates the upstream proxy rejected the configured credentials.
	ErrUpstreamAuthFailed = errors.New("upstream-прокси отклонил учётные данные; проверьте логин и пароль")
	// ErrUpstreamProtocol indicates the upstream proxy returned an unexpected protocol response.
	ErrUpstreamProtocol = errors.New("upstream-прокси вернул некорректный ответ протокола")
)

// Config defines settings for the local mixed HTTP/CONNECT and SOCKS5 proxy.
type Config struct {
	ListenAddr        string
	UpstreamURL       string
	DialTimeout       time.Duration
	UpstreamTLSConfig *tls.Config
}

// Server is a local loopback mixed proxy supporting HTTP/CONNECT and SOCKS5 CONNECT.
type Server struct {
	ln         net.Listener
	httpLn     *chanListener
	httpServer *http.Server
	httpTr     *http.Transport
	socks5Srv  *socks5.Server
	dialer     func(ctx context.Context, network, addr string) (net.Conn, error)
	cancel     context.CancelFunc
	tracker    *connTracker
	wg         sync.WaitGroup
	closeOnce  sync.Once
}

type upstreamTarget struct {
	scheme string
	host   string
	addr   string
	auth   *xproxy.Auth
	rawURL *url.URL
	basic  string
}

// Start validates configuration, checks the upstream proxy if configured, and starts the listener.
func Start(ctx context.Context, cfg Config) (*Server, error) {
	listenAddr := cfg.ListenAddr
	if listenAddr == "" {
		listenAddr = "127.0.0.1:0"
	}
	if err := validateLoopbackAddr(listenAddr); err != nil {
		return nil, err
	}

	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}

	var upstream *upstreamTarget
	if cfg.UpstreamURL != "" {
		var err error
		upstream, err = parseUpstream(cfg.UpstreamURL)
		if err != nil {
			return nil, err
		}
		if err := checkUpstream(ctx, upstream, dialTimeout, cfg.UpstreamTLSConfig); err != nil {
			return nil, err
		}
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", listenAddr)
	if err != nil {
		return nil, errors.New("не удалось открыть локальный порт прокси; проверьте доступность loopback")
	}

	rootCtx, cancel := context.WithCancel(context.Background()) //nolint:gosec // G118: cancel хранится в Server и вызывается в Close
	tracker := newConnTracker()
	baseDialer := buildDialer(upstream, dialTimeout, cfg.UpstreamTLSConfig)
	dialer := func(dialCtx context.Context, network, addr string) (net.Conn, error) {
		c, err := baseDialer(dialCtx, network, addr)
		if err != nil {
			return nil, err
		}
		if !tracker.add(c) {
			_ = c.Close()
			return nil, net.ErrClosed
		}
		return &trackedConn{
			Conn:    c,
			onClose: func() { tracker.remove(c) },
		}, nil
	}

	httpProxy := goproxy.NewProxyHttpServer()
	httpProxy.Verbose = false
	httpProxy.Logger = discardLogger{}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   dialTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if upstream != nil && (upstream.scheme == "http" || upstream.scheme == "https") {
		tr.Proxy = http.ProxyURL(upstream.rawURL)
		tr.TLSClientConfig = cfg.UpstreamTLSConfig
		tr.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext
	}
	httpProxy.Tr = tr
	httpProxy.ConnectDialWithReq = func(req *http.Request, network, addr string) (net.Conn, error) {
		dialCtx, dialCancel := context.WithTimeout(rootCtx, dialTimeout)
		defer dialCancel()
		if req != nil {
			go func() {
				select {
				case <-req.Context().Done():
					dialCancel()
				case <-dialCtx.Done():
				}
			}()
		}
		return dialer(dialCtx, network, addr)
	}

	socksOpts := []socks5.Option{
		socks5.WithLogger(discardLogger{}),
		socks5.WithRule(&socks5.PermitCommand{EnableConnect: true}),
		socks5.WithDial(func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			timedCtx, timedCancel := context.WithTimeout(rootCtx, dialTimeout)
			defer timedCancel()
			go func() {
				select {
				case <-dialCtx.Done():
					timedCancel()
				case <-timedCtx.Done():
				}
			}()
			return dialer(timedCtx, network, addr)
		}),
	}
	if upstream != nil {
		// Forward hostnames to upstream SOCKS5 instead of resolving DNS locally.
		socksOpts = append(socksOpts, socks5.WithResolver(passthroughResolver{}))
	}
	socks5Srv := socks5.NewServer(socksOpts...)

	httpLn := newChanListener(ln.Addr())
	httpServer := &http.Server{
		Handler:           httpProxy,
		ReadHeaderTimeout: dialTimeout,
	}

	s := &Server{
		ln:         ln,
		httpLn:     httpLn,
		httpServer: httpServer,
		httpTr:     tr,
		socks5Srv:  socks5Srv,
		dialer:     dialer,
		cancel:     cancel,
		tracker:    tracker,
	}

	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		_ = httpServer.Serve(httpLn)
	}()
	go func() {
		defer s.wg.Done()
		s.acceptLoop(dialTimeout)
	}()

	return s, nil
}

// Addr returns the listener's bound address (e.g. "127.0.0.1:12345").
func (s *Server) Addr() string {
	return s.ln.Addr().String()
}

// HTTPProxyURL returns the HTTP proxy URL for child processes.
func (s *Server) HTTPProxyURL() string {
	return "http://" + s.ln.Addr().String()
}

// Close stops accepting new connections and terminates all active tunnels.
func (s *Server) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.cancel()
		err = s.ln.Close()
		_ = s.httpLn.Close()
		_ = s.httpServer.Close()
		if s.httpTr != nil {
			s.httpTr.CloseIdleConnections()
		}
		s.tracker.closeAll()
		s.wg.Wait()
	})
	return err
}

func (s *Server) acceptLoop(handshakeTimeout time.Duration) {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		if !s.tracker.add(conn) {
			_ = conn.Close()
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			s.handleConn(c, handshakeTimeout)
		}(conn)
	}
}

func (s *Server) handleConn(conn net.Conn, handshakeTimeout time.Duration) {
	_ = conn.SetReadDeadline(time.Now().Add(handshakeTimeout))
	br := bufio.NewReader(conn)
	first, err := br.Peek(1)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		s.tracker.remove(conn)
		_ = conn.Close()
		return
	}

	switch first[0] {
	case 0x05:
		defer func() {
			s.tracker.remove(conn)
			_ = conn.Close()
		}()
		_ = s.socks5Srv.ServeConn(&bufferedConn{Conn: conn, r: br})
	case 0x04:
		defer func() {
			s.tracker.remove(conn)
			_ = conn.Close()
		}()
		// Reject SOCKS4 explicitly with CD=91 (request rejected or failed).
		_, _ = conn.Write([]byte{0x00, 0x5b, 0, 0, 0, 0, 0, 0})
	default:
		wrapped := &trackedConn{
			Conn: &bufferedConn{Conn: conn, r: br},
			onClose: func() {
				s.tracker.remove(conn)
			},
		}
		if !s.httpLn.enqueue(wrapped) {
			_ = wrapped.Close()
		}
	}
}

func validateLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return errors.New("некорректный адрес локального слушателя прокси")
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("локальный прокси может слушать только loopback-адрес")
	}
	return nil
}

// ValidateUpstreamURL validates the upstream proxy URL without leaking secrets in errors.
func ValidateUpstreamURL(raw string) error {
	_, err := parseUpstream(raw)
	return err
}

func parseUpstream(raw string) (*upstreamTarget, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("upstream_proxy должен быть корректным URL со схемой socks5://, http:// или https://")
	}
	var defaultPort string
	switch u.Scheme {
	case "socks5":
		defaultPort = "1080"
	case "http":
		defaultPort = "80"
	case "https":
		defaultPort = "443"
	default:
		return nil, errors.New("upstream_proxy должен использовать схему socks5://, http:// или https://")
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	} else {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return nil, errors.New("upstream_proxy содержит некорректный порт")
		}
	}
	var auth *xproxy.Auth
	var basic string
	if u.User != nil {
		user := u.User.Username()
		pass, _ := u.User.Password()
		if user == "" || len(user) > 255 || len(pass) > 255 {
			return nil, errors.New("upstream_proxy содержит некорректные учётные данные")
		}
		auth = &xproxy.Auth{
			User:     user,
			Password: pass,
		}
		basic = "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	}
	return &upstreamTarget{
		scheme: u.Scheme,
		host:   u.Hostname(),
		addr:   net.JoinHostPort(u.Hostname(), port),
		auth:   auth,
		rawURL: u,
		basic:  basic,
	}, nil
}

func checkUpstream(ctx context.Context, upstream *upstreamTarget, timeout time.Duration, tlsCfg *tls.Config) error {
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var d net.Dialer
	conn, err := d.DialContext(dialCtx, "tcp", upstream.addr)
	if err != nil {
		if isTimeoutErr(err) {
			return ErrUpstreamTimeout
		}
		return ErrUpstreamUnreachable
	}
	defer conn.Close()

	if deadline, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	if upstream.scheme == "https" {
		cfg := cloneTLSConfig(tlsCfg, upstream.host)
		tlsConn := tls.Client(conn, cfg)
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			if isTimeoutErr(err) {
				return ErrUpstreamTimeout
			}
			return ErrUpstreamProtocol
		}
		return nil
	}
	if upstream.scheme == "http" {
		return nil
	}

	method := byte(0x00)
	if upstream.auth != nil {
		method = 0x02
	}
	if _, err := conn.Write([]byte{0x05, 0x01, method}); err != nil {
		if isTimeoutErr(err) {
			return ErrUpstreamTimeout
		}
		return ErrUpstreamProtocol
	}
	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		if isTimeoutErr(err) {
			return ErrUpstreamTimeout
		}
		return ErrUpstreamProtocol
	}
	if resp[0] != 0x05 || resp[1] != method {
		return ErrUpstreamAuthMethod
	}

	if method == 0x02 {
		req := make([]byte, 0, 3+len(upstream.auth.User)+len(upstream.auth.Password))
		req = append(req, 0x01, byte(len(upstream.auth.User)))
		req = append(req, upstream.auth.User...)
		req = append(req, byte(len(upstream.auth.Password)))
		req = append(req, upstream.auth.Password...)
		if _, err := conn.Write(req); err != nil {
			if isTimeoutErr(err) {
				return ErrUpstreamTimeout
			}
			return ErrUpstreamProtocol
		}
		var authResp [2]byte
		if _, err := io.ReadFull(conn, authResp[:]); err != nil {
			if isTimeoutErr(err) {
				return ErrUpstreamTimeout
			}
			return ErrUpstreamProtocol
		}
		if authResp[0] != 0x01 || authResp[1] != 0x00 {
			return ErrUpstreamAuthFailed
		}
	}
	return nil
}

func buildDialer(upstream *upstreamTarget, timeout time.Duration, tlsCfg *tls.Config) func(ctx context.Context, network, addr string) (net.Conn, error) {
	base := &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}
	if upstream == nil {
		return base.DialContext
	}
	if upstream.scheme == "http" || upstream.scheme == "https" {
		return func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialHTTPProxyTunnel(ctx, base, upstream, tlsCfg, addr, timeout)
		}
	}
	socksDialer, err := xproxy.SOCKS5("tcp", upstream.addr, upstream.auth, base)
	if err != nil {
		return func(context.Context, string, string) (net.Conn, error) {
			return nil, err
		}
	}
	if cd, ok := socksDialer.(xproxy.ContextDialer); ok {
		return cd.DialContext
	}
	return func(_ context.Context, network, addr string) (net.Conn, error) {
		return socksDialer.Dial(network, addr)
	}
}

func dialHTTPProxyTunnel(ctx context.Context, base *net.Dialer, upstream *upstreamTarget, tlsCfg *tls.Config, targetAddr string, timeout time.Duration) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var conn net.Conn
	var err error
	if upstream.scheme == "https" {
		td := &tls.Dialer{
			NetDialer: base,
			Config:    cloneTLSConfig(tlsCfg, upstream.host),
		}
		conn, err = td.DialContext(dialCtx, "tcp", upstream.addr)
	} else {
		conn, err = base.DialContext(dialCtx, "tcp", upstream.addr)
	}
	if err != nil {
		return nil, err
	}

	if deadline, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: targetAddr},
		Host:   targetAddr,
		Header: make(http.Header),
	}
	if upstream.basic != "" {
		req.Header.Set("Proxy-Authorization", upstream.basic)
	}
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = resp.Body.Close()
	_ = conn.SetDeadline(time.Time{})

	if resp.StatusCode == http.StatusProxyAuthRequired {
		_ = conn.Close()
		return nil, ErrUpstreamAuthFailed
	}
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, ErrUpstreamProtocol
	}
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

func cloneTLSConfig(base *tls.Config, serverName string) *tls.Config {
	if base == nil {
		return &tls.Config{ServerName: serverName}
	}
	cfg := base.Clone()
	if cfg.ServerName == "" {
		cfg.ServerName = serverName
	}
	return cfg
}

func isTimeoutErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

type discardLogger struct{}

func (discardLogger) Printf(string, ...any) {}
func (discardLogger) Errorf(string, ...any) {}

type passthroughResolver struct{}

func (passthroughResolver) Resolve(ctx context.Context, _ string) (context.Context, net.IP, error) {
	return ctx, nil, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

type trackedConn struct {
	net.Conn
	closeOnce sync.Once
	onClose   func()
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(c.onClose)
	return err
}

type connTracker struct {
	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
}

func newConnTracker() *connTracker {
	return &connTracker{
		conns: make(map[net.Conn]struct{}),
	}
}

func (t *connTracker) add(c net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.conns[c] = struct{}{}
	return true
}

func (t *connTracker) remove(c net.Conn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.conns, c)
}

func (t *connTracker) closeAll() {
	t.mu.Lock()
	t.closed = true
	conns := make([]net.Conn, 0, len(t.conns))
	for c := range t.conns {
		conns = append(conns, c)
	}
	t.conns = make(map[net.Conn]struct{})
	t.mu.Unlock()

	for _, c := range conns {
		_ = c.Close()
	}
}

type chanListener struct {
	addr net.Addr
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func newChanListener(addr net.Addr) *chanListener {
	return &chanListener{
		addr: addr,
		ch:   make(chan net.Conn),
		done: make(chan struct{}),
	}
}

func (l *chanListener) enqueue(c net.Conn) bool {
	select {
	case l.ch <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() {
		close(l.done)
	})
	return nil
}

func (l *chanListener) Addr() net.Addr {
	return l.addr
}
