package proxy

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"

	"github.com/pires/go-proxyproto"
)

// Binary signature prefix for PROXY protocol v2 headers
var proxyV2Signature = []byte{0x0D, 0x0A, 0x0D, 0x0A, 0x00, 0x0D, 0x0A, 0x51, 0x55, 0x49, 0x54, 0x0A}

// PROXY protocol v2 command and address family bytes
const (
	proxyV2CmdProxy  = 0x21 // Version 2, PROXY command
	proxyV2CmdLocal  = 0x20 // Version 2, LOCAL command
	proxyV2FamTCPv4  = 0x11 // AF_INET, SOCK_STREAM
	proxyV2FamTCPv6  = 0x21 // AF_INET6, SOCK_STREAM
	proxyV2FamUnspec = 0x00 // AF_UNSPEC
	proxyV2LenTCPv4  = 12
	proxyV2LenTCPv6  = 36
)

// Writes a PROXY v2 header or LOCAL fallback
func WriteProxyV2Header(w io.Writer, clientAddr, listenerAddr net.Addr) error {
	var buf bytes.Buffer
	buf.Write(proxyV2Signature)

	src, sok := clientAddr.(*net.TCPAddr)
	dst, dok := listenerAddr.(*net.TCPAddr)
	if !sok || !dok || src.IP.To16() == nil || dst.IP.To16() == nil {
		buf.WriteByte(proxyV2CmdLocal)
		buf.WriteByte(proxyV2FamUnspec)
		binary.Write(&buf, binary.BigEndian, uint16(0))
		_, err := w.Write(buf.Bytes())
		return err
	}

	buf.WriteByte(proxyV2CmdProxy)
	if src4, dst4 := src.IP.To4(), dst.IP.To4(); src4 != nil && dst4 != nil {
		buf.WriteByte(proxyV2FamTCPv4)
		binary.Write(&buf, binary.BigEndian, uint16(proxyV2LenTCPv4))
		buf.Write(src4)
		buf.Write(dst4)
	} else {
		buf.WriteByte(proxyV2FamTCPv6)
		binary.Write(&buf, binary.BigEndian, uint16(proxyV2LenTCPv6))
		buf.Write(src.IP.To16())
		buf.Write(dst.IP.To16())
	}
	binary.Write(&buf, binary.BigEndian, uint16(src.Port))
	binary.Write(&buf, binary.BigEndian, uint16(dst.Port))
	_, err := w.Write(buf.Bytes())
	return err
}

// Parses trusted proxy CIDRs and bare IP addresses
func ParseTrustedProxies(entries []string) ([]netip.Prefix, error) {
	prefixes := make([]netip.Prefix, 0, len(entries))
	for _, raw := range entries {
		s := strings.TrimSpace(raw)
		if s == "" {
			return nil, fmt.Errorf("trusted proxy entry cannot be empty")
		}
		if strings.Contains(s, "/") {
			p, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", raw, err)
			}
			if p.Addr().Is4In6() && p.Bits() >= 96 {
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
			prefixes = append(prefixes, p.Masked())
			continue
		}
		addr, err := netip.ParseAddr(s)
		if err != nil || addr.Zone() != "" {
			return nil, fmt.Errorf("invalid trusted proxy IP %q", raw)
		}
		addr = addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return prefixes, nil
}

// Validates and normalizes trusted proxy IPs and CIDRs
func NormalizeTrustedProxies(entries []string) ([]string, error) {
	prefixes, err := ParseTrustedProxies(entries)
	if err != nil {
		return nil, err
	}
	if len(prefixes) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(prefixes))
	seen := make(map[netip.Prefix]bool, len(prefixes))
	for _, p := range prefixes {
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p.String())
	}
	return out, nil
}

// Extracts an unmapped peer IP from a network address
func peerAddr(a net.Addr) (netip.Addr, bool) {
	if tcp, ok := a.(*net.TCPAddr); ok {
		if addr, ok := netip.AddrFromSlice(tcp.IP); ok {
			return addr.Unmap(), true
		}
		return netip.Addr{}, false
	}
	if a == nil {
		return netip.Addr{}, false
	}
	host, _, err := net.SplitHostPort(a.String())
	if err != nil {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// Wraps an ingress listener to parse trusted PROXY headers
func WrapIngressListener(base net.Listener, trustedProxies []string) (net.Listener, error) {
	prefixes, err := ParseTrustedProxies(trustedProxies)
	if err != nil {
		return nil, err
	}
	if len(prefixes) == 0 {
		return nil, fmt.Errorf("at least one trusted proxy IP or CIDR is required when PROXY protocol is enabled")
	}

	connPolicyFunc := func(opts proxyproto.ConnPolicyOptions) (proxyproto.Policy, error) {
		addr, ok := peerAddr(opts.Upstream)
		if !ok {
			return proxyproto.REJECT, fmt.Errorf("%w: invalid upstream address", proxyproto.ErrInvalidUpstream)
		}
		for _, p := range prefixes {
			if p.Contains(addr) {
				return proxyproto.USE, nil
			}
		}
		return proxyproto.SKIP, nil
	}

	return &proxyproto.Listener{
		Listener:          base,
		ConnPolicy:        connPolicyFunc,
		ReadHeaderTimeout: handshakeTimeout,
	}, nil
}
