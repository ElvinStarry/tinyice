package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DatanoiseTV/tinyice/config"
	"github.com/DatanoiseTV/tinyice/logger"
)

func init() {
	logger.Init("error", false, "")
}

func TestIPWhitelist(t *testing.T) {
	s := &Server{Config: &config.Config{WhitelistedIPs: []string{"192.168.1.1"}}}
	if !s.isWhitelisted("192.168.1.1:1234") {
		t.Error("configured IP should be whitelisted")
	}
	if !s.isWhitelisted("127.0.0.1:1234") || !s.isWhitelisted("[::1]:1234") {
		t.Error("loopback addresses should be whitelisted")
	}
}

func TestManualIPBans(t *testing.T) {
	s := &Server{Config: &config.Config{
		BannedIPs:      []string{"203.0.113.8", "198.51.100.0/24"},
		WhitelistedIPs: []string{"198.51.100.9"},
	}}
	for _, tc := range []struct {
		ip     string
		banned bool
	}{
		{"203.0.113.8:1234", true},
		{"198.51.100.3:1234", true},
		{"198.51.100.9:1234", false},
		{"192.0.2.1:1234", false},
	} {
		if got := s.isBanned(tc.ip); got != tc.banned {
			t.Errorf("isBanned(%q) = %v, want %v", tc.ip, got, tc.banned)
		}
	}
}

func TestAuthenticationLockoutDoesNotDropTCPConnections(t *testing.T) {
	s := &Server{
		Config: &config.Config{TrustedProxies: []string{"192.0.2.1"}},
		authAttempts: map[string]*authAttempt{
			"127.0.0.1": {Count: 5, LockoutBy: time.Now().Add(time.Minute)},
		},
	}
	ln, err := s.listenWithReuse("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			conn.Close()
		}
		accepted <- err
	}()
	conn, err := net.DialTimeout("tcp4", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case err := <-accepted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("authentication lockout prevented the TCP connection")
	}
	if s.checkAuthLimit("127.0.0.1") == nil {
		t.Fatal("authentication lockout should remain in effect")
	}
}

// TestClientIPTrustedProxy pins the behaviour trusted_proxies promises:
// X-Forwarded-For is honoured only when the direct peer is a configured
// proxy, and the configured entry may be written in any equivalent form.
func TestClientIPTrustedProxy(t *testing.T) {
	s := &Server{Config: &config.Config{
		TrustedProxies: []string{"10.0.0.1", "192.168.5.0/24", "2001:db8::1"},
	}}

	req := func(remote string, headers map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = remote
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}

	cases := []struct {
		name    string
		remote  string
		headers map[string]string
		want    string
	}{
		{
			name:    "trusted proxy, single XFF entry",
			remote:  "10.0.0.1:54321",
			headers: map[string]string{"X-Forwarded-For": "203.0.113.7"},
			want:    "203.0.113.7",
		},
		{
			name:    "trusted proxy, XFF chain uses left-most",
			remote:  "10.0.0.1:54321",
			headers: map[string]string{"X-Forwarded-For": "203.0.113.7, 10.0.0.1"},
			want:    "203.0.113.7",
		},
		{
			name:    "trusted proxy, XFF entry carries a port",
			remote:  "10.0.0.1:54321",
			headers: map[string]string{"X-Forwarded-For": "203.0.113.7:9999"},
			want:    "203.0.113.7",
		},
		{
			name:    "trusted proxy, X-Real-IP fallback",
			remote:  "10.0.0.1:54321",
			headers: map[string]string{"X-Real-IP": "203.0.113.9"},
			want:    "203.0.113.9",
		},
		{
			name:    "trusted proxy via CIDR",
			remote:  "192.168.5.44:1",
			headers: map[string]string{"X-Forwarded-For": "203.0.113.7"},
			want:    "203.0.113.7",
		},
		{
			// A dual-stack listener reports an IPv4 proxy as an
			// IPv4-mapped IPv6 address; the config says "10.0.0.1".
			name:    "trusted proxy as IPv4-mapped IPv6",
			remote:  "[::ffff:10.0.0.1]:443",
			headers: map[string]string{"X-Forwarded-For": "203.0.113.7"},
			want:    "203.0.113.7",
		},
		{
			name:    "trusted IPv6 proxy written non-canonically",
			remote:  "[2001:0db8:0000::1]:443",
			headers: map[string]string{"X-Forwarded-For": "203.0.113.7"},
			want:    "203.0.113.7",
		},
		{
			name:    "untrusted peer cannot spoof XFF",
			remote:  "198.51.100.4:1234",
			headers: map[string]string{"X-Forwarded-For": "203.0.113.7"},
			want:    "198.51.100.4",
		},
		{
			name:   "no proxy headers falls back to peer",
			remote: "10.0.0.1:54321",
			want:   "10.0.0.1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := s.clientIP(req(tc.remote, tc.headers)); got != tc.want {
				t.Errorf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestClientIPNoTrustedProxies makes sure the default (empty) configuration
// never honours a client-supplied forwarding header.
func TestClientIPNoTrustedProxies(t *testing.T) {
	s := &Server{Config: &config.Config{}}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "198.51.100.4:1234"
	r.Header.Set("X-Forwarded-For", "203.0.113.7")
	r.Header.Set("X-Real-IP", "203.0.113.8")
	if got := s.clientIP(r); got != "198.51.100.4" {
		t.Errorf("clientIP = %q, want the peer address", got)
	}
}
