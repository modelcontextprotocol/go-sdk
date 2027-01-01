// Copyright 2025 The Go MCP SDK Authors. All rights reserved.
// Use of this source code is governed by the license
// that can be found in the LICENSE file.
package util

import (
	"net"
	"net/netip"
	"strings"
)

func IsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// If SplitHostPort fails, it might be just a host without a port.
		host = strings.Trim(addr, "[]")
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return ip.IsLoopback()
}

var (
	// cgnat is the RFC 6598 carrier-grade NAT range (100.64.0.0/10). netip's
	// IsPrivate does not report it, but it is shared ISP space that is not publicly
	// routable and could point at another tenant behind the same NAT.
	cgnat = netip.MustParsePrefix("100.64.0.0/10")
	// RFC 6052's well-known prefix embeds IPv4 in the last 32 bits.
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	// RFC 8215 local-use translation is not globally reachable and has an operator-defined mapping.
	nat64LocalUse = netip.MustParsePrefix("64:ff9b:1::/48")
)

// IsPrivateOrReserved reports whether ip belongs to a range that must not be
// reachable through a server-controlled URL, as a defense against SSRF: private
// (RFC 1918 / RFC 4193 ULA), link-local (including the 169.254.169.254 cloud
// metadata endpoint), carrier-grade NAT, multicast, and the unspecified address.
func IsPrivateOrReserved(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return true
	}
	unzonedIP := ip.WithZone("")
	if nat64LocalUse.Contains(unzonedIP) {
		return true
	}
	if nat64WellKnown.Contains(unzonedIP) {
		address := unzonedIP.As16()
		ip = netip.AddrFrom4([4]byte{address[12], address[13], address[14], address[15]})
		if ip.IsLoopback() {
			return true
		}
	}
	if ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() {
		return true
	}
	return cgnat.Contains(ip)
}
