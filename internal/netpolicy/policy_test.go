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

package netpolicy

import (
	"net"
	"testing"
)

func TestValidateHostPolicy(t *testing.T) {
	tests := []struct {
		name        string
		mode        string
		allowRemote bool
		host        string
		tlsEnabled  bool
		ok          bool
	}{
		{name: "local loopback ipv4", mode: ModeLocalToken, host: "127.0.0.1", ok: true},
		{name: "local loopback other", mode: ModeLocalToken, host: "127.0.0.2", ok: true},
		{name: "local loopback ipv6", mode: ModeLocalToken, host: "::1", ok: true},
		{name: "local localhost", mode: ModeLocalToken, host: "LOCALHOST", ok: true},
		{name: "local mapped loopback", mode: ModeLocalToken, host: "::ffff:127.0.0.1", ok: true},
		{name: "local with tls rejected", mode: ModeLocalToken, host: "127.0.0.1", tlsEnabled: true},
		{name: "local with allow remote rejected", mode: ModeLocalToken, allowRemote: true, host: "127.0.0.1"},
		{name: "tls loopback", mode: ModeTLSToken, host: "127.0.0.1", tlsEnabled: true, ok: true},
		{name: "mtls loopback", mode: ModeMTLS, host: "::1", tlsEnabled: true, ok: true},
		{name: "tls loopback without tls", mode: ModeTLSToken, host: "127.0.0.1"},
		{name: "unknown mode", mode: "bogus", host: "127.0.0.1", tlsEnabled: true},
		{name: "empty host", mode: ModeTLSToken, host: "", tlsEnabled: true},
		{name: "whitespace host", mode: ModeTLSToken, host: " 127.0.0.1", tlsEnabled: true},
		{name: "dns hostname", mode: ModeTLSToken, allowRemote: true, host: "vdi.example.com", tlsEnabled: true},
		{name: "wildcard ipv4", mode: ModeTLSToken, allowRemote: true, host: "0.0.0.0", tlsEnabled: true},
		{name: "wildcard ipv6", mode: ModeTLSToken, allowRemote: true, host: "::", tlsEnabled: true},
		{name: "broadcast", mode: ModeTLSToken, allowRemote: true, host: "255.255.255.255", tlsEnabled: true},
		{name: "multicast ipv4", mode: ModeTLSToken, allowRemote: true, host: "224.0.0.1", tlsEnabled: true},
		{name: "multicast ipv6", mode: ModeTLSToken, allowRemote: true, host: "ff02::1", tlsEnabled: true},
		{name: "link local ipv4", mode: ModeTLSToken, allowRemote: true, host: "169.254.1.1", tlsEnabled: true},
		{name: "link local ipv6", mode: ModeTLSToken, allowRemote: true, host: "fe80::1", tlsEnabled: true},
		{name: "link local zone", mode: ModeTLSToken, allowRemote: true, host: "fe80::1%eth0", tlsEnabled: true},
		{name: "public ipv4", mode: ModeTLSToken, allowRemote: true, host: "8.8.8.8", tlsEnabled: true},
		{name: "public ipv6", mode: ModeTLSToken, allowRemote: true, host: "2001:4860:4860::8888", tlsEnabled: true},
		{name: "documentation address", mode: ModeTLSToken, allowRemote: true, host: "192.0.2.10", tlsEnabled: true},
		{name: "mapped public", mode: ModeTLSToken, allowRemote: true, host: "::ffff:8.8.8.8", tlsEnabled: true},
		{name: "mapped link local", mode: ModeTLSToken, allowRemote: true, host: "::ffff:169.254.1.1", tlsEnabled: true},
		{name: "private ipv4", mode: ModeTLSToken, allowRemote: true, host: "10.0.0.1", tlsEnabled: true, ok: true},
		{name: "private ipv4 172", mode: ModeTLSToken, allowRemote: true, host: "172.31.255.254", tlsEnabled: true, ok: true},
		{name: "private ipv4 192", mode: ModeTLSToken, allowRemote: true, host: "192.168.1.10", tlsEnabled: true, ok: true},
		{name: "private mapped ipv4", mode: ModeTLSToken, allowRemote: true, host: "::ffff:10.0.0.1", tlsEnabled: true, ok: true},
		{name: "private ipv6 ula", mode: ModeMTLS, allowRemote: true, host: "fd00::1", tlsEnabled: true, ok: true},
		{name: "private ipv6 ula fc", mode: ModeMTLS, allowRemote: true, host: "fc00::1234", tlsEnabled: true, ok: true},
		{name: "private zone rejected", mode: ModeTLSToken, allowRemote: true, host: "fd00::1%eth0", tlsEnabled: true},
		{name: "private without allow remote", mode: ModeTLSToken, host: "10.0.0.1", tlsEnabled: true},
		{name: "private without tls", mode: ModeTLSToken, allowRemote: true, host: "10.0.0.1"},
		{name: "private local token", mode: ModeLocalToken, host: "10.0.0.1"},
		{name: "private mtls", mode: ModeMTLS, allowRemote: true, host: "fd00::1", tlsEnabled: true, ok: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateHost(tt.mode, tt.allowRemote, tt.host, tt.tlsEnabled)
			if tt.ok && err != nil {
				t.Fatalf("ValidateHost: %v", err)
			}
			if !tt.ok && err == nil {
				t.Fatal("ValidateHost unexpectedly succeeded")
			}
		})
	}
}

func TestValidateTCPAddrPolicy(t *testing.T) {
	tests := []struct {
		name        string
		mode        string
		allowRemote bool
		addr        *net.TCPAddr
		tlsEnabled  bool
		ok          bool
	}{
		{name: "loopback", mode: ModeLocalToken, addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1}, ok: true},
		{name: "ipv6 loopback", mode: ModeTLSToken, addr: &net.TCPAddr{IP: net.ParseIP("::1"), Port: 1}, tlsEnabled: true, ok: true},
		{name: "mapped loopback", mode: ModeTLSToken, addr: &net.TCPAddr{IP: net.ParseIP("::ffff:127.0.0.1"), Port: 1}, tlsEnabled: true, ok: true},
		{name: "private ipv4", mode: ModeTLSToken, allowRemote: true, addr: &net.TCPAddr{IP: net.ParseIP("10.1.2.3"), Port: 1}, tlsEnabled: true, ok: true},
		{name: "mapped private", mode: ModeMTLS, allowRemote: true, addr: &net.TCPAddr{IP: net.ParseIP("::ffff:192.168.1.2"), Port: 1}, tlsEnabled: true, ok: true},
		{name: "private ipv6 ula", mode: ModeMTLS, allowRemote: true, addr: &net.TCPAddr{IP: net.ParseIP("fd12::34"), Port: 1}, tlsEnabled: true, ok: true},
		{name: "wildcard", mode: ModeTLSToken, allowRemote: true, addr: &net.TCPAddr{IP: net.ParseIP("0.0.0.0"), Port: 1}, tlsEnabled: true},
		{name: "wildcard ipv6", mode: ModeMTLS, allowRemote: true, addr: &net.TCPAddr{IP: net.ParseIP("::"), Port: 1}, tlsEnabled: true},
		{name: "public", mode: ModeTLSToken, allowRemote: true, addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1}, tlsEnabled: true},
		{name: "multicast", mode: ModeTLSToken, allowRemote: true, addr: &net.TCPAddr{IP: net.ParseIP("224.0.0.1"), Port: 1}, tlsEnabled: true},
		{name: "broadcast", mode: ModeTLSToken, allowRemote: true, addr: &net.TCPAddr{IP: net.ParseIP("255.255.255.255"), Port: 1}, tlsEnabled: true},
		{name: "link local", mode: ModeTLSToken, allowRemote: true, addr: &net.TCPAddr{IP: net.ParseIP("169.254.1.1"), Port: 1}, tlsEnabled: true},
		{name: "zone", mode: ModeTLSToken, allowRemote: true, addr: &net.TCPAddr{IP: net.ParseIP("fd00::1"), Zone: "eth0", Port: 1}, tlsEnabled: true},
		{name: "private without remote", mode: ModeMTLS, addr: &net.TCPAddr{IP: net.ParseIP("10.1.2.3"), Port: 1}, tlsEnabled: true},
		{name: "private without tls", mode: ModeTLSToken, allowRemote: true, addr: &net.TCPAddr{IP: net.ParseIP("10.1.2.3"), Port: 1}},
		{name: "local token with tls", mode: ModeLocalToken, addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1}, tlsEnabled: true},
		{name: "unknown mode", mode: "bogus", addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1}, tlsEnabled: true},
		{name: "nil addr", mode: ModeTLSToken, addr: nil, tlsEnabled: true},
		{name: "nil ip", mode: ModeTLSToken, addr: &net.TCPAddr{Port: 1}, tlsEnabled: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateTCPAddr(tt.mode, tt.allowRemote, tt.addr, tt.tlsEnabled)
			if tt.ok && err != nil {
				t.Fatalf("ValidateTCPAddr: %v", err)
			}
			if !tt.ok && err == nil {
				t.Fatal("ValidateTCPAddr unexpectedly succeeded")
			}
		})
	}
}
