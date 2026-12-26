package runner

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// Policy limits what jobs may do. Someone who can create jobs could
// otherwise make the scheduler call internal services for them.
type Policy struct {
	// AllowShell lets shell jobs run. Without it their runs fail, also those
	// of jobs saved while it was on.
	AllowShell bool
	// BlockPrivate also refuses loopback and private networks (10/8,
	// 172.16/12, 192.168/16, fc00::/7). Link-local addresses, which include
	// cloud metadata services (169.254.169.254), are always refused.
	BlockPrivate bool
	// AllowedHosts, when not empty, is the only hosts jobs may call:
	// "api.example.com", or ".example.com" for it and every subdomain.
	AllowedHosts []string
}

var policy Policy

// client is used for every HTTP job. Its dialer checks the address it
// really connects to, after DNS, so a name that resolves to a blocked
// address (or a redirect to one) is refused too.
var client = &http.Client{
	Transport: &http.Transport{
		Proxy: nil, // a proxy would hide the real address from the check
		DialContext: (&net.Dialer{
			Timeout: 10 * time.Second,
			Control: func(network, address string, _ syscall.RawConn) error {
				return checkAddress(address)
			},
		}).DialContext,
		// Only the first 4 KB is kept, so gzip gains little, and an answer
		// wrongly labeled as gzip would make finished work look failed.
		DisableCompression:  true,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("stopped after 5 redirects")
		}
		return CheckURL(req.URL)
	},
}

// SetPolicy sets the policy. Call it once at startup, before jobs run.
func SetPolicy(p Policy) {
	policy = p
	// Open connections were checked under the old policy.
	client.CloseIdleConnections()
}

// ErrBlocked is returned for a target the policy does not allow.
var ErrBlocked = errors.New("target not allowed")

// CheckURL checks a URL's host against AllowedHosts, and its address if
// it is an IP. Names are checked again, after DNS, when connecting.
func CheckURL(u *url.URL) error {
	host := u.Hostname()
	if len(policy.AllowedHosts) > 0 && !hostAllowed(host) {
		return fmt.Errorf("%w: %s is not in ALLOWED_TARGET_HOSTS", ErrBlocked, host)
	}
	if ip := net.ParseIP(host); ip != nil {
		return checkIP(ip)
	}
	return nil
}

func hostAllowed(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, a := range policy.AllowedHosts {
		a = strings.ToLower(strings.TrimSpace(a))
		if host == a || (strings.HasPrefix(a, ".") && (strings.HasSuffix(host, a) || host == a[1:])) {
			return true
		}
	}
	return false
}

func checkAddress(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("%w: %s is not an IP address", ErrBlocked, host)
	}
	return checkIP(ip)
}

func checkIP(ip net.IP) error {
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return fmt.Errorf("%w: %s is a link-local, multicast or unspecified address (cloud metadata lives there)", ErrBlocked, ip)
	}
	if policy.BlockPrivate && (ip.IsLoopback() || ip.IsPrivate()) {
		return fmt.Errorf("%w: %s is a loopback or private address (BLOCK_PRIVATE_TARGETS=true)", ErrBlocked, ip)
	}
	return nil
}
