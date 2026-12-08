package ssrf

import (
	"errors"
	"net"
	"net/url"
	"os"
	"strings"
)

// ErrInvalidURL is returned when the URL is malformed.
var ErrInvalidURL = errors.New("url is not a valid URL")

// ErrSchemeNotAllowed is returned when the URL scheme is not allowed.
var ErrSchemeNotAllowed = errors.New("url must use https")

// ErrHostBlocked is returned when the hostname is blocked.
var ErrHostBlocked = errors.New("url host is blocked")

// ErrIPBlocked is returned when the resolved IP is blocked.
var ErrIPBlocked = errors.New("url resolves to a blocked IP address")

// Config holds SSRF validation configuration.
type Config struct {
	// AllowHTTP allows http:// scheme (for dev/test environments).
	AllowHTTP bool
	// AllowPrivateIPs allows private/internal IPs (for testing only).
	AllowPrivateIPs bool
}

// DefaultConfig returns a production-safe configuration.
func DefaultConfig() Config {
	return Config{
		AllowHTTP:       false,
		AllowPrivateIPs: false,
	}
}

// TestConfig returns a configuration suitable for testing.
func TestConfig() Config {
	return Config{
		AllowHTTP:       true,
		AllowPrivateIPs: true,
	}
}

// ConfigFromEnv returns configuration based on environment variables.
// WEBHOOK_ALLOW_HTTP=true allows http:// scheme.
// WEBHOOK_ALLOW_PRIVATE_IPS=true allows private/internal IPs.
func ConfigFromEnv() Config {
	return Config{
		AllowHTTP:       os.Getenv("WEBHOOK_ALLOW_HTTP") == "true",
		AllowPrivateIPs: os.Getenv("WEBHOOK_ALLOW_PRIVATE_IPS") == "true",
	}
}

// ValidateURL validates a webhook URL at registration time.
// It checks scheme, hostname patterns, and resolves the hostname to validate IPs.
func ValidateURL(rawURL string, cfg Config) error {
	if rawURL == "" {
		return errors.New("url is required")
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return ErrInvalidURL
	}

	// Validate scheme
	if u.Scheme != "https" {
		if !(cfg.AllowHTTP && u.Scheme == "http") {
			return ErrSchemeNotAllowed
		}
	}

	// Validate host
	host := u.Hostname()
	if host == "" {
		return errors.New("url must have a host")
	}

	// Block localhost and local/internal hostnames
	if isBlockedHostname(host) {
		return ErrHostBlocked
	}

	// Resolve and validate IPs
	ips, err := net.LookupIP(host)
	if err != nil {
		// If we can't resolve, we can't validate - but we should still allow
		// the registration since DNS might not be available at registration time.
		// The delivery-time validation will catch it.
		return nil
	}

	for _, ip := range ips {
		if isBlockedIP(ip, cfg.AllowPrivateIPs) {
			return ErrIPBlocked
		}
	}

	return nil
}

// isBlockedHostname checks if a hostname matches blocked patterns.
func isBlockedHostname(host string) bool {
	host = strings.ToLower(host)

	// Block localhost variants
	if host == "localhost" || host == "localhost." {
		return true
	}

	// Block *.local (mDNS)
	if strings.HasSuffix(host, ".local") || host == "local" {
		return true
	}

	// Block *.internal (common internal DNS suffix)
	if strings.HasSuffix(host, ".internal") || host == "internal" {
		return true
	}

	// Block metadata service hostnames
	if host == "metadata" || host == "metadata.google.internal" ||
		host == "169.254.169.254" ||
		strings.HasSuffix(host, ".metadata.google.internal") {
		return true
	}

	return false
}

// isBlockedIP checks if an IP address is in a blocked range.
func isBlockedIP(ip net.IP, allowPrivate bool) bool {
	if allowPrivate {
		return false
	}

	// Handle IPv4-mapped IPv6 addresses (::ffff:192.168.1.1)
	if ip.To4() != nil {
		ip = ip.To4()
	}

	// Loopback: 127.0.0.0/8, ::1
	if ip.IsLoopback() {
		return true
	}

	// Unspecified: 0.0.0.0, ::
	if ip.IsUnspecified() {
		return true
	}

	// Link-local: 169.254.0.0/16 (IPv4), fe80::/10 (IPv6)
	if ip.IsLinkLocalUnicast() {
		return true
	}

	// Link-local multicast: 224.0.0.0/24 (IPv4), ff02::/16 (IPv6)
	if ip.IsLinkLocalMulticast() {
		return true
	}

	// Multicast
	if ip.IsMulticast() {
		return true
	}

	// Private ranges (RFC 1918)
	// 10.0.0.0/8
	// 172.16.0.0/12
	// 192.168.0.0/16
	if isPrivateIPv4(ip) {
		return true
	}

	// Private IPv6 (ULA): fc00::/7
	if isULAIPv6(ip) {
		return true
	}

	// CGNAT: 100.64.0.0/10
	if isCGNATIPv4(ip) {
		return true
	}

	// Documentation/Testing: 192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24 (TEST-NET)
	// These are not routable on the public internet
	if isTestNetIPv4(ip) {
		return true
	}

	// IPv6 documentation: 2001:db8::/32
	if isDocumentationIPv6(ip) {
		return true
	}

	// Benchmarking: 192.0.0.0/24, 198.18.0.0/15
	if isBenchmarkingIPv4(ip) {
		return true
	}

	return false
}

// isPrivateIPv4 checks for RFC 1918 private IPv4 ranges.
func isPrivateIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	// 10.0.0.0/8
	if ip4[0] == 10 {
		return true
	}
	// 172.16.0.0/12
	if ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31 {
		return true
	}
	// 192.168.0.0/16
	if ip4[0] == 192 && ip4[1] == 168 {
		return true
	}
	return false
}

// isULAIPv6 checks for IPv6 Unique Local Addresses (fc00::/7).
func isULAIPv6(ip net.IP) bool {
	if len(ip) != 16 {
		return false
	}
	// fc00::/7 = first 7 bits are 1111110
	return (ip[0] & 0xfe) == 0xfc
}

// isCGNATIPv4 checks for CGNAT range 100.64.0.0/10.
func isCGNATIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	// 100.64.0.0/10 = 100.64.0.0 - 100.127.255.255
	return ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}

// isTestNetIPv4 checks for TEST-NET ranges (RFC 5737).
func isTestNetIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	// 192.0.2.0/24
	if ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 2 {
		return true
	}
	// 198.51.100.0/24
	if ip4[0] == 198 && ip4[1] == 51 && ip4[2] == 100 {
		return true
	}
	// 203.0.113.0/24
	if ip4[0] == 203 && ip4[1] == 0 && ip4[2] == 113 {
		return true
	}
	return false
}

// isDocumentationIPv6 checks for IPv6 documentation prefix 2001:db8::/32.
func isDocumentationIPv6(ip net.IP) bool {
	if len(ip) != 16 {
		return false
	}
	// 2001:0db8::/32
	return ip[0] == 0x20 && ip[1] == 0x01 && ip[2] == 0x0d && ip[3] == 0xb8
}

// isBenchmarkingIPv4 checks for benchmarking ranges.
func isBenchmarkingIPv4(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	// 192.0.0.0/24
	if ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 0 {
		return true
	}
	// 198.18.0.0/15
	if ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19) {
		return true
	}
	return false
}

// ValidateIP validates a single IP address against blocked ranges.
// This is used at delivery time for each resolved IP.
func ValidateIP(ip net.IP, allowPrivate bool) error {
	if isBlockedIP(ip, allowPrivate) {
		return ErrIPBlocked
	}
	return nil
}
