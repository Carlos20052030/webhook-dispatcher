package ssrf

import (
	"net"
	"os"
	"testing"
)

func TestValidateURL_ValidHTTPS(t *testing.T) {
	err := ValidateURL("https://example.com/webhook", DefaultConfig())
	if err != nil {
		t.Errorf("valid https URL should pass: %v", err)
	}
}

func TestValidateURL_ValidHTTPWithAllow(t *testing.T) {
	cfg := Config{AllowHTTP: true, AllowPrivateIPs: false}
	err := ValidateURL("http://example.com/webhook", cfg)
	if err != nil {
		t.Errorf("http URL should pass with AllowHTTP: %v", err)
	}
}

func TestValidateURL_HTTPBlockedInProd(t *testing.T) {
	err := ValidateURL("http://example.com/webhook", DefaultConfig())
	if err != ErrSchemeNotAllowed {
		t.Errorf("http URL should be blocked in production, got: %v", err)
	}
}

func TestValidateURL_InvalidScheme(t *testing.T) {
	err := ValidateURL("ftp://example.com/webhook", DefaultConfig())
	if err != ErrSchemeNotAllowed && err != ErrInvalidURL {
		t.Errorf("ftp URL should be blocked, got: %v", err)
	}
}

func TestValidateURL_EmptyURL(t *testing.T) {
	err := ValidateURL("", DefaultConfig())
	if err == nil {
		t.Error("empty URL should fail")
	}
}

func TestValidateURL_NoHost(t *testing.T) {
	err := ValidateURL("https://", DefaultConfig())
	if err == nil {
		t.Error("URL without host should fail")
	}
}

func TestValidateURL_LocalhostBlocked(t *testing.T) {
	testCases := []string{
		"https://localhost/webhook",
		"https://localhost:8080/webhook",
		"https://localhost./webhook",
	}
	for _, tc := range testCases {
		err := ValidateURL(tc, DefaultConfig())
		if err != ErrHostBlocked {
			t.Errorf("localhost URL %q should be blocked, got: %v", tc, err)
		}
	}
}

func TestValidateURL_DotLocalBlocked(t *testing.T) {
	testCases := []string{
		"https://myservice.local/webhook",
		"https://test.local/webhook",
		"https://local/webhook",
	}
	for _, tc := range testCases {
		err := ValidateURL(tc, DefaultConfig())
		if err != ErrHostBlocked {
			t.Errorf(".local URL %q should be blocked, got: %v", tc, err)
		}
	}
}

func TestValidateURL_DotInternalBlocked(t *testing.T) {
	testCases := []string{
		"https://myservice.internal/webhook",
		"https://test.internal/webhook",
		"https://internal/webhook",
	}
	for _, tc := range testCases {
		err := ValidateURL(tc, DefaultConfig())
		if err != ErrHostBlocked {
			t.Errorf(".internal URL %q should be blocked, got: %v", tc, err)
		}
	}
}

func TestValidateURL_MetadataHostnamesBlocked(t *testing.T) {
	testCases := []string{
		"https://metadata/webhook",
		"https://metadata.google.internal/webhook",
		"https://169.254.169.254/webhook",
		"https://instance.metadata.google.internal/webhook",
	}
	for _, tc := range testCases {
		err := ValidateURL(tc, DefaultConfig())
		if err != ErrHostBlocked && err != ErrIPBlocked {
			t.Errorf("metadata URL %q should be blocked, got: %v", tc, err)
		}
	}
}

func TestValidateURL_PrivateIPsBlocked(t *testing.T) {
	testCases := []string{
		"https://10.0.0.1/webhook",
		"https://172.16.0.1/webhook",
		"https://172.31.255.255/webhook",
		"https://192.168.1.1/webhook",
	}
	for _, tc := range testCases {
		err := ValidateURL(tc, DefaultConfig())
		if err != ErrIPBlocked {
			t.Errorf("private IP URL %q should be blocked, got: %v", tc, err)
		}
	}
}

func TestValidateURL_PrivateIPsAllowedInTest(t *testing.T) {
	cfg := TestConfig()
	err := ValidateURL("https://10.0.0.1/webhook", cfg)
	if err != nil {
		t.Errorf("private IP should be allowed in test config: %v", err)
	}
}

func TestValidateURL_LoopbackBlocked(t *testing.T) {
	err := ValidateURL("https://127.0.0.1/webhook", DefaultConfig())
	if err != ErrIPBlocked {
		t.Errorf("loopback IP should be blocked, got: %v", err)
	}
}

func TestValidateURL_IPv6LoopbackBlocked(t *testing.T) {
	err := ValidateURL("https://[::1]/webhook", DefaultConfig())
	if err != ErrIPBlocked {
		t.Errorf("IPv6 loopback should be blocked, got: %v", err)
	}
}

func TestValidateURL_LinkLocalBlocked(t *testing.T) {
	testCases := []string{
		"https://169.254.1.1/webhook",
		"https://[fe80::1]/webhook",
	}
	for _, tc := range testCases {
		err := ValidateURL(tc, DefaultConfig())
		if err != ErrIPBlocked {
			t.Errorf("link-local IP %q should be blocked, got: %v", tc, err)
		}
	}
}

func TestValidateURL_CGNATBlocked(t *testing.T) {
	testCases := []string{
		"https://100.64.0.1/webhook",
		"https://100.127.255.255/webhook",
	}
	for _, tc := range testCases {
		err := ValidateURL(tc, DefaultConfig())
		if err != ErrIPBlocked {
			t.Errorf("CGNAT IP %q should be blocked, got: %v", tc, err)
		}
	}
}

func TestValidateURL_IPv4MappedIPv6Blocked(t *testing.T) {
	// ::ffff:127.0.0.1 is IPv4-mapped IPv6 loopback
	err := ValidateURL("https://[::ffff:127.0.0.1]/webhook", DefaultConfig())
	if err != ErrIPBlocked {
		t.Errorf("IPv4-mapped IPv6 loopback should be blocked, got: %v", err)
	}
}

func TestValidateURL_UnspecifiedBlocked(t *testing.T) {
	testCases := []string{
		"https://0.0.0.0/webhook",
		"https://[::]/webhook",
	}
	for _, tc := range testCases {
		err := ValidateURL(tc, DefaultConfig())
		if err != ErrIPBlocked {
			t.Errorf("unspecified IP %q should be blocked, got: %v", tc, err)
		}
	}
}

func TestValidateURL_MulticastBlocked(t *testing.T) {
	testCases := []string{
		"https://224.0.0.1/webhook",
		"https://[ff02::1]/webhook",
	}
	for _, tc := range testCases {
		err := ValidateURL(tc, DefaultConfig())
		if err != ErrIPBlocked {
			t.Errorf("multicast IP %q should be blocked, got: %v", tc, err)
		}
	}
}

func TestValidateURL_ULAIPv6Blocked(t *testing.T) {
	err := ValidateURL("https://[fc00::1]/webhook", DefaultConfig())
	if err != ErrIPBlocked {
		t.Errorf("ULA IPv6 should be blocked, got: %v", err)
	}
}

func TestValidateURL_TestNetBlocked(t *testing.T) {
	testCases := []string{
		"https://192.0.2.1/webhook",
		"https://198.51.100.1/webhook",
		"https://203.0.113.1/webhook",
	}
	for _, tc := range testCases {
		err := ValidateURL(tc, DefaultConfig())
		if err != ErrIPBlocked {
			t.Errorf("TEST-NET IP %q should be blocked, got: %v", tc, err)
		}
	}
}

func TestValidateURL_DocumentationIPv6Blocked(t *testing.T) {
	err := ValidateURL("https://[2001:db8::1]/webhook", DefaultConfig())
	if err != ErrIPBlocked {
		t.Errorf("documentation IPv6 should be blocked, got: %v", err)
	}
}

func TestValidateURL_BenchmarkingBlocked(t *testing.T) {
	testCases := []string{
		"https://192.0.0.1/webhook",
		"https://198.18.0.1/webhook",
		"https://198.19.255.255/webhook",
	}
	for _, tc := range testCases {
		err := ValidateURL(tc, DefaultConfig())
		if err != ErrIPBlocked {
			t.Errorf("benchmarking IP %q should be blocked, got: %v", tc, err)
		}
	}
}

func TestValidateIP_DirectIPValidation(t *testing.T) {
	tests := []struct {
		name       string
		ip         net.IP
		allowPriv  bool
		wantErr    bool
	}{
		{"public IPv4", net.ParseIP("8.8.8.8"), false, false},
		{"public IPv6", net.ParseIP("2001:4860:4860::8888"), false, false},
		{"loopback IPv4", net.ParseIP("127.0.0.1"), false, true},
		{"loopback IPv6", net.ParseIP("::1"), false, true},
		{"private 10.x", net.ParseIP("10.0.0.1"), false, true},
		{"private 172.16-31", net.ParseIP("172.16.0.1"), false, true},
		{"private 192.168", net.ParseIP("192.168.1.1"), false, true},
		{"link-local IPv4", net.ParseIP("169.254.1.1"), false, true},
		{"link-local IPv6", net.ParseIP("fe80::1"), false, true},
		{"CGNAT", net.ParseIP("100.64.0.1"), false, true},
		{"unspecified IPv4", net.ParseIP("0.0.0.0"), false, true},
		{"unspecified IPv6", net.ParseIP("::"), false, true},
		{"multicast IPv4", net.ParseIP("224.0.0.1"), false, true},
		{"multicast IPv6", net.ParseIP("ff02::1"), false, true},
		{"ULA IPv6", net.ParseIP("fc00::1"), false, true},
		{"TEST-NET-1", net.ParseIP("192.0.2.1"), false, true},
		{"TEST-NET-2", net.ParseIP("198.51.100.1"), false, true},
		{"TEST-NET-3", net.ParseIP("203.0.113.1"), false, true},
		{"doc IPv6", net.ParseIP("2001:db8::1"), false, true},
		{"benchmarking 192.0.0", net.ParseIP("192.0.0.1"), false, true},
		{"benchmarking 198.18", net.ParseIP("198.18.0.1"), false, true},
		{"IPv4-mapped loopback", net.ParseIP("::ffff:127.0.0.1"), false, true},
		{"private allowed", net.ParseIP("10.0.0.1"), true, false},
		{"loopback allowed", net.ParseIP("127.0.0.1"), true, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateIP(tc.ip, tc.allowPriv)
			if tc.wantErr && err == nil {
				t.Errorf("expected error for %s", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("unexpected error for %s: %v", tc.name, err)
			}
		})
	}
}

func TestConfigFromEnv(t *testing.T) {
	// Save original env
	origHTTP := os.Getenv("WEBHOOK_ALLOW_HTTP")
	origPrivate := os.Getenv("WEBHOOK_ALLOW_PRIVATE_IPS")
	defer func() {
		if origHTTP != "" {
			os.Setenv("WEBHOOK_ALLOW_HTTP", origHTTP)
		} else {
			os.Unsetenv("WEBHOOK_ALLOW_HTTP")
		}
		if origPrivate != "" {
			os.Setenv("WEBHOOK_ALLOW_PRIVATE_IPS", origPrivate)
		} else {
			os.Unsetenv("WEBHOOK_ALLOW_PRIVATE_IPS")
		}
	}()

	// Test defaults
	os.Unsetenv("WEBHOOK_ALLOW_HTTP")
	os.Unsetenv("WEBHOOK_ALLOW_PRIVATE_IPS")
	cfg := ConfigFromEnv()
	if cfg.AllowHTTP || cfg.AllowPrivateIPs {
		t.Errorf("defaults should be false: %+v", cfg)
	}

	// Test with env vars
	os.Setenv("WEBHOOK_ALLOW_HTTP", "true")
	os.Setenv("WEBHOOK_ALLOW_PRIVATE_IPS", "true")
	cfg = ConfigFromEnv()
	if !cfg.AllowHTTP || !cfg.AllowPrivateIPs {
		t.Errorf("env vars should enable: %+v", cfg)
	}
}
