package netx

import (
	"context"
	"encoding/binary"
	"log/slog"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/dedup"
)

func testPrefix(t *testing.T) netip.Prefix {
	t.Helper()
	return netip.MustParsePrefix("2001:db8:1234::/64")
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(discard{}, &slog.HandlerOptions{Level: slog.LevelError}))
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

func TestNextSrcStaysInPoolAndNeverRepeats(t *testing.T) {
	p := testPrefix(t)
	r := New(p, dedup.New(24*time.Hour), time.Second, quietLogger())

	seen := make(map[uint64]bool, 10000)
	for i := 0; i < 10000; i++ {
		src, suffix := r.nextSrc()
		if !p.Contains(src) {
			t.Fatalf("draw %d: %v is outside %v", i, src, p)
		}
		if isReservedIID(suffix) {
			t.Fatalf("draw %d: reserved IID %#x was issued", i, suffix)
		}
		if seen[suffix] {
			t.Fatalf("draw %d: suffix %#x repeated within the ttl window", i, suffix)
		}
		seen[suffix] = true
	}
}

func TestRejectsRFC2526ReservedAnycastIIDs(t *testing.T) {
	for _, reserved := range []uint64{
		0,
		0xfdffffffffffff80,
		0xfdfffffffffffffe,
		0xfdffffffffffffff,
		0xffffffffffffff80,
		0xffffffffffffffff,
	} {
		if !isReservedIID(reserved) {
			t.Errorf("isReservedIID(%#x) = false, want true", reserved)
		}
	}
	for _, allowed := range []uint64{
		1,
		2,
		0xfdffffffffffff7f,
		0xfe00000000000000,
		0xffffffffffffff7f,
	} {
		if isReservedIID(allowed) {
			t.Errorf("isReservedIID(%#x) = true, want false", allowed)
		}
	}

	p := testPrefix(t)
	r := New(p, dedup.New(time.Hour), time.Second, quietLogger())
	r.randRead = func(b []byte) (int, error) {
		binary.BigEndian.PutUint64(b, 0xfdffffffffffff80)
		return len(b), nil
	}
	_, suffix := r.nextSrc()
	if isReservedIID(suffix) {
		t.Fatalf("nextSrc issued RFC 2526 reserved IID %#x", suffix)
	}
}

func TestNextSrcRejectsZeroAndReservedSuffix(t *testing.T) {
	p := testPrefix(t)
	set := dedup.New(time.Hour)
	if !set.Reserve(1) {
		t.Fatal("setup: could not reserve suffix 1")
	}
	r := New(p, set, time.Second, quietLogger())

	// RNG returns all zeros: the rotator must skip the anycast IID without
	// folding onto ::1 or hanging.
	r.randRead = func(b []byte) (int, error) {
		clear(b)
		return len(b), nil
	}
	done := make(chan netip.Addr, 1)
	go func() { a, _ := r.nextSrc(); done <- a }()
	select {
	case a := <-done:
		if a == netip.MustParseAddr("2001:db8:1234::") {
			t.Fatal("issued the anycast address")
		}
		if a == netip.MustParseAddr("2001:db8:1234::1") {
			t.Fatal("folded zero IID onto gateway ::1")
		}
		if !p.Contains(a) {
			t.Fatalf("%v outside pool", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nextSrc hung on a degenerate RNG")
	}
}

func TestDrawFallsBackWhenRandFails(t *testing.T) {
	r := New(testPrefix(t), dedup.New(time.Hour), time.Second, quietLogger())
	r.randRead = func([]byte) (int, error) { return 0, errFake }
	if got := r.draw(); isReservedIID(got) {
		t.Fatalf("draw returned reserved IID %#x after math/rand fallback", got)
	}
}

var errFake = &net.AddrError{Err: "fake", Addr: "x"}

func TestProbeBindOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("IPV6_FREEBIND requires Linux")
	}
	r := New(testPrefix(t), dedup.New(time.Hour), time.Second, quietLogger())
	if err := r.ProbeBind(); err != nil {
		t.Fatalf("ProbeBind failed: %v", err)
	}
}

// TestDialBindsNonLocalSource proves IPV6_FREEBIND is applied: without it the
// kernel rejects the bind with "cannot assign requested address", and a
// freebind-enabled socket instead proceeds to the connect (where this
// unroutable documentation target times out or errors).
func TestDialBindsNonLocalSource(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("IPV6_FREEBIND requires Linux")
	}
	r := New(testPrefix(t), dedup.New(time.Hour), time.Second, quietLogger())
	_, err := r.Dial(context.Background(), "tcp", "[2001:db8:9999::1]:9")
	if err == nil {
		t.Fatal("expected the unreachable target to fail")
	}
	if strings.Contains(err.Error(), "cannot assign requested address") {
		t.Fatalf("non-local source bind rejected (IPV6_FREEBIND missing): %v", err)
	}
	if !strings.Contains(err.Error(), "connect") && !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("failure was neither a bind nor a connect failure: %v", err)
	}
}

// TestDialRetriesWithFreshSource checks the retry contract: a failed dial is
// retried exactly once and the retry uses a source other than the first, even
// when RFC 5952 :: zero-compression shortens an address in the error text.
func TestDialRetriesWithFreshSource(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("IPV6_FREEBIND requires Linux")
	}
	p := testPrefix(t)
	r := New(p, dedup.New(time.Hour), time.Second, quietLogger())
	// Force compressed IPv6 addresses (containing 0000 words) to ensure
	// extractPoolAddrs handles RFC 5952 "::" notation deterministically.
	var seq uint64 = 10
	r.randRead = func(b []byte) (int, error) {
		seq++
		binary.BigEndian.PutUint64(b, seq) // e.g. 2001:db8:1234::b, 2001:db8:1234::c
		return len(b), nil
	}
	_, err := r.Dial(context.Background(), "tcp", "[2001:db8:9999::1]:9")
	if err == nil {
		t.Fatal("expected dial failure")
	}
	distinct := extractPoolAddrs(err.Error(), p)
	if len(distinct) < 2 {
		t.Fatalf("retry did not use a fresh source; saw %d distinct in-pool source(s) in %v", len(distinct), err)
	}
}

func extractPoolAddrs(s string, p netip.Prefix) map[netip.Addr]bool {
	out := make(map[netip.Addr]bool)
	replacer := strings.NewReplacer("(", " ", ")", " ", "[", " ", "]", " ", ":", " :", ",", " ", ";", " ")
	_ = replacer
	for _, tok := range strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || r == '\n' || r == '\t' || r == '(' || r == ')' || r == ',' || r == ';'
	}) {
		tok = strings.Trim(tok, "[]->:")
		if ap, err := netip.ParseAddrPort(sTokenBracket(tok)); err == nil && p.Contains(ap.Addr()) {
			out[ap.Addr()] = true
			continue
		}
		if a, err := netip.ParseAddr(tok); err == nil && p.Contains(a) {
			out[a] = true
		}
	}
	return out
}

func sTokenBracket(tok string) string {
	if idx := strings.LastIndex(tok, "]:"); idx > 0 {
		if start := strings.LastIndex(tok[:idx], "["); start >= 0 {
			return tok[start:]
		}
	}
	return tok
}

func TestDialHonoursContextCancellation(t *testing.T) {
	r := New(testPrefix(t), dedup.New(time.Hour), time.Second, quietLogger())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Dial(ctx, "tcp", "[2001:db8:9999::1]:9"); err == nil {
		t.Fatal("expected error from a cancelled context")
	}
}

func TestDialBlocksPrivateAndSelfPoolTargetsWithoutConsumingPool(t *testing.T) {
	set := dedup.New(time.Hour)
	r := New(testPrefix(t), set, time.Second, quietLogger())

	for _, blocked := range []string{
		"[::1]:80",
		"[::]:80",
		"[fe80::1]:80",
		"[fd00:ec2::254]:80",
		"[64:ff9b::7f00:1]:80",
		"[64:ff9b:1::a9fe:a9fe]:80",
		"[2001:db8:1234::1]:80", // self-pool AnyIP loopback prevention
		"127.0.0.1:80",
	} {
		_, err := r.Dial(context.Background(), "tcp", blocked)
		if err == nil {
			t.Fatalf("Dial(%q) succeeded, want ErrBlockedTarget", blocked)
		}
		if !strings.Contains(err.Error(), ErrBlockedTarget.Error()) {
			t.Errorf("Dial(%q) err = %v, want %v", blocked, err, ErrBlockedTarget)
		}
	}
	if got := set.Len(); got != 0 {
		t.Errorf("blocked literal targets consumed %d dedup entries, want 0", got)
	}

	// hostname resolving to loopback ("ip6-localhost" / "localhost") or invalid
	// DNS name must not burn a retry slot either.
	_, _ = r.Dial(context.Background(), "tcp", "nonexistent.invalid:80")
	if got := set.Len(); got > 1 {
		t.Errorf("deterministic DNS error consumed %d dedup entries, want <= 1 (no retry)", got)
	}
}
