/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package netguard provides the SSRF-guarded net.Dialer shared by outbound
// notification channels, inbound chat platform clients, and JWKS verifiers.
package netguard

import (
	"errors"
	"net"
	"net/netip"
	"syscall"
	"time"
)

// ErrBlockedAddress means a destination resolves to an address a caller may
// not reach by default (the SSRF guard).
var ErrBlockedAddress = errors.New("the destination is an internal address; set allowPrivateAddresses on the channel to allow it")

// Blocked reports whether ip is an address a channel may not reach by default:
// loopback, link-local (which holds the cloud metadata endpoints), private,
// unspecified, multicast, carrier-grade NAT, and the IPv6 forms of them.
func Blocked(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() ||
		ip.IsPrivate() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() {
		return true
	}
	return netip.MustParsePrefix("100.64.0.0/10").Contains(ip) || // carrier-grade NAT
		netip.MustParsePrefix("192.0.0.0/24").Contains(ip) ||
		netip.MustParsePrefix("198.18.0.0/15").Contains(ip) ||
		netip.MustParsePrefix("240.0.0.0/4").Contains(ip)
}

// GuardedDialer is a dialer that refuses, at connect time and after DNS, an
// address a destination may not reach unless allowPrivate is set: loopback,
// link-local (cloud metadata), private and other internal addresses.
func GuardedDialer(allowPrivate bool, timeout time.Duration) *net.Dialer {
	d := &net.Dialer{Timeout: timeout}
	if !allowPrivate {
		d.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return ErrBlockedAddress
			}
			ip, err := netip.ParseAddr(host)
			if err != nil || Blocked(ip) {
				return ErrBlockedAddress
			}
			return nil
		}
	}
	return d
}
