// Package proxy implements the he-ipv6-proxy HTTP handler: a forward proxy
// (absolute-form plain HTTP plus CONNECT tunnels) that is a pure passthrough
// and adds no identifying headers.
package proxy

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/config"
	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/netx"
)

// DialFunc dials the upstream. run passes netx.Rotator.Dial; tests pass a plain
// dialer so no IPv6 pool is needed.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// strippedClientHeaders lists non-standard client-IP and upgrade headers that
// ReverseProxy does not automatically strip on its own.
var strippedClientHeaders = []string{
	"Upgrade",
	"Via",
	"X-Real-IP",
	"X-Client-IP",
	"True-Client-IP",
	"CF-Connecting-IP",
	"Fastly-Client-IP",
	"X-Forwarded-Port",
	"X-Forwarded-Scheme",
}

// Proxy is an http.Handler implementing an authenticated forward proxy.
type Proxy struct {
	rp          *httputil.ReverseProxy
	allow       []netip.Prefix
	auth        authChecker
	idleTimeout time.Duration
	drainGrace  time.Duration
	// dial opens CONNECT tunnels. It is the same rotating dialer the plain-HTTP
	// transport uses, so both paths draw one fresh pool address per connection.
	dial DialFunc
	log  *slog.Logger

	mu       sync.Mutex
	closing  bool
	tunnels  map[*tunnelPair]struct{}
	tunnelWG sync.WaitGroup
}

// New assembles the handler. dialFn performs the upstream connection.
func New(cfg *config.Config, dialFn DialFunc, log *slog.Logger) *Proxy {
	tr := &http.Transport{
		DialContext: dialFn,
		// Required: a pooled connection would reuse the source address across
		// requests and defeat per-request rotation. The cost is one extra
		// "Connection: close" on the upstream request, which carries neither
		// proxy identity nor client IP.
		DisableKeepAlives: true,
		// Explicit: setting DialContext disables HTTP/2 unless this is set.
		ForceAttemptHTTP2:     false,
		ResponseHeaderTimeout: cfg.Network.ResponseHeaderTimeout.Std(),
		ExpectContinueTimeout: time.Second,
	}

	rp := &httputil.ReverseProxy{
		Transport: tr,
		// Rewrite, not Director: the Director path re-adds X-Forwarded-For.
		// The Rewrite path strips Forwarded/X-Forwarded-* and adds nothing.
		Rewrite: func(pr *httputil.ProxyRequest) {
			// RFC 9110 §4.2.4 & RFC 9112 §3.2.2: strip URI userinfo and force
			// the outbound Host header to match the absolute-form authority so a
			// mismatched client Host header cannot trigger domain fronting.
			pr.Out.URL.User = nil
			pr.Out.Host = pr.In.URL.Host
			// ReverseProxy runs cleanQueryParams on the outbound query;
			// restore the client's bytes exactly.
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			for _, h := range strippedClientHeaders {
				pr.Out.Header.Del(h)
			}
			// Report the source address the rotating dialer bound to the
			// request's log line. GotConn fires once per request: keep-alives
			// are disabled, so the connection is always freshly dialed.
			if al := accessLogFrom(pr.In.Context()); al != nil {
				trace := &httptrace.ClientTrace{GotConn: func(ci httptrace.GotConnInfo) {
					if ci.Conn != nil {
						al.setSource(sourceAddr(ci.Conn.LocalAddr()))
					}
				}}
				pr.Out = pr.Out.WithContext(httptrace.WithClientTrace(pr.Out.Context(), trace))
			}
		},
		ModifyResponse: func(res *http.Response) error {
			// Prevent a malicious upstream from spoofing a 407 proxy challenge or
			// hijacking a plain-HTTP connection via an unsolicited 101 upgrade.
			if res.StatusCode == http.StatusProxyAuthRequired || res.StatusCode == http.StatusSwitchingProtocols {
				return fmt.Errorf("disallowed upstream status %d", res.StatusCode)
			}
			return nil
		},
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelError),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			switch {
			case errors.Is(err, netx.ErrBlockedTarget):
				log.Warn("blocked target", "host", r.URL.Host, "err", err)
				http.Error(w, "Forbidden", http.StatusForbidden)
			case errors.Is(err, context.Canceled):
				log.Debug("client canceled request", "host", r.URL.Host)
			case errors.Is(err, context.DeadlineExceeded):
				log.Error("upstream timeout", "host", r.URL.Host, "err", err)
				http.Error(w, "Gateway Timeout", http.StatusGatewayTimeout)
			default:
				log.Error("upstream failure", "host", r.URL.Host, "err", err)
				http.Error(w, "Bad Gateway", http.StatusBadGateway)
			}
		},
	}

	return &Proxy{
		rp:          rp,
		allow:       cfg.AllowPrefixes(),
		auth:        newAuthChecker(cfg.Auth),
		idleTimeout: cfg.Network.IdleTimeout.Std(),
		drainGrace:  defaultDrainGrace,
		dial:        dialFn,
		log:         log,
		tunnels:     make(map[*tunnelPair]struct{}),
	}
}

// Shutdown waits for active hijacked CONNECT tunnels to finish until ctx
// expires, then closes any remaining tunnel sockets so their handlers flush
// access logs cleanly before the process exits.
func (p *Proxy) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	p.closing = true
	p.mu.Unlock()

	done := make(chan struct{})
	go func() {
		p.tunnelWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		for tp := range p.tunnels {
			tp.closeBoth()
		}
		p.mu.Unlock()
		<-done
		return ctx.Err()
	}
}

// ServeHTTP handles forward-proxy requests: absolute-form plain HTTP and
// CONNECT tunnels. Every request produces exactly one log line, from here for
// plain HTTP and from serveConnect for tunnels.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.serveConnect(w, r)
		return
	}
	al := newAccessLog()
	defer p.logRequest(r, al)
	p.serveHTTP(&recorder{ResponseWriter: w, al: al}, r.WithContext(withAccessLog(r.Context(), al)))
}

// serveHTTP serves one absolute-form plain HTTP request. Authentication runs
// before URI-form validation so unauthenticated scanners probing "GET /" get
// 407 instead of a proxy-identifying 400 message.
func (p *Proxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !p.requireAllowedClient(w, r) {
		return
	}
	if !p.requireAuth(w, r) {
		return
	}
	if r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "bad request: expected an absolute http:// URI", http.StatusBadRequest)
		return
	}
	p.rp.ServeHTTP(w, r)
}

// requireAllowedClient enforces server.allow_cidrs when configured and writes
// 403 Forbidden when the client IP is outside every allowed prefix.
func (p *Proxy) requireAllowedClient(w http.ResponseWriter, r *http.Request) bool {
	if len(p.allow) == 0 {
		return true
	}
	ip, ok := parseRemoteIP(r.RemoteAddr)
	if ok {
		for _, pfx := range p.allow {
			if pfx.Contains(ip) {
				return true
			}
		}
	}
	http.Error(w, "Forbidden", http.StatusForbidden)
	return false
}

func parseRemoteIP(remoteAddr string) (netip.Addr, bool) {
	if ap, err := netip.ParseAddrPort(remoteAddr); err == nil {
		return ap.Addr().WithZone("").Unmap(), true
	}
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		if a, err := netip.ParseAddr(host); err == nil {
			return a.WithZone("").Unmap(), true
		}
	}
	if a, err := netip.ParseAddr(remoteAddr); err == nil {
		return a.WithZone("").Unmap(), true
	}
	return netip.Addr{}, false
}

// requireAuth answers 407 and reports false when the credentials are missing or
// wrong.
func (p *Proxy) requireAuth(w http.ResponseWriter, r *http.Request) bool {
	if p.auth.check(r) {
		return true
	}
	w.Header().Set("Proxy-Authenticate", `Basic realm="he-ipv6-proxy"`)
	http.Error(w, "proxy authentication required", http.StatusProxyAuthRequired)
	return false
}

// authChecker validates the single shared Basic credential in constant time
// without leaking credential lengths.
type authChecker struct {
	enabled  bool
	userHash [sha256.Size]byte
	passHash [sha256.Size]byte
}

func newAuthChecker(cfg config.AuthConfig) authChecker {
	return authChecker{
		enabled:  cfg.Enabled,
		userHash: sha256.Sum256([]byte(cfg.User)),
		passHash: sha256.Sum256([]byte(cfg.Pass)),
	}
}

func (a authChecker) check(r *http.Request) bool {
	if !a.enabled {
		return true
	}
	user, pass, ok := parseBasicAuth(r.Header.Get("Proxy-Authorization"))
	if !ok {
		return false
	}
	uh := sha256.Sum256([]byte(user))
	ph := sha256.Sum256([]byte(pass))
	uOK := subtle.ConstantTimeCompare(uh[:], a.userHash[:])
	pOK := subtle.ConstantTimeCompare(ph[:], a.passHash[:])
	return (uOK & pOK) == 1
}

const (
	basicScheme      = "Basic "
	maxAuthHeaderLen = 1024
)

// parseBasicAuth decodes a bounded Basic credentials header value.
func parseBasicAuth(h string) (user, pass string, ok bool) {
	if len(h) < len(basicScheme) || len(h) > maxAuthHeaderLen || !strings.EqualFold(h[:len(basicScheme)], basicScheme) {
		return "", "", false
	}
	dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(h[len(basicScheme):]))
	if err != nil {
		return "", "", false
	}
	user, pass, ok = strings.Cut(string(dec), ":")
	if !ok {
		return "", "", false
	}
	return user, pass, true
}
