// Package egress is the outbound router every agy process (via its loopback
// HTTP CONNECT proxy) and in-process Cloud Code proxy (via DialContext) use.
// Each account's connections go through its route: an upstream HTTP proxy,
// a direct connection (only when the admin allows it), or nowhere. A missing
// proxy setting therefore refuses connections instead of quietly connecting
// directly.
//
//	agy       ──CONNECT host:443, Basic account:token──▶ egress ──▶ upstream proxy ──▶ host
//	cloudcode ──DialContext(ctx, account, host:443)────▶   │    └──▶ host            (direct, if allowed)
//	                                                       └──▶ 403 / error          (no route)
//
// agy 1.5.3 sends all its traffic through HTTPS_PROXY with CONNECT and
// passes the URL's user info as Proxy-Authorization (verified).
package egress

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	dialTimeout = 15 * time.Second
	// headTimeout bounds reading a CONNECT request or an upstream reply.
	headTimeout = 15 * time.Second
	// maxHeadBytes caps an upstream proxy's CONNECT response head.
	maxHeadBytes = 16 << 10
	// recentHosts is how many distinct hosts an account's stats keep.
	recentHosts = 20
	// noRouteReason is reported when an account has no proxy and direct is off.
	noRouteReason = "no proxy configured for the account, no fallback proxy, and direct connections are not allowed"
)

// Route is where an account's connections go. The zero Route refuses
// them.
type Route struct {
	// Proxy is an upstream http:// proxy URL, possibly with user info.
	Proxy string
	// Direct connects to the target itself; it is set only when the
	// admin allows direct connections.
	Direct bool
}

// Refused reports whether the route lets no connection out.
func (r Route) Refused() bool { return r.Proxy == "" && !r.Direct }

// compiledRoute pre-parses Route.Proxy once on SetRoute / ParseRules so
// connection handshakes do not repeat url.Parse and base64 encoding.
type compiledRoute struct {
	Route
	proxyHost string
	proxyAuth string // "" or "Proxy-Authorization: Basic <b64>\r\n"
	parseErr  error
}

func compileRoute(r Route) compiledRoute {
	cr := compiledRoute{Route: r}
	if r.Proxy == "" {
		return cr
	}
	u, err := url.Parse(r.Proxy)
	if err != nil {
		cr.parseErr = err
		return cr
	}
	cr.proxyHost = u.Host
	if u.User != nil {
		password, _ := u.User.Password()
		cr.proxyAuth = "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+password)) + "\r\n"
	}
	return cr
}

// Server is the loopback proxy and in-process dialer shared by all accounts.
type Server struct {
	log      *slog.Logger
	listener net.Listener

	mu       sync.Mutex
	accounts map[string]*account
	rules    []Rule
	rulesVer uint64
}

type account struct {
	name     string
	token    string
	route    compiledRoute
	routeVer uint64
	// tunnels are the open connections; route or rule changes close stale ones.
	tunnels  map[*tunnel]struct{}
	bytesOut atomic.Int64
	bytesIn  atomic.Int64
	stats    Stats
}

type tunnel struct {
	target           string
	route            Route
	client, upstream net.Conn
}

func (t *tunnel) close() {
	if t.client != nil {
		t.client.Close()
	}
	t.upstream.Close()
}

// Stats describe an account's traffic since the relay started.
type Stats struct {
	// Route describes the current route without credentials: "proxy
	// http://host:port", "direct", or "refused".
	Route       string
	Open        int
	Connections int64
	BytesOut    int64
	BytesIn     int64
	// Rejected counts connections blocked by egress rules (REJECT / REJECT-DROP).
	Rejected int64
	Refused  int64
	// LastError is the newest refused or failed connection.
	LastError   string
	LastErrorAt time.Time
	// Hosts are the most recently used targets, newest first.
	Hosts []HostStat
}

type HostStat struct {
	Host        string
	Connections int64
	Rejected    int64
	LastAt      time.Time
}

// Start listens on a loopback port.
func Start(log *slog.Logger) (*Server, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("egress proxy: %w", err)
	}
	s := &Server{log: log, listener: listener, accounts: map[string]*account{}}
	go s.serve()
	return s, nil
}

// Close stops accepting; open tunnels end with their processes.
func (s *Server) Close() error { return s.listener.Close() }

// Register adds the account (or keeps its token) and returns the proxy
// URL its agy must use for HTTPS_PROXY.
func (s *Server) Register(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.accounts[name]
	if a == nil {
		a = &account{name: name, token: rand.Text(), tunnels: map[*tunnel]struct{}{}}
		a.stats.Route = describe(a.route.Route)
		s.accounts[name] = a
	}
	return (&url.URL{Scheme: "http", User: url.UserPassword(name, a.token), Host: s.listener.Addr().String()}).String()
}

// Forget removes the account and closes its tunnels.
func (s *Server) Forget(name string) {
	s.mu.Lock()
	a := s.accounts[name]
	delete(s.accounts, name)
	tunnels := a.takeTunnels()
	s.mu.Unlock()
	closeAll(tunnels)
}

// SetRoute changes where the account's connections go. Open tunnels whose
// effective route changed are closed so agy and Cloud Code reconnect through
// the new one.
func (s *Server) SetRoute(name string, route Route) {
	compiled := compileRoute(route)
	s.mu.Lock()
	a := s.accounts[name]
	if a == nil || a.route.Route == route {
		s.mu.Unlock()
		return
	}
	a.route = compiled
	a.routeVer++
	a.stats.Route = describe(route)
	a.stats.LastError = ""
	a.stats.LastErrorAt = time.Time{}
	tunnels := s.takeStaleTunnels(a)
	s.mu.Unlock()
	closeAll(tunnels)
	s.log.Info("egress route changed", "account", name, "route", describe(route), "closed", len(tunnels))
}

// SetRules replaces the global egress rules and closes any open tunnels that
// the new rules reject or route differently.
func (s *Server) SetRules(rules []Rule) {
	s.mu.Lock()
	if rulesEqual(s.rules, rules) {
		s.mu.Unlock()
		return
	}
	s.rules = slices.Clone(rules)
	s.rulesVer++
	var stale []*tunnel
	for _, a := range s.accounts {
		stale = append(stale, s.takeStaleTunnels(a)...)
	}
	s.mu.Unlock()
	closeAll(stale)
	s.log.Info("egress rules changed", "rules", len(rules), "closed", len(stale))
}

func rulesEqual(a, b []Rule) bool {
	return slices.EqualFunc(a, b, func(x, y Rule) bool { return x.raw == y.raw })
}

func (s *Server) takeStaleTunnels(a *account) []*tunnel {
	var stale []*tunnel
	for t := range a.tunnels {
		now := resolve(s.rules, a.route, t.target)
		if now.reject || now.route.Refused() || now.route.Route != t.route {
			stale = append(stale, t)
			delete(a.tunnels, t)
		}
	}
	return stale
}

// Stats returns the account's traffic, or false when it is unknown.
func (s *Server) Stats(name string) (Stats, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.accounts[name]
	if a == nil {
		return Stats{}, false
	}
	st := a.stats
	st.Open = len(a.tunnels)
	st.BytesOut = a.bytesOut.Load()
	st.BytesIn = a.bytesIn.Load()
	st.Hosts = slices.Clone(st.Hosts)
	return st, true
}

// DialContext opens an outbound TCP connection for account to target
// ("host:port") following the account's egress route and global rules.
// The returned connection is tracked and closed when the account's route,
// rules, or registration changes; bytes read and written update Stats live.
func (s *Server) DialContext(ctx context.Context, account, target string) (net.Conn, error) {
	a, dec, rulesVer, routeVer, ok := s.decide(account, target)
	if !ok {
		return nil, fmt.Errorf("unknown egress account %q", account)
	}
	if dec.reject {
		return nil, fmt.Errorf("egress rule rejected %s: %s", target, dec.rule)
	}
	if dec.route.Refused() {
		s.fail(a, target, noRouteReason)
		return nil, fmt.Errorf("%s: %s", target, noRouteReason)
	}
	upstream, err := dialRoute(ctx, dec.route, target)
	if err != nil {
		if !errors.Is(ctx.Err(), context.Canceled) {
			s.fail(a, target, err.Error())
		}
		return nil, err
	}
	t := &tunnel{target: target, route: dec.route.Route, upstream: upstream}
	if !s.open(a, t, dec.host, rulesVer, routeVer) {
		t.close()
		return nil, fmt.Errorf("egress route for %s changed while dialing", target)
	}
	return &trackedConn{Conn: upstream, server: s, account: a, tunnel: t}, nil
}

// trackedConn accounts bytes in real time for in-process DialContext tunnels
// and unregisters the tunnel on Close.
type trackedConn struct {
	net.Conn
	server  *Server
	account *account
	tunnel  *tunnel
	once    sync.Once
}

func (c *trackedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.account.bytesIn.Add(int64(n))
	}
	return n, err
}

func (c *trackedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.account.bytesOut.Add(int64(n))
	}
	return n, err
}

func (c *trackedConn) Close() error {
	var err error
	c.once.Do(func() {
		err = c.Conn.Close()
		c.server.closed(c.account.name, c.tunnel, 0, 0)
	})
	return err
}

func (a *account) takeTunnels() []*tunnel {
	if a == nil {
		return nil
	}
	out := make([]*tunnel, 0, len(a.tunnels))
	for t := range a.tunnels {
		out = append(out, t)
	}
	clear(a.tunnels)
	return out
}

func closeAll(tunnels []*tunnel) {
	for _, t := range tunnels {
		t.close()
	}
}

func describe(r Route) string {
	switch {
	case r.Proxy != "":
		u, err := url.Parse(r.Proxy)
		if err != nil {
			return "proxy (unreadable)"
		}
		return "proxy " + (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
	case r.Direct:
		return "direct"
	}
	return "refused"
}

func (s *Server) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				s.log.Error("egress proxy stopped", "err", err)
			}
			return
		}
		go s.handle(conn)
	}
}

func (s *Server) handle(client net.Conn) {
	client.SetDeadline(time.Now().Add(headTimeout))
	reader := bufio.NewReader(client)
	req, err := http.ReadRequest(reader)
	if err != nil {
		client.Close()
		return
	}
	a, ok := s.authenticate(req)
	if !ok {
		s.log.Warn("egress connection with a bad token", "target", req.Host)
		reply(client, http.StatusProxyAuthRequired, "Proxy-Authenticate: Basic realm=\"proxy\"\r\n")
		return
	}
	if req.Method != http.MethodConnect {
		s.fail(a, req.Host, fmt.Sprintf("%s %s refused: only CONNECT is proxied", req.Method, req.URL))
		reply(client, http.StatusMethodNotAllowed, "")
		return
	}
	target := req.Host
	a, dec, rulesVer, routeVer, ok := s.decide(a.name, target)
	if !ok {
		reply(client, http.StatusProxyAuthRequired, "Proxy-Authenticate: Basic realm=\"proxy\"\r\n")
		return
	}
	if dec.reject {
		if dec.drop {
			client.Close()
			return
		}
		reply(client, http.StatusForbidden, "")
		return
	}
	if dec.route.Refused() {
		s.fail(a, target, noRouteReason)
		reply(client, http.StatusForbidden, "")
		return
	}

	upstream, err := dialRoute(context.Background(), dec.route, target)
	if err != nil {
		s.fail(a, target, err.Error())
		reply(client, http.StatusBadGateway, "")
		return
	}
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		client.Close()
		upstream.Close()
		return
	}
	client.SetDeadline(time.Time{})

	t := &tunnel{target: target, route: dec.route.Route, client: client, upstream: upstream}
	if !s.open(a, t, dec.host, rulesVer, routeVer) {
		t.close() // the route or rules changed while dialing; agy reconnects
		return
	}
	var out int64
	done := make(chan struct{})
	go func() {
		out, _ = io.Copy(upstream, reader) // reader holds bytes sent after the CONNECT head
		t.close()
		close(done)
	}()
	in, _ := io.Copy(client, upstream)
	t.close()
	<-done
	s.closed(a.name, t, out, in)
}

// authenticate maps Proxy-Authorization to the account.
func (s *Server) authenticate(req *http.Request) (*account, bool) {
	name, token, ok := basicAuth(req.Header.Get("Proxy-Authorization"))
	if !ok {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.accounts[name]
	if a == nil || subtle.ConstantTimeCompare([]byte(a.token), []byte(token)) != 1 {
		return nil, false
	}
	return a, true
}

// decide evaluates global rules and the account's route outside s.mu using an
// immutable snapshot of s.rules, returning the versions observed so open can
// skip re-evaluation when nothing changed during dialing.
func (s *Server) decide(name, target string) (*account, decision, uint64, uint64, bool) {
	s.mu.Lock()
	a := s.accounts[name]
	if a == nil {
		s.mu.Unlock()
		return nil, decision{}, 0, 0, false
	}
	rules, rulesVer := s.rules, s.rulesVer
	route, routeVer := a.route, a.routeVer
	s.mu.Unlock()

	dec := resolve(rules, route, target)
	if dec.reject {
		s.mu.Lock()
		if s.accounts[name] == a {
			a.stats.Rejected++
			a.stats.Hosts = touchHost(a.stats.Hosts, dec.host, time.Now(), true)
		}
		s.mu.Unlock()
		s.log.Debug("egress connection rejected by rule", "account", a.name, "target", target, "rule", dec.rule)
	}
	return a, dec, rulesVer, routeVer, true
}

func basicAuth(header string) (user, password string, ok bool) {
	encoded, ok := strings.CutPrefix(header, "Basic ")
	if !ok {
		return "", "", false
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", "", false
	}
	return strings.Cut(string(raw), ":")
}

// open records a tunnel; it reports false when the account is gone or its
// effective route changed while dialing.
func (s *Server) open(a *account, t *tunnel, host string, rulesVer, routeVer uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accounts[a.name] != a {
		return false
	}
	if s.rulesVer != rulesVer || a.routeVer != routeVer {
		now := resolve(s.rules, a.route, t.target)
		if now.reject || now.route.Route != t.route {
			return false
		}
	}
	a.tunnels[t] = struct{}{}
	a.stats.Connections++
	a.stats.Hosts = touchHost(a.stats.Hosts, host, time.Now(), false)
	return true
}

func (s *Server) closed(name string, t *tunnel, out, in int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.accounts[name]
	if a == nil {
		return
	}
	delete(a.tunnels, t)
	if out > 0 {
		a.bytesOut.Add(out)
	}
	if in > 0 {
		a.bytesIn.Add(in)
	}
}

func (s *Server) fail(a *account, target, reason string) {
	s.log.Error("egress connection refused", "account", a.name, "target", target, "reason", reason)
	s.mu.Lock()
	defer s.mu.Unlock()
	a.stats.Refused++
	a.stats.LastError, a.stats.LastErrorAt = target+": "+reason, time.Now()
}

// touchHost moves host to the front of the recent list.
func touchHost(hosts []HostStat, host string, at time.Time, rejected bool) []HostStat {
	entry := HostStat{Host: host, LastAt: at}
	if rejected {
		entry.Rejected = 1
	} else {
		entry.Connections = 1
	}
	if i := slices.IndexFunc(hosts, func(h HostStat) bool { return h.Host == host }); i >= 0 {
		entry.Connections += hosts[i].Connections
		entry.Rejected += hosts[i].Rejected
		hosts = slices.Delete(hosts, i, i+1)
	}
	hosts = slices.Insert(hosts, 0, entry)
	if len(hosts) > recentHosts {
		hosts = hosts[:recentHosts]
	}
	return hosts
}

func reply(conn net.Conn, status int, headers string) {
	fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\n%sContent-Length: 0\r\nConnection: close\r\n\r\n", status, http.StatusText(status), headers)
	conn.Close()
}

// dialRoute connects to target directly or through the upstream proxy.
func dialRoute(ctx context.Context, route compiledRoute, target string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: dialTimeout}
	if route.Direct {
		conn, err := dialer.DialContext(ctx, "tcp", target)
		if err != nil {
			return nil, fmt.Errorf("direct connection failed: %w", err)
		}
		return conn, nil
	}
	if route.parseErr != nil {
		return nil, fmt.Errorf("upstream proxy URL: %w", route.parseErr)
	}
	conn, err := dialer.DialContext(ctx, "tcp", route.proxyHost)
	if err != nil {
		return nil, fmt.Errorf("upstream proxy %s unreachable: %w", route.proxyHost, err)
	}
	tunConn, err := connectThrough(ctx, conn, route, target)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return tunConn, nil
}

// connectThrough opens a CONNECT tunnel to target over conn.
func connectThrough(ctx context.Context, conn net.Conn, route compiledRoute, target string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("upstream proxy %s: %w", route.proxyHost, err)
	}
	deadline := time.Now().Add(headTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	head := "CONNECT " + target + " HTTP/1.1\r\nHost: " + target + "\r\n" + route.proxyAuth + "\r\n"
	if _, err := io.WriteString(conn, head); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("upstream proxy %s: %w", route.proxyHost, ctxErr)
		}
		return nil, fmt.Errorf("upstream proxy %s: %w", route.proxyHost, err)
	}
	br := bufio.NewReader(conn)
	status, err := readHead(br)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("upstream proxy %s: %w", route.proxyHost, ctxErr)
		}
		return nil, fmt.Errorf("upstream proxy %s: %w", route.proxyHost, err)
	}
	if !strings.HasPrefix(status, "HTTP/1.1 200") && !strings.HasPrefix(status, "HTTP/1.0 200") {
		return nil, fmt.Errorf("upstream proxy %s refused CONNECT %s: %s", route.proxyHost, target, status)
	}
	if !stop() {
		// Context cancelled concurrently; do not hand back a conn whose
		// deadline may have been tripped by the AfterFunc callback.
		return nil, fmt.Errorf("upstream proxy %s: %w", route.proxyHost, ctx.Err())
	}
	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, br: br}, nil
	}
	return conn, nil
}

// readHead reads an HTTP response head up to its blank line and returns the
// status line. Callers must drain any bytes left buffered in br.
func readHead(br *bufio.Reader) (string, error) {
	var status strings.Builder
	firstLine := true
	total := 0
	lineLen := 0
	for {
		frag, err := br.ReadSlice('\n')
		total += len(frag)
		if total > maxHeadBytes {
			return "", errors.New("reply head too long")
		}
		if firstLine {
			status.Write(frag)
		}
		lineLen += len(frag)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return "", err
		}
		isBlank := (lineLen == 2 && frag[0] == '\r' && frag[1] == '\n') || (lineLen == 1 && frag[0] == '\n')
		if !firstLine && isBlank {
			return strings.TrimRight(status.String(), "\r\n"), nil
		}
		firstLine = false
		lineLen = 0
	}
}

// bufferedConn drains bytes already buffered in br by connectThrough before
// handing reads and splice(2) transfers directly to the underlying net.Conn.
type bufferedConn struct {
	net.Conn
	br *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	if c.br != nil {
		if c.br.Buffered() > 0 {
			return c.br.Read(p)
		}
		c.br = nil
	}
	return c.Conn.Read(p)
}

func (c *bufferedConn) WriteTo(w io.Writer) (int64, error) {
	if c.br != nil {
		br := c.br
		c.br = nil
		return br.WriteTo(w)
	}
	return io.Copy(w, c.Conn)
}

func (c *bufferedConn) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(c.Conn, r)
}
