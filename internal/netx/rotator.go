// Package netx provides the source-address rotating dialer: every outbound
// connection binds a fresh random address drawn from the configured IPv6 /64.
package netx

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	mathrand "math/rand/v2"
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/dedup"
)

// Rotator dials TCP connections with a fresh, never-recently-reused source
// address from an IPv6 /64 pool.
type Rotator struct {
	prefix      netip.Prefix
	set         *dedup.Set
	dialTimeout time.Duration
	log         *slog.Logger
	randRead    func([]byte) (int, error)
}

// New returns a Rotator over prefix. prefix must be a valid IPv6 /64; anything
// else is a programming error and panics (config.Validate rejects it first).
// A fresh *net.Dialer is built per dial, so no state is shared between calls.
func New(prefix netip.Prefix, set *dedup.Set, dialTimeout time.Duration, log *slog.Logger) *Rotator {
	prefix = prefix.Masked()
	if !prefix.IsValid() || !prefix.Addr().Is6() || prefix.Addr().Is4In6() || prefix.Bits() != 64 {
		panic(fmt.Sprintf("netx: prefix %v is not an IPv6 /64", prefix))
	}
	return &Rotator{
		prefix:      prefix,
		set:         set,
		dialTimeout: dialTimeout,
		log:         log,
		randRead:    rand.Read,
	}
}

// isReservedIID reports whether s falls in an IPv6 interface-identifier range
// reserved for anycast use:
//   - 0x0000000000000000: RFC 4291 §2.6.1 Subnet-Router Anycast
//   - 0xfdffffffffffff80..0xfdffffffffffffff: RFC 2526 / RFC 5453 Reserved Subnet Anycast (Modified EUI-64)
//   - 0xffffffffffffff80..0xffffffffffffffff: RFC 2526 Reserved Subnet Anycast (non-EUI-64)
func isReservedIID(s uint64) bool {
	if s == 0 {
		return true
	}
	if s&0xffffffffffffff80 == 0xfdffffffffffff80 {
		return true
	}
	return s >= 0xffffffffffffff80
}

// draw returns a random non-reserved 64-bit interface identifier without
// folding reserved hits onto ::1 (often used as a host bridge/gateway IP).
func (r *Rotator) draw() uint64 {
	var buf [8]byte
	for attempt := 0; attempt < 4; attempt++ {
		if _, err := r.randRead(buf[:]); err != nil {
			break
		}
		if s := binary.BigEndian.Uint64(buf[:]); !isReservedIID(s) {
			return s
		}
	}
	for {
		if s := mathrand.Uint64(); !isReservedIID(s) {
			return s
		}
	}
}

// nextSrc returns an unused source address from the pool together with its IID
// suffix. It blocks only while collisions occur, which requires a broken RNG.
func (r *Rotator) nextSrc() (netip.Addr, uint64) {
	suffix := r.draw()
	for i := 0; isReservedIID(suffix) || !r.set.Reserve(suffix); i++ {
		if i >= 32 {
			// Unreachable with a working RNG (collision odds ~1e-13 per
			// draw). Probe forward from a non-gateway offset so a degenerate
			// RNG cannot hang a request or bias toward ::1.
			if suffix < 2 {
				suffix = 2
			}
			for ; isReservedIID(suffix) || !r.set.Reserve(suffix); suffix++ {
			}
			break
		}
		suffix = r.draw()
	}
	b := r.prefix.Addr().As16()
	binary.BigEndian.PutUint64(b[8:], suffix)
	return netip.AddrFrom16(b), suffix
}

// setFreebind enables IPV6_FREEBIND (and IP_BIND_ADDRESS_NO_PORT) on the
// freshly created socket. It runs after socket() and before bind(), which is
// what makes a non-local source address bindable without root.
func setFreebind(_ context.Context, _, _ string, c syscall.RawConn) error {
	return setFreebindSocketOpts(c)
}

// dialOne dials addr from the single source address src.
func (r *Rotator) dialOne(ctx context.Context, src netip.Addr, network, addr string) (net.Conn, error) {
	d := &net.Dialer{
		Timeout:        r.dialTimeout,
		LocalAddr:      net.TCPAddrFromAddrPort(netip.AddrPortFrom(src, 0)),
		ControlContext: setFreebind,
	}
	return d.DialContext(ctx, network, addr)
}

// Dial implements the http.Transport DialContext hook. It dials addr from a
// fresh source address and, on connect-phase failure only, retries once from a
// second fresh source before giving up.
func (r *Rotator) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	network = ipv6Only(network)

	src1, _ := r.nextSrc()
	c, err1 := r.dialOne(ctx, src1, network, addr)
	if err1 == nil {
		r.log.Debug("dial", "src", src1.String(), "target", addr)
		return c, nil
	}
	if ctx.Err() != nil {
		return nil, err1
	}

	r.log.Debug("dial retry with new source", "src", src1.String(), "target", addr, "err", err1)
	src2, _ := r.nextSrc()
	c2, err2 := r.dialOne(ctx, src2, network, addr)
	if err2 == nil {
		r.log.Debug("dial", "src", src2.String(), "target", addr, "attempt", 2)
		return c2, nil
	}
	return nil, fmt.Errorf("dial %s from %s (retry %s): %w", addr, src1, src2, errors.Join(err1, err2))
}

// ProbeBind verifies that a source address from the pool can be bound without
// privilege, i.e. that the kernel honours IPV6_FREEBIND. It creates a throwaway
// AF_INET6 socket, enables FREEBIND, binds a fresh in-pool address and closes
// it again: no packets are sent.
func (r *Rotator) ProbeBind() error {
	src, _ := r.nextSrc()
	return probeBindAddr(src)
}

// ProbeDial dials target from a fresh in-pool source and closes it. Success
// proves the whole path: bind, local AnyIP route, host nexthop route and
// return traffic.
func (r *Rotator) ProbeDial(ctx context.Context, target string) error {
	src, _ := r.nextSrc()
	c, err := r.dialOne(ctx, src, "tcp6", target)
	if err != nil {
		return fmt.Errorf("dial %s from %s: %w", target, src, err)
	}
	return c.Close()
}

// ipv6Only maps the TCP networks onto tcp6 so an IPv4-only target fails with
// "no suitable address" instead of a family mismatch: egress is IPv6-only.
func ipv6Only(network string) string {
	switch network {
	case "tcp", "tcp4", "tcp6":
		return "tcp6"
	default:
		return network
	}
}
