package browserproxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/browserpolicy"
)

type lookupFunc func(context.Context, string) ([]net.IPAddr, error)

func (f lookupFunc) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return f(ctx, host)
}

func TestProxyRejectsWithoutOutboundConnections(t *testing.T) {
	var rejectedConnections atomic.Int32
	forbidden := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	forbidden.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			rejectedConnections.Add(1)
		}
	}
	forbidden.Start()
	defer forbidden.Close()
	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("proxy credentials reached destination")
		}
		if r.URL.Path == "/private" {
			http.Redirect(w, r, "http://127.0.0.1/", http.StatusFound)
			return
		}
		if r.URL.Path == "/blocked" {
			http.Redirect(w, r, "http://blocked.example.com/", http.StatusFound)
			return
		}
		w.Header().Set(ErrorHeader, "spoofed")
		w.Header().Set("Connection", "close")
	}))
	defer allowed.Close()
	var rebinding atomic.Int32
	proxy, err := Start(Options{
		Policy:      browserpolicy.Policy{AllowHTTP: true, BlockedDomains: []string{"blocked.example.com"}},
		RequireAuth: true,
		Resolver: lookupFunc(func(_ context.Context, host string) ([]net.IPAddr, error) {
			switch host {
			case "mixed.example.com":
				return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}, {IP: net.ParseIP("10.0.0.1")}}, nil
			case "private.example.com":
				return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
			case "rebind.example.com":
				if rebinding.Add(1) > 1 {
					return []net.IPAddr{{IP: net.ParseIP("::ffff:127.0.0.1")}}, nil
				}
			}
			return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
		}),
		BaseDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			target := forbidden.Listener.Addr().String()
			if address == "1.1.1.1:80" {
				target = allowed.Listener.Addr().String()
			}
			return (&net.Dialer{}).DialContext(ctx, network, target)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	username, password := proxy.Credentials()
	proxyURL := &url.URL{Scheme: "http", Host: proxy.Addr(), User: url.UserPassword(username, password)}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}
	request := func(raw string, status int, headers http.Header) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		if headers != nil {
			req.Header = headers
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		if res.StatusCode != status {
			t.Fatalf("%s = %d, want %d", raw, res.StatusCode, status)
		}
		wantReason := ""
		if status == http.StatusForbidden {
			wantReason = "policy"
		}
		if got := res.Header.Get(ErrorHeader); got != wantReason {
			t.Fatalf("%s: proxy error reason = %q, want %q", raw, got, wantReason)
		}
	}
	request("http://127.0.0.1/", 403, nil)
	request("http://private.example.com/", 403, nil)
	request("http://mixed.example.com/", 403, nil)
	request("http://allowed.example.com/private", 302, nil)
	request("http://127.0.0.1/", 403, nil)
	request("http://allowed.example.com/blocked", 302, nil)
	request("http://blocked.example.com/", 403, nil)
	request("http://rebind.example.com/", 200, nil)
	request("http://rebind.example.com/", 403, nil)
	if rebinding.Load() != 2 {
		t.Fatalf("rebind resolutions = %d", rebinding.Load())
	}
	request(
		"http://allowed.example.com/",
		403,
		http.Header{"Connection": {"Keep-Alive, Upgrade"}, "Upgrade": {"websocket"}},
	)
	request("http://allowed.example.com:8080/", 403, nil)
	conn, res := openTunnel(t, proxy, "allowed.example.com:8443", basicAuth(username, password))
	conn.Close()
	if res.StatusCode != 403 || res.Header.Get(ErrorHeader) != "policy" {
		t.Fatalf("non-standard CONNECT = %d %v", res.StatusCode, res.Header)
	}
	conn, res = openTunnel(t, proxy, "allowed.example.com:443", basicAuth(username, "wrong"))
	conn.Close()
	if res.StatusCode != 407 || res.Header.Get(ErrorHeader) != "authentication" {
		t.Fatalf("unauthenticated CONNECT = %d %v", res.StatusCode, res.Header)
	}
	if count := rejectedConnections.Load(); count != 0 {
		t.Fatalf("forbidden listener accepted %d connections", count)
	}
}

func TestHTTPProxyChainPreservesOnlyTrustedErrorHeader(t *testing.T) {
	var blockedConnections atomic.Int32
	blocked := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	blocked.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			blockedConnections.Add(1)
		}
	}
	blocked.Start()
	defer blocked.Close()
	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(ErrorHeader, "spoofed")
		w.WriteHeader(http.StatusOK)
	}))
	defer allowed.Close()
	egress, err := Start(Options{
		Policy: browserpolicy.Policy{AllowHTTP: true, BlockedDomains: []string{"blocked.example"}},
		Resolver: lookupFunc(func(_ context.Context, host string) ([]net.IPAddr, error) {
			if host == "blocked.example" {
				return []net.IPAddr{{IP: net.ParseIP("1.0.0.1")}}, nil
			}
			return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
		}),
		BaseDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			target := allowed.Listener.Addr().String()
			if address == "1.0.0.1:80" {
				target = blocked.Listener.Addr().String()
			}
			return (&net.Dialer{}).DialContext(ctx, network, target)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer egress.Close()
	guard, err := Start(Options{
		Policy: browserpolicy.Policy{
			AllowHTTP:      true,
			AllowedDomains: []string{"blocked.example", "allowed.example"},
		},
		Upstream: &url.URL{Scheme: "http", Host: egress.Addr()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	transport := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: guard.Addr()})}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	for _, tc := range []struct {
		host   string
		status int
		header string
	}{
		{host: "blocked.example", status: http.StatusForbidden, header: "policy"},
		{host: "allowed.example", status: http.StatusOK},
	} {
		res, err := client.Get("http://" + tc.host + "/")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode != tc.status || res.Header.Get(ErrorHeader) != tc.header {
			t.Fatalf("%s: status=%d headers=%v", tc.host, res.StatusCode, res.Header)
		}
	}
	if count := blockedConnections.Load(); count != 0 {
		t.Fatalf("blocked origin accepted %d connections", count)
	}
	authEgress, err := Start(Options{
		Policy:      browserpolicy.Policy{AllowHTTP: true},
		RequireAuth: true,
		Username:    "egress-user",
		Password:    "egress-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer authEgress.Close()
	badAuthGuard, err := Start(Options{
		Policy: browserpolicy.Policy{AllowHTTP: true, AllowedDomains: []string{"allowed.example"}},
		Upstream: &url.URL{
			Scheme: "http",
			User:   url.UserPassword("egress-user", "wrong-secret"),
			Host:   authEgress.Addr(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer badAuthGuard.Close()
	authTransport := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: badAuthGuard.Addr()})}
	defer authTransport.CloseIdleConnections()
	authClient := &http.Client{Transport: authTransport, Timeout: 5 * time.Second}
	res, err := authClient.Get("http://allowed.example/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadGateway || res.Header.Get(ErrorHeader) != "authentication" {
		t.Fatalf("upstream 407: status=%d headers=%v", res.StatusCode, res.Header)
	}
}

func TestProxyResponseHeaderTimeoutAndErrors(t *testing.T) {
	for _, tc := range []struct {
		dialErr error
		status  int
		reason  string
	}{
		{dialErr: io.ErrUnexpectedEOF, status: http.StatusBadGateway, reason: "upstream"},
		{dialErr: context.DeadlineExceeded, status: http.StatusGatewayTimeout, reason: "timeout"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			upstream, err := ParseUpstreamURL("http://proxy.example.com")
			if err != nil {
				t.Fatal(err)
			}
			proxy, err := Start(Options{
				Policy:   browserpolicy.Policy{AllowHTTP: true, MaxTimeoutSec: 120},
				Upstream: upstream,
				BaseDialContext: func(context.Context, string, string) (net.Conn, error) {
					return nil, tc.dialErr
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer proxy.Close()
			if got := proxy.transport.ResponseHeaderTimeout; got != 135*time.Second {
				t.Fatalf("response header timeout = %s, want 135s", got)
			}
			res := httptest.NewRecorder()
			proxy.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "http://example.com/", nil))
			if res.Code != tc.status || res.Header().Get(ErrorHeader) != tc.reason {
				t.Fatalf("proxy error = %d %v", res.Code, res.Header())
			}
		})
	}
}

func openTunnel(t *testing.T, proxy *Server, address, auth string) (net.Conn, *http.Response) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxy.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, err = fmt.Fprintf(
		conn,
		"CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n",
		address,
		address,
		auth,
	)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return conn, response
}

func TestCloseCutsActiveTunnel(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	proxy, err := Start(Options{
		RequireAuth: true,
		Resolver: lookupFunc(func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
		}),
		BaseDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != "1.1.1.1:443" {
				return nil, fmt.Errorf("unpinned address %s", address)
			}
			return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	user, password := proxy.Credentials()
	client, res := openTunnel(t, proxy, "allowed.example.com:443", basicAuth(user, password))
	if res.StatusCode != 200 {
		t.Fatalf("CONNECT = %d", res.StatusCode)
	}
	upstream, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	for _, conn := range []net.Conn{upstream, client} {
		_ = conn.SetDeadline(time.Now().Add(time.Second))
	}
	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	var data [4]byte
	if _, err := io.ReadFull(upstream, data[:]); err != nil || string(data[:]) != "ping" {
		t.Fatalf("tunnel did not forward data: %q %v", data, err)
	}
	proxy.Close()
	for _, conn := range []net.Conn{upstream, client} {
		if _, err := conn.Read(data[:]); err != io.EOF {
			t.Fatalf("tunnel stayed open: %v", err)
		}
	}
}
