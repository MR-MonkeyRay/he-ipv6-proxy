//go:build linux

package netx

import (
	"fmt"
	"net/netip"
	"syscall"
)

const (
	// ipv6Freebind is IPV6_FREEBIND (include/uapi/linux/in6.h: 0x4e = 78).
	// Unlike IPV6_TRANSPARENT it requires no capability, so binding a non-local
	// source address works unprivileged.
	ipv6Freebind = 0x4e

	// ipBindAddressNoPort is IP_BIND_ADDRESS_NO_PORT (include/uapi/linux/in.h: 24).
	// On AF_INET6 TCP sockets Linux forwards SOL_IP/IPPROTO_IP setsockopt calls to
	// ip_setsockopt, deferring ephemeral port selection from bind(src, 0) to
	// connect() 4-tuple hashing so high-churn TIME_WAIT sockets do not mark kernel
	// inet_bind_bucket entries as non-reusable for ordinary outbound connections.
	ipBindAddressNoPort = 24
)

func setFreebindSocketOpts(c syscall.RawConn) error {
	var serr error
	if err := c.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6, ipv6Freebind, 1)
		if serr == nil {
			_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, ipBindAddressNoPort, 1)
		}
	}); err != nil {
		return err
	}
	return serr
}

func probeBindAddr(src netip.Addr) error {
	fd, err := syscall.Socket(syscall.AF_INET6, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("socket(AF_INET6): %w", err)
	}
	defer syscall.Close(fd)
	if err := syscall.SetsockoptInt(fd, syscall.IPPROTO_IPV6, ipv6Freebind, 1); err != nil {
		return fmt.Errorf("setsockopt(IPV6_FREEBIND): %w", err)
	}
	_ = syscall.SetsockoptInt(fd, syscall.IPPROTO_IP, ipBindAddressNoPort, 1)
	if err := syscall.Bind(fd, &syscall.SockaddrInet6{Addr: src.As16()}); err != nil {
		return fmt.Errorf("bind %s: %w", src, err)
	}
	return nil
}
