package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/netx"
)

// defaultDrainGrace bounds how long the handler stays alive for the second copy
// direction after the first one finished. Without it a peer that never sends
// FIN would pin the handler (and the tunnel's source address) forever.
const defaultDrainGrace = 30 * time.Second

type tunnelPair struct {
	client     net.Conn
	up         net.Conn
	lastActive atomic.Int64
}

func (tp *tunnelPair) touch() {
	tp.lastActive.Store(time.Now().UnixNano())
}

func (tp *tunnelPair) closeBoth() {
	_ = tp.client.Close()
	_ = tp.up.Close()
}

type activityReader struct {
	r  io.Reader
	tp *tunnelPair
}

func (ar activityReader) Read(p []byte) (int, error) {
	n, err := ar.r.Read(p)
	if n > 0 {
		ar.tp.touch()
	}
	return n, err
}

func enableTCPKeepAlive(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(30 * time.Second)
	}
}

func (p *Proxy) registerTunnel(tp *tunnelPair) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return false
	}
	p.tunnels[tp] = struct{}{}
	p.tunnelWG.Add(1)
	return true
}

func (p *Proxy) unregisterTunnel(tp *tunnelPair) {
	p.mu.Lock()
	delete(p.tunnels, tp)
	p.mu.Unlock()
	p.tunnelWG.Done()
}

// serveConnect splices an opaque TCP stream between the client and target. TLS
// stays end-to-end: the proxy relays bytes and interprets none of them.
func (p *Proxy) serveConnect(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	target := r.URL.Host
	var (
		status     int // 0 = nothing was written back to the client
		sent, recv int64
		src        string
		regPair    *tunnelPair
	)
	// Single exit defer ensures the access log line is flushed BEFORE
	// unregisterTunnel signals Proxy.Shutdown that the tunnel handler finished.
	defer func() {
		p.log.Info("connect", "client", r.RemoteAddr, "target", truncateLogField(target), "status", status,
			"src", src, "sent", sent, "received", recv, "dur", time.Since(start).String())
		if regPair != nil {
			p.unregisterTunnel(regPair)
		}
	}()

	if !p.requireAllowedClient(w, r) {
		status = http.StatusForbidden
		return
	}
	if !p.requireAuth(w, r) {
		status = http.StatusProxyAuthRequired
		return
	}
	t, err := connectTarget(r)
	if err != nil {
		status = http.StatusBadRequest
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	target = t

	p.mu.Lock()
	closing := p.closing
	p.mu.Unlock()
	if closing {
		status = http.StatusServiceUnavailable
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return
	}

	// Dial before hijacking: while the ResponseWriter is still usable, a failed
	// dial reaches the client as a clean status code instead of a truncated tunnel.
	up, err := p.dial(r.Context(), "tcp", target)
	if err != nil {
		switch {
		case errors.Is(err, netx.ErrBlockedTarget):
			status = http.StatusForbidden
			p.log.Warn("blocked target", "target", target, "err", err)
			http.Error(w, "Forbidden", http.StatusForbidden)
		case errors.Is(err, context.DeadlineExceeded):
			status = http.StatusGatewayTimeout
			p.log.Error("upstream timeout", "target", target, "err", err)
			http.Error(w, "Gateway Timeout", http.StatusGatewayTimeout)
		default:
			status = http.StatusBadGateway
			p.log.Error("upstream failure", "target", target, "err", err)
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
		}
		return
	}
	defer up.Close()
	src = sourceAddr(up.LocalAddr())

	hj, ok := w.(http.Hijacker)
	if !ok {
		status = http.StatusInternalServerError
		p.log.Error("connection is not hijackable", "client", r.RemoteAddr)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	client, brw, err := hj.Hijack()
	if err != nil {
		if client != nil {
			_ = client.Close()
		}
		p.log.Error("hijack failed", "client", r.RemoteAddr, "err", err)
		return
	}
	defer client.Close()

	// Clear any server header-read deadline inherited before Hijack.
	_ = client.SetDeadline(time.Time{})
	enableTCPKeepAlive(client)
	enableTCPKeepAlive(up)

	tp := &tunnelPair{client: client, up: up}
	tp.touch()
	if !p.registerTunnel(tp) {
		return
	}
	regPair = tp

	// The tunnel has no framing, so the reply is written on the raw connection.
	if _, err := brw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if err := brw.Flush(); err != nil {
		return
	}
	status = http.StatusOK

	// Drain any bytes pipelined behind CONNECT (e.g. a TLS ClientHello) first,
	// then release the bufio wrapper so the steady-state copy runs against raw
	// connections without retaining per-tunnel bufio buffers.
	var preSent int64
	if buffered := brw.Reader.Buffered(); buffered > 0 {
		n, err := io.CopyN(up, brw.Reader, int64(buffered))
		preSent = n
		tp.touch()
		if err != nil {
			sent = preSent
			return
		}
	}
	brw = nil

	stopIdle := make(chan struct{})
	defer close(stopIdle)
	if p.idleTimeout > 0 {
		go p.watchTunnelIdle(tp, stopIdle)
	}

	sentC := make(chan int64, 1)
	receivedC := make(chan int64, 1)
	go func() {
		n, _ := io.Copy(up, activityReader{r: client, tp: tp})
		closeWrite(up)
		sentC <- n
	}()
	go func() {
		n, _ := io.Copy(client, activityReader{r: up, tp: tp})
		closeWrite(client)
		receivedC <- n
	}()

	// Whichever direction finishes first has already relayed the FIN to its
	// peer via closeWrite; give the opposite direction a bounded window to
	// drain what is still in flight, then close both sockets and collect the
	// exact byte count from the second goroutine.
	grace := p.drainGrace
	if grace <= 0 {
		grace = defaultDrainGrace
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case sent = <-sentC:
		timer.Reset(grace)
		select {
		case recv = <-receivedC:
		case <-timer.C:
			tp.closeBoth()
			recv = <-receivedC
		}
	case recv = <-receivedC:
		timer.Reset(grace)
		select {
		case sent = <-sentC:
		case <-timer.C:
			tp.closeBoth()
			sent = <-sentC
		}
	}
	sent += preSent
}

func (p *Proxy) watchTunnelIdle(tp *tunnelPair, stop <-chan struct{}) {
	step := p.idleTimeout / 4
	if step < 10*time.Millisecond {
		step = 10 * time.Millisecond
	}
	if step > 5*time.Second {
		step = 5 * time.Second
	}
	ticker := time.NewTicker(step)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			last := time.Unix(0, tp.lastActive.Load())
			if time.Since(last) >= p.idleTimeout {
				tp.closeBoth()
				return
			}
		}
	}
}

// connectTarget returns the authority a CONNECT request names. net/http parses
// authority-form into URL.Host, but it also accepts degenerate values such as
// "http:" (host "http", empty port) or port 0, so the port is validated here.
func connectTarget(r *http.Request) (string, error) {
	host, port, err := net.SplitHostPort(r.URL.Host)
	if err != nil || host == "" {
		return "", errors.New("CONNECT target must be host:port")
	}
	pNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil || pNum == 0 {
		return "", fmt.Errorf("CONNECT target port %q must be in 1..65535", port)
	}
	return net.JoinHostPort(host, port), nil
}

// closeWrite half-closes c so its peer sees EOF while the opposite direction
// keeps flowing; a full Close would cut off data still in flight.
func closeWrite(c net.Conn) {
	type closeWriter interface{ CloseWrite() error }
	if cw, ok := c.(closeWriter); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}
