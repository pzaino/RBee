// Copyright 2023 Paolo Fabio Zaino
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package netpolicy implements RBee's shared bind-address policy for the
// current loopback-only service and the separately reviewed future private
// management path. It is not a runtime remote-enablement switch.
package netpolicy

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
)

const (
	ModeLocalToken = "local_token"
	ModeTLSToken   = "tls_token"
	ModeMTLS       = "mtls"
)

var broadcastIPv4 = netip.AddrFrom4([4]byte{255, 255, 255, 255})

// ValidateHost validates an intended bind host before any socket is opened.
// Loopback literals and "localhost" are accepted for loopback operation.
// Remote hosts must be explicit numeric RFC1918 IPv4 or IPv6 ULA addresses
// with allowRemote and TLS enabled.
func ValidateHost(mode string, allowRemote bool, host string, tlsEnabled bool) error {
	if err := validateMode(mode, allowRemote, tlsEnabled); err != nil {
		return err
	}
	if host == "" || strings.TrimSpace(host) != host {
		return fmt.Errorf("server.host %q is not a valid bind address", host)
	}
	var addr netip.Addr
	if strings.EqualFold(host, "localhost") {
		addr = netip.AddrFrom4([4]byte{127, 0, 0, 1})
	} else {
		parsed, err := netip.ParseAddr(host)
		if err != nil {
			return fmt.Errorf("server.host %q must be a loopback or explicit private numeric IP address", host)
		}
		if parsed.Zone() != "" {
			return fmt.Errorf("server.host %q must not include an IPv6 zone", host)
		}
		addr = parsed.Unmap()
	}
	return validateAddress(mode, allowRemote, addr, tlsEnabled, fmt.Sprintf("server.host %q", host))
}

// ValidateTCPAddr validates the actual address returned by a bound TCP
// listener. Callers must close the listener when this returns an error.
func ValidateTCPAddr(mode string, allowRemote bool, addr *net.TCPAddr, tlsEnabled bool) error {
	if err := validateMode(mode, allowRemote, tlsEnabled); err != nil {
		return err
	}
	if addr == nil || addr.IP == nil {
		return fmt.Errorf("listener address is not a usable TCP address")
	}
	if addr.Zone != "" {
		return fmt.Errorf("listener %s must not use an IPv6 zone", addr.String())
	}
	parsed, ok := netip.AddrFromSlice(addr.IP)
	if !ok {
		return fmt.Errorf("listener %s is not a usable TCP address", addr.String())
	}
	parsed = parsed.Unmap()
	return validateAddress(mode, allowRemote, parsed, tlsEnabled, "listener "+addr.String())
}

func validateMode(mode string, allowRemote, tlsEnabled bool) error {
	switch mode {
	case ModeLocalToken:
		if allowRemote {
			return fmt.Errorf("security.mode local_token cannot be combined with server.allow_remote")
		}
		if tlsEnabled {
			return fmt.Errorf("security.mode local_token requires plaintext HTTP")
		}
	case ModeTLSToken, ModeMTLS:
		if !tlsEnabled {
			return fmt.Errorf("security mode %s requires TLS", mode)
		}
	default:
		return fmt.Errorf("unsupported security mode %q", mode)
	}
	return nil
}

func validateAddress(mode string, allowRemote bool, addr netip.Addr, tlsEnabled bool, label string) error {
	if !addr.IsValid() {
		return fmt.Errorf("%s is not a usable address", label)
	}
	if addr.IsUnspecified() {
		return fmt.Errorf("%s must not be an unspecified or wildcard address", label)
	}
	if addr.IsMulticast() || addr.IsInterfaceLocalMulticast() {
		return fmt.Errorf("%s must not be a multicast address", label)
	}
	if addr == broadcastIPv4 {
		return fmt.Errorf("%s must not be a broadcast address", label)
	}
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return fmt.Errorf("%s must not be a link-local address", label)
	}
	if addr.IsLoopback() {
		if mode == ModeLocalToken && tlsEnabled {
			return fmt.Errorf("security.mode local_token requires plaintext HTTP")
		}
		return nil
	}
	if mode == ModeLocalToken {
		return fmt.Errorf("security.mode local_token requires a loopback bind, got %s", label)
	}
	if !addr.IsPrivate() {
		return fmt.Errorf("%s must be a loopback or private address", label)
	}
	if !allowRemote {
		return fmt.Errorf("%s is not loopback; server.allow_remote is required", label)
	}
	if !tlsEnabled {
		return fmt.Errorf("%s requires TLS", label)
	}
	return nil
}
