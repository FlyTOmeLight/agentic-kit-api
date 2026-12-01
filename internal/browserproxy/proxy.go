// Package browserproxy enforces the Sandbox browser's outbound policy.
package browserproxy

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/browserpolicy"
)

type Resolver interface {
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
}

const ErrorHeader = "X-Agentic-Browser-Proxy-Error"

var errOutboundForbidden = errors.New("outbound target forbidden")

type Options struct {
	Address         string
	Policy          browserpolicy.Policy
	RequireAuth     bool
	Username        string
	Password        string
	Upstream        *url.URL
	Resolver        Resolver
	BaseDialContext func(context.Context, string, string) (net.Conn, error)
}

type Server struct {
	listener  net.Listener
	http      *http.Server
	transport *http.Transport
	options   Options
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	conns     map[net.Conn]struct{}
	closed    bool
}

func ParseUpstreamURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") ||
		strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("expected an absolute HTTP(S) proxy origin")
	}
	return u, nil
}

func ValidateUpstreamConfig(origin, secretName, secretKey string) error {
	if origin != "" {
		if _, err := ParseUpstreamURL(origin); err != nil {
			return errors.New("BrowserExternalProxyURL must be an HTTP(S) proxy origin without credentials")
		}
	}
	if secretKey != "" && secretName == "" {
		return errors.New("BrowserExternalProxySecretKey requires BrowserExternalProxySecretName")
	}
	if secretName != "" && origin == "" {
		return errors.New("BrowserExternalProxySecretName requires BrowserExternalProxyURL")
	}
	return nil
}

func Start(options Options) (*Server, error) {
	if err := browserpolicy.ValidatePolicy(options.Policy); err != nil {
		return nil, err
	}
	options.Policy = options.Policy.Normalized()
	if options.RequireAuth && options.Username == "" && options.Password == "" {
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return nil, err
		}
		options.Username, options.Password = "browser", hex.EncodeToString(secret[:])
	}
	if options.RequireAuth &&
		(options.Username == "" || options.Password == "" || strings.Contains(options.Username, ":")) {
		return nil, errors.New("proxy authentication requires username and password")
	}
	if options.Address == "" {
		options.Address = "127.0.0.1:0"
	}
	if options.Resolver == nil {
		options.Resolver = absoluteResolver{}
	}
	if options.BaseDialContext == nil {
		options.BaseDialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	listener, err := net.Listen("tcp", options.Address)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{listener: listener, options: options, conns: make(map[net.Conn]struct{}), ctx: ctx, cancel: cancel}
	s.transport = &http.Transport{
		DialContext:           s.SafeDialContext,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConns:          32,
		ResponseHeaderTimeout: time.Duration(options.Policy.MaxTimeoutSec+15) * time.Second,
	}
	if options.Upstream != nil {
		s.transport.Proxy = http.ProxyURL(options.Upstream)
		s.transport.DialContext = s.dial
	}
	s.http = &http.Server{
		Handler: s, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second,
		BaseContext: func(net.Listener) context.Context { return s.ctx }, ConnState: s.connState,
	}
	go func() { _ = s.http.Serve(listener) }()
	return s, nil
}

func (s *Server) Addr() string { return s.listener.Addr().String() }

func (s *Server) Credentials() (string, string) { return s.options.Username, s.options.Password }

func (s *Server) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.cancel()
	_ = s.listener.Close()
	for conn := range s.conns {
		_ = conn.Close()
	}
	s.mu.Unlock()
	_ = s.http.Close()
	s.transport.CloseIdleConnections()
}

func (s *Server) track(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = conn.Close()
		return false
	}
	s.conns[conn] = struct{}{}
	return true
}

func (s *Server) forget(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, conn)
}

func (s *Server) connState(conn net.Conn, state http.ConnState) {
	switch state {
	case http.StateNew:
		s.track(conn)
	case http.StateClosed:
		s.forget(conn)
	}
}

type trackedConn struct {
	net.Conn
	server *Server
}

func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.server.forget(c.Conn)
	return err
}

func (s *Server) dial(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := s.options.BaseDialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if !s.track(conn) {
		return nil, net.ErrClosed
	}
	return &trackedConn{Conn: conn, server: s}, nil
}

type absoluteResolver struct{}

func (absoluteResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, strings.TrimSuffix(host, ".")+".")
}

// SafeDialContext validates the complete answer before dialing a literal IP.
func (s *Server) SafeDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || browserpolicy.ValidateHost(host, s.options.Policy) != nil {
		return nil, errOutboundForbidden
	}
	addrs, err := s.options.Resolver.LookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, errors.New("outbound DNS lookup failed")
	}
	for _, ip := range addrs {
		addr, ok := netip.AddrFromSlice(ip.IP)
		if !ok || ip.Zone != "" || !browserpolicy.IsPublicAddr(addr) {
			return nil, errOutboundForbidden
		}
	}
	return s.dial(ctx, network, net.JoinHostPort(addrs[0].IP.String(), port))
}

func basicAuth(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

func writeProxyError(w http.ResponseWriter, status int, reason, message string) {
	w.Header().Set(ErrorHeader, reason)
	http.Error(w, message, status)
}

func writeOutboundError(w http.ResponseWriter, err error, message string) {
	var netErr net.Error
	switch {
	case errors.Is(err, errOutboundForbidden):
		writeProxyError(w, http.StatusForbidden, "policy", errOutboundForbidden.Error())
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		writeProxyError(w, http.StatusGatewayTimeout, "timeout", message)
	default:
		writeProxyError(w, http.StatusBadGateway, "upstream", message)
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.options.RequireAuth && subtle.ConstantTimeCompare(
		[]byte(r.Header.Get("Proxy-Authorization")), []byte(basicAuth(s.options.Username, s.options.Password)),
	) != 1 {
		w.Header().Set("Proxy-Authenticate", `Basic realm="sandbox"`)
		writeProxyError(w, http.StatusProxyAuthRequired, "authentication", "proxy authentication required")
		return
	}
	if r.Header.Get("Upgrade") != "" || headerHasToken(r.Header, "Connection", "upgrade") {
		writeProxyError(w, http.StatusForbidden, "policy", "protocol upgrade forbidden")
		return
	}
	if r.Method == http.MethodConnect {
		s.connect(w, r)
		return
	}
	if r.URL.Scheme != "http" {
		writeProxyError(w, http.StatusForbidden, "policy", "expected an absolute HTTP proxy request")
		return
	}
	u, err := browserpolicy.ValidateNavigationURL(r.URL.String(), s.options.Policy)
	if err != nil {
		writeProxyError(w, http.StatusForbidden, "policy", "outbound URL forbidden")
		return
	}
	out := r.Clone(r.Context())
	out.URL, out.Host, out.RequestURI = u, u.Host, ""
	stripHopHeaders(out.Header)
	response, err := s.transport.RoundTrip(out)
	if err != nil {
		writeOutboundError(w, err, "outbound HTTP request failed")
		return
	}
	defer response.Body.Close()
	if s.options.Upstream != nil && response.StatusCode == http.StatusProxyAuthRequired {
		reason := strings.TrimSpace(response.Header.Get(ErrorHeader))
		if reason == "" {
			reason = "authentication"
		}
		writeProxyError(w, http.StatusBadGateway, reason, "trusted egress proxy denied authentication")
		return
	}
	stripHopHeaders(response.Header)
	if s.options.Upstream == nil {
		response.Header.Del(ErrorHeader)
	}
	for key, values := range response.Header {
		w.Header()[key] = values
	}
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}

func headerHasToken(h http.Header, key, token string) bool {
	for _, values := range h.Values(key) {
		for value := range strings.SplitSeq(values, ",") {
			if strings.EqualFold(strings.TrimSpace(value), token) {
				return true
			}
		}
	}
	return false
}

func stripHopHeaders(h http.Header) {
	for _, values := range h.Values("Connection") {
		for value := range strings.SplitSeq(values, ",") {
			h.Del(strings.TrimSpace(value))
		}
	}
	for _, key := range []string{"Connection", "Proxy-Connection", "Proxy-Authenticate", "Proxy-Authorization", "Keep-Alive", "TE", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(key)
	}
}

func (s *Server) connect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.RequestURI)
	if err != nil || port != "443" || browserpolicy.ValidateHost(host, s.options.Policy) != nil ||
		r.ContentLength > 0 {
		writeProxyError(w, http.StatusForbidden, "policy", "CONNECT target forbidden")
		return
	}
	address := net.JoinHostPort(host, port)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var upstream net.Conn
	var fromUpstream io.Reader
	if s.options.Upstream == nil {
		upstream, err = s.SafeDialContext(ctx, "tcp", address)
		fromUpstream = upstream
	} else {
		upstream, fromUpstream, err = s.connectUpstream(ctx, address)
	}
	if err != nil {
		writeOutboundError(w, err, "outbound CONNECT failed")
		return
	}
	defer upstream.Close()
	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer s.forget(client)
	defer client.Close()
	if _, err := buffered.WriteString(
		"HTTP/1.1 200 Connection Established\r\n\r\n",
	); err != nil ||
		buffered.Flush() != nil {
		return
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = io.Copy(upstream, buffered.Reader)
		_ = upstream.Close()
	}()
	_, _ = io.Copy(client, fromUpstream)
	_ = client.Close()
	<-finished
}

func (s *Server) connectUpstream(ctx context.Context, target string) (net.Conn, io.Reader, error) {
	u := s.options.Upstream
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	conn, err := s.dial(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return nil, nil, err
	}
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	if u.Scheme == "https" {
		conn = tls.Client(conn, &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12})
	}
	r := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Host: target},
		Host:   target,
		Header: make(http.Header),
	}
	if u.User != nil {
		password, _ := u.User.Password()
		r.Header.Set("Proxy-Authorization", basicAuth(u.User.Username(), password))
	}
	if err := r.Write(conn); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, r)
	if err != nil || resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		return nil, nil, errors.New("trusted egress proxy denied CONNECT")
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, reader, nil
}
