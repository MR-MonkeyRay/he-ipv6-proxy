//go:build !linux

package netx

import (
	"errors"
	"fmt"
	"net/netip"
	"syscall"
)

func setFreebindSocketOpts(_ syscall.RawConn) error {
	return fmt.Errorf("IPV6_FREEBIND requires Linux: %w", errors.ErrUnsupported)
}

func probeBindAddr(_ netip.Addr) error {
	return fmt.Errorf("IPV6_FREEBIND requires Linux: %w", errors.ErrUnsupported)
}
