package oauth

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"time"
)

// AllowPrivateAddressesEnv lets Forge fetch a stored provider's addresses on
// loopback, private and link-local networks (oauth-providers.md §3,
// "Addresses"). Studio's bundled Forge sets it, so a local service can be
// added; it is off by default, as a hosted Forge runs.
const AllowPrivateAddressesEnv = "FORGE_OAUTH_ALLOW_PRIVATE_ADDRESSES"

// AllowPrivateAddressesFromEnv reports whether AllowPrivateAddressesEnv is on.
func AllowPrivateAddressesFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(AllowPrivateAddressesEnv))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ErrAddressRefused is a fetch of a stored provider's address that resolved
// to a loopback, private or link-local address while those are refused.
var ErrAddressRefused = errors.New("oauth: Forge does not connect to loopback, private or link-local addresses")

// errResponseTooLarge is a response from a stored provider's address over
// maxResponseBytes.
var errResponseTooLarge = errors.New("oauth: the response is too large")

// maxResponseBytes caps every response Forge reads from a stored provider's
// addresses: metadata, registration and tokens.
const maxResponseBytes = 1 << 20

// maxRedirects caps the redirects a fetch of a stored provider's address
// follows.
const maxRedirects = 5

// refusedPrefixes are the IPv4 and IPv6 ranges, beyond what netip
// classifies, that are not public unicast addresses.
var refusedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),     // this network, routed to the local host by some stacks
	netip.MustParsePrefix("100.64.0.0/10"), // shared address space (RFC 6598)
	netip.MustParsePrefix("192.0.0.0/24"),  // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"), // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),   // reserved, and the limited broadcast address
	netip.MustParsePrefix("fec0::/10"),     // deprecated site-local
}

// embeddingPrefixes are the IPv6 ranges that carry an IPv4 address, which
// is checked in place of the IPv6 one. The offset is the byte the IPv4
// address starts at.
var embeddingPrefixes = []struct {
	prefix netip.Prefix
	offset int
}{
	{netip.MustParsePrefix("64:ff9b::/96"), 12},   // NAT64 (RFC 6052)
	{netip.MustParsePrefix("64:ff9b:1::/48"), 12}, // local-use NAT64 (RFC 8215)
	{netip.MustParsePrefix("2002::/16"), 2},       // 6to4
	{netip.MustParsePrefix("::/96"), 12},          // IPv4-compatible (deprecated)
}

// teredo is 2001::/32, whose client address is the last four bytes
// inverted. A Teredo address is refused outright: it tunnels to a host the
// server can't see.
var teredo = netip.MustParsePrefix("2001::/32")

// refusedAddress reports whether ip is loopback, private, link-local or
// otherwise not a public unicast address, including an IPv4 address carried
// in an IPv6 one.
func refusedAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.Is6() {
		if teredo.Contains(ip) {
			return true
		}
		for _, embedding := range embeddingPrefixes {
			if !embedding.prefix.Contains(ip) {
				continue
			}
			b := ip.As16()
			v4 := netip.AddrFrom4([4]byte(b[embedding.offset : embedding.offset+4]))
			// :: and ::1 are in ::/96 and are refused as themselves.
			if ip.IsLoopback() || ip.IsUnspecified() {
				return true
			}
			return refusedAddress(v4)
		}
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, prefix := range refusedPrefixes {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

// newGuardedClient is the HTTP client for a stored provider's addresses. It
// fetches https only, follows a few https redirects, caps response bodies
// and, unless allowPrivate, refuses to connect to a refused address. The
// check runs on the address each connection is made to, after resolution,
// so a name that resolves elsewhere at fetch time (DNS rebinding) is caught.
//
// base supplies TLS settings (tests trust their own servers through it); nil
// is the default transport. A proxy would hide the address connected to, so
// none is used while addresses are checked.
func newGuardedClient(base *http.Transport, allowPrivate bool, timeout time.Duration) *http.Client {
	if base == nil {
		if dt, ok := http.DefaultTransport.(*http.Transport); ok {
			base = dt
		} else {
			base = &http.Transport{}
		}
	}
	t := base.Clone()
	if !allowPrivate {
		t.Proxy = nil
		dialer := &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
			Control: func(_, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					host = address
				}
				ip, err := netip.ParseAddr(host)
				if err != nil {
					return ErrAddressRefused
				}
				if refusedAddress(ip) {
					return ErrAddressRefused
				}
				return nil
			},
		}
		t.DialContext = dialer.DialContext
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: &guardedTransport{base: t},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("oauth: more than %d redirects", maxRedirects)
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("oauth: a redirect to %s is not https", req.URL.Scheme)
			}
			return nil
		},
	}
}

// guardedTransport refuses anything but https and caps response bodies.
type guardedTransport struct {
	base http.RoundTripper
}

func (t *guardedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("oauth: %s is not https", req.URL.Redacted())
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &cappedBody{rc: resp.Body, remaining: maxResponseBytes}
	return resp, nil
}

// cappedBody reads at most remaining bytes, and fails a body longer than that
// instead of truncating it.
type cappedBody struct {
	rc        io.ReadCloser
	remaining int64
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.rc.Read(probe[:])
		if n > 0 {
			return 0, errResponseTooLarge
		}
		if err == nil {
			err = io.EOF
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.rc.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func (b *cappedBody) Close() error { return b.rc.Close() }

// checkProviderAddress checks an address an admin typed for a stored
// provider: an absolute https URL with a host, no user info and no fragment,
// and, unless allowPrivate, not a refused IP address. A name is checked when
// it is fetched.
// refusedAddressError names the field whose address is refused, and is
// ErrAddressRefused.
type refusedAddressError struct{ field string }

func (e refusedAddressError) Error() string {
	return e.field + " is a loopback, private or link-local address, which this Forge does not connect to"
}

func (e refusedAddressError) Unwrap() error { return ErrAddressRefused }

func checkProviderAddress(field, raw string, allowPrivate bool) error {
	u, err := parseURL(raw)
	if err != nil {
		return fmt.Errorf("%s is not a valid URL", field)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("%s must start with https://", field)
	}
	if u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("%s must name a host", field)
	}
	if u.User != nil {
		return fmt.Errorf("%s must not contain a user name or password", field)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("%s must not contain a fragment", field)
	}
	if !allowPrivate {
		if ip, err := netip.ParseAddr(strings.Trim(u.Hostname(), "[]")); err == nil && refusedAddress(ip) {
			return refusedAddressError{field: field}
		}
	}
	return nil
}
