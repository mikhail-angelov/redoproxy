package proxy

import (
	"bufio"
	"bytes"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikhail-angelov/redoproxy/proxy/middleware"
	"github.com/stretchr/testify/assert"
)

type TestMatcher struct {
	RouteGroup *RouteGroup
	Result     bool
	Host       string

	calls atomic.Int32
}

func (tm *TestMatcher) LookupGroup(host string) (*RouteGroup, bool) {
	tm.Host = host
	tm.calls.Add(1)
	return tm.RouteGroup, tm.Result
}

func TestReverseProxy(t *testing.T) {
	var backendCalled atomic.Bool
	errCh := make(chan string, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalled.Store(true)
		if r.Method != http.MethodGet {
			errCh <- "expected GET method, got " + r.Method
			return
		}

		if r.URL.Path != "/test" {
			errCh <- "expected path /test, got " + r.URL.Path
			return
		}

		if r.URL.Query().Get("mode") != "ok" {
			errCh <- "expected query mode=ok, got " + r.URL.RawQuery
			return
		}
		//test new headers

		if got := r.Header.Get("X-Forwarded-Host"); got != "example.com" {
			errCh <- "expected X-Forwarded-Host example.com, got " + got
			return
		}
		if got := r.Header.Get("X-Forwarded-Proto"); got != "http" {
			errCh <- "expected X-Forwarded-Proto http, got " + got
			return
		}

		if got := r.Header.Get("X-Real-Ip"); got == "" {
			errCh <- "expected X-Real-Ip to be set"
			return
		}

		if got := r.Header.Get("X-Request-Id"); got == "" {
			errCh <- "expected X-Request-Id to be set"
			return
		}

		w.Header().Set("X-Backend", "test-backend")
		w.WriteHeader(http.StatusOK)

		_, _ = w.Write([]byte("backend response"))
	}))
	defer backend.Close()
	tm := TestMatcher{
		RouteGroup: &RouteGroup{
			Domain: "example.com",
			Upstreams: []Upstream{{
				Server: backend.URL,
			}},
			MaxBodySize:             1,
			ConcurrentRequestsLimit: 1,
		},
		Result: true,
	}
	proxy := NewHttpProxy(":0", &tm)

	getReq := httptest.NewRequest(http.MethodGet, "http://example.com/test?mode=ok", nil)

	rr := httptest.NewRecorder()
	proxy.ServeHTTP(rr, getReq)

	res := rr.Result()
	defer func() {
		_ = res.Body.Close()
	}()

	select {
	case msg := <-errCh:
		assert.Fail(t, msg)
	default:
	}

	assert.True(t, backendCalled.Load())
	assert.Equal(t, int32(1), tm.calls.Load())
	assert.Equal(t, "example.com", tm.Host)
	assert.Equal(t, http.StatusOK, res.StatusCode)
	assert.Equal(t, "test-backend", res.Header.Get("X-Backend"))
	body, err := io.ReadAll(res.Body)

	assert.NoError(t, err)
	assert.Equal(t, "backend response", string(body))
}
func TestReverseProxyInvalidDomain(t *testing.T) {
	var backendCalled atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalled.Store(true)
	}))
	defer backend.Close()
	tm := TestMatcher{
		RouteGroup: &RouteGroup{
			Domain: "example.com",
			Upstreams: []Upstream{{
				Server: backend.URL,
			}},
		},
		Result: false,
	}
	proxy := NewHttpProxy(":0", &tm)

	getReq := httptest.NewRequest(http.MethodGet, "http://invalid.com/test", nil)

	rr := httptest.NewRecorder()
	proxy.ServeHTTP(rr, getReq)

	res := rr.Result()
	defer func() {
		_ = res.Body.Close()
	}()

	assert.False(t, backendCalled.Load())
	assert.Equal(t, "invalid.com", tm.Host)
	assert.Equal(t, http.StatusNotFound, res.StatusCode)
}
func TestReverseProxyInvalidUrl(t *testing.T) {
	tm := TestMatcher{
		RouteGroup: &RouteGroup{
			Domain: "example.com",
			Upstreams: []Upstream{{
				Server: "http://%",
			}},
			MaxBodySize:             1,
			ConcurrentRequestsLimit: 1,
		},
		Result: true,
	}
	proxy := NewHttpProxy(":0", &tm)

	getReq := httptest.NewRequest(http.MethodGet, "http://example.com/test", nil)

	rr := httptest.NewRecorder()
	proxy.ServeHTTP(rr, getReq)

	res := rr.Result()
	defer func() {
		_ = res.Body.Close()
	}()

	assert.Equal(t, "example.com", tm.Host)
	assert.Equal(t, http.StatusBadGateway, res.StatusCode)
}

func TestReverseProxyUpstreamConnectionRefused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NoError(t, err)

	addr := ln.Addr().String()

	err = ln.Close()
	assert.NoError(t, err)

	tm := TestMatcher{
		RouteGroup: &RouteGroup{
			Domain: "example.com",
			Upstreams: []Upstream{{
				Server: "http://" + addr,
			}},
			MaxBodySize:             1,
			ConcurrentRequestsLimit: 1,
		},
		Result: true,
	}

	proxy := NewHttpProxy(":0", &tm)

	req := httptest.NewRequest(http.MethodGet, "http://example.com/test", nil)

	rr := httptest.NewRecorder()

	proxy.ServeHTTP(rr, req)

	res := rr.Result()
	defer func() {
		_ = res.Body.Close()
	}()
	assert.NoError(t, err)
	assert.Equal(t, "example.com", tm.Host)
	assert.Equal(t, http.StatusBadGateway, res.StatusCode)
}

func TestReverseProxyLogsGeneratedRequestIDWithoutQuery(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Seen-Id", r.Header.Get(middleware.RequestIDHeader))
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	tm := TestMatcher{
		RouteGroup: &RouteGroup{
			Domain: "example.com",
			Upstreams: []Upstream{{
				Server: backend.URL,
			}},
		},
		Result: true,
	}

	proxy := NewHttpProxy(":0", &tm)

	req := httptest.NewRequest(http.MethodGet, "http://example.com/test", nil)
	req.Header.Set(middleware.RequestIDHeader, "test-request-id")
	req.URL.RawQuery = "token=private-value"

	rr := httptest.NewRecorder()
	proxy.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	id := rr.Header().Get(middleware.RequestIDHeader)
	assert.NotEmpty(t, id)
	assert.NotEqual(t, "test-request-id", id)
	assert.Equal(t, id, rr.Header().Get("Seen-Id"))
	assert.Contains(t, logs.String(), "request_id="+id)
	assert.NotContains(t, logs.String(), "private-value")
}

func TestReverseProxyHealth(t *testing.T) {
	tm := TestMatcher{
		RouteGroup: &RouteGroup{
			Domain: "example.com",
			Upstreams: []Upstream{{
				Server: "http://%",
			}},
		},
		Result: true,
	}
	proxy := NewHttpProxy(":0", &tm)

	getReq := httptest.NewRequest(http.MethodGet, "http://example.com/health", nil)

	rr := httptest.NewRecorder()
	proxy.ServeHTTP(rr, getReq)

	res := rr.Result()
	defer func() {
		_ = res.Body.Close()
	}()

	body, err := io.ReadAll(res.Body)

	assert.NoError(t, err)
	assert.Equal(t, "ok", string(body))
	assert.Equal(t, int32(0), tm.calls.Load())
	assert.Equal(t, http.StatusOK, res.StatusCode)
}

func TestReverseProxyRejectsTooLargeRequestBody(t *testing.T) {
	var backendCalled atomic.Bool

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendCalled.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	tm := TestMatcher{
		RouteGroup: &RouteGroup{
			Domain: "example.com",
			Upstreams: []Upstream{{
				Server: backend.URL,
			}},
			MaxBodySize: 1,
		},
		Result: true,
	}
	proxy := NewHttpProxy(":0", &tm)
	req := httptest.NewRequest(http.MethodPost, "http://example.com/upload", strings.NewReader("test me"))
	rr := httptest.NewRecorder()

	proxy.ServeHTTP(rr, req)
	res := rr.Result()
	defer func() {
		_ = res.Body.Close()
	}()
	assert.False(t, backendCalled.Load())
	assert.Equal(t, http.StatusRequestEntityTooLarge, res.StatusCode)
}
func TestReverseProxyRejectsStreamingBodyOverLimit(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	tm := TestMatcher{
		RouteGroup: &RouteGroup{
			Domain: "example.com",
			Upstreams: []Upstream{{
				Server: backend.URL,
			}},
			MaxBodySize: 1,
		},
		Result: true,
	}

	proxy := NewHttpProxy(":0", &tm)

	req := httptest.NewRequest(http.MethodPost, "http://example.com/upload", strings.NewReader("test me"))
	req.ContentLength = -1

	rr := httptest.NewRecorder()
	proxy.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusRequestEntityTooLarge, rr.Code)
}

func TestReverseProxyRouteTimeout(t *testing.T) {
	// Backend that is slower than the route's timeout → the proxy must abort the
	// upstream request and return 504 rather than hanging or resetting the conn.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	tm := TestMatcher{
		RouteGroup: &RouteGroup{
			Domain:    "example.com",
			Upstreams: []Upstream{{Server: backend.URL}},
			Timeout:   50 * time.Millisecond,
		},
		Result: true,
	}
	front := httptest.NewServer(NewHttpProxy(":0", &tm))
	defer front.Close()

	start := time.Now()
	res, err := front.Client().Get(front.URL + "/slow")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()

	assert.Equal(t, http.StatusGatewayTimeout, res.StatusCode)
	assert.Less(t, elapsed, 250*time.Millisecond, "should give up at the route timeout, not wait for the backend")
}

func TestReverseProxyRouteTimeoutAllowsSlowUpstream(t *testing.T) {
	// A backend slower than the former global 30s cap would have been fine here
	// only because the route grants a longer timeout; assert the happy path still
	// completes when the backend finishes within the route timeout.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	tm := TestMatcher{
		RouteGroup: &RouteGroup{
			Domain:    "example.com",
			Upstreams: []Upstream{{Server: backend.URL}},
			Timeout:   500 * time.Millisecond,
		},
		Result: true,
	}
	proxy := NewHttpProxy(":0", &tm)

	req := httptest.NewRequest(http.MethodGet, "http://example.com/slow", nil)
	rr := httptest.NewRecorder()
	proxy.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "ok", rr.Body.String())
}

func TestReverseProxyRejectsUpgradeByDefault(t *testing.T) {
	p := NewHttpProxy(":0", &TestMatcher{Result: true, RouteGroup: &RouteGroup{Domain: "example.com"}})
	req := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusForbidden, rr.Code)
}

func TestReverseProxyUpgradeOutlivesRouteTimeout(t *testing.T) {
	// A WebSocket stays open past the route timeout: the timeout bounds requests, not upgraded connections.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() {
			_ = conn.Close()
		}()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
		_ = rw.Flush()
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = rw.WriteString(line)
		_ = rw.Flush()
	}))
	defer backend.Close()

	tm := TestMatcher{
		RouteGroup: &RouteGroup{
			Domain:       "example.com",
			Upstreams:    []Upstream{{Server: backend.URL}},
			Timeout:      50 * time.Millisecond,
			AllowUpgrade: true,
		},
		Result: true,
	}
	front := httptest.NewServer(NewHttpProxy(":0", &tm))
	defer front.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
	assert.NoError(t, err)
	defer func() {
		_ = conn.Close()
	}()
	_, err = conn.Write([]byte("GET /ws HTTP/1.1\r\nHost: example.com\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n"))
	assert.NoError(t, err)
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, nil)
	assert.NoError(t, err)
	assert.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

	time.Sleep(150 * time.Millisecond)
	_, err = conn.Write([]byte("ping\n"))
	assert.NoError(t, err)
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	line, err := r.ReadString('\n')
	assert.NoError(t, err)
	assert.Equal(t, "ping\n", line)
}

func TestDomainRateLimit(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "https", r.Header.Get("X-Forwarded-Proto"))
		assert.Equal(t, r.Host, r.Header.Get("X-Forwarded-Host"))
		assert.Equal(t, r.Header.Get("X-Real-Ip"), r.Header.Get("X-Forwarded-For"))
		assert.Contains(t, []string{"192.0.2.1", "192.0.2.2"}, r.Header.Get("X-Forwarded-For"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()
	routes := buildRouteMap([]dockerContainer{{
		Name: "app", State: "running", IP: "127.0.0.1", Port: 3000,
		Labels: map[string]string{
			"redoproxy.enabled": "true", "redoproxy.domain": "ru.example, en.example",
			"redoproxy.rate_per_second": "1", "redoproxy.rate_burst": "2",
		},
	}})
	for _, route := range routes {
		route.Upstreams[0].Server = backend.URL
	}
	p := NewHttpProxy(":0", &Discovery{routeMap: routes})
	send := func(host, remote, forwarded string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://"+host+"/", nil)
		req.RemoteAddr = remote
		req.Header.Set("X-Forwarded-For", forwarded)
		rr := httptest.NewRecorder()
		p.ServeHTTP(rr, req)
		return rr
	}
	assert.Equal(t, 204, send("ru.example", "192.0.2.1:123", "192.0.2.9").Code)
	assert.Equal(t, 204, send("ru.example", "192.0.2.1:456", "192.0.2.8").Code)
	blocked := send("RU.example:443", "192.0.2.1:789", "192.0.2.7")
	assert.Equal(t, 429, blocked.Code)
	assert.Equal(t, "1", blocked.Header().Get("Retry-After"))
	redirect := NewSSL(p.Matcher, "dev@example.com", t.TempDir(), ":8080", "").Handler()
	req := httptest.NewRequest(http.MethodGet, "http://ru.example/", nil)
	req.RemoteAddr = "192.0.2.1:123"
	rr := httptest.NewRecorder()
	redirect.ServeHTTP(rr, req)
	assert.Equal(t, 429, rr.Code)
	assert.NotEmpty(t, rr.Header().Get(middleware.RequestIDHeader))
	assert.Equal(t, 204, send("en.example", "192.0.2.1:789", "192.0.2.7").Code)
	assert.Equal(t, 204, send("ru.example", "192.0.2.2:789", "192.0.2.7").Code)
}
