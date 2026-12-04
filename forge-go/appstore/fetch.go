package appstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/rustic-ai/forge/forge-go/app"
)

// AllowLocalEnv, set to 1, lets stores live on private and loopback
// addresses and be fetched over plain http: for stores on a company network,
// and for tests.
const AllowLocalEnv = "FORGE_APP_STORE_ALLOW_LOCAL"

const (
	// MaxImageBytes limits an icon fetched from a store.
	MaxImageBytes = 1 << 20

	catalogTimeout  = 10 * time.Second
	packageTimeout  = 2 * time.Minute
	imageTimeout    = 10 * time.Second
	catalogRedirect = 3
	packageRedirect = 5
)

var (
	// ErrBlockedAddress is returned for a store on a private, loopback or
	// otherwise non-public address.
	ErrBlockedAddress = errors.New("the address isn't a public internet address")
	// ErrNotHTTPS is returned for a URL that isn't https.
	ErrNotHTTPS = errors.New("only https URLs can be fetched")
	// ErrDigestMismatch is returned when a download doesn't match the
	// catalog's sha256 or size.
	ErrDigestMismatch = errors.New("the download doesn't match the catalog's sha256 and size")
)

// Client fetches catalogs, packages and images from stores. It refuses
// non-public addresses at connect time, after DNS resolution, so a name that
// resolves to a private address is refused too.
type Client struct {
	// AllowLocal permits private addresses and plain http.
	AllowLocal bool
	transport  http.RoundTripper
}

// NewClient returns a client configured from the environment.
func NewClient() *Client {
	allowLocal := strings.TrimSpace(os.Getenv(AllowLocalEnv)) == "1"
	return &Client{AllowLocal: allowLocal, transport: guardedTransport(allowLocal)}
}

// NewClientWithTransport returns a client that sends requests through rt,
// for tests. Address checks are then up to rt.
func NewClientWithTransport(rt http.RoundTripper, allowLocal bool) *Client {
	return &Client{AllowLocal: allowLocal, transport: rt}
}

func guardedTransport(allowLocal bool) http.RoundTripper {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			if allowLocal {
				return nil
			}
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil || BlockedIP(ip) {
				return fmt.Errorf("%s: %w", host, ErrBlockedAddress)
			}
			return nil
		},
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// A proxy would be the address checked instead of the store's, so stores
	// are always reached directly.
	transport.Proxy = nil
	transport.DialContext = dialer.DialContext
	return transport
}

var extraBlocked = []*net.IPNet{
	mustCIDR("0.0.0.0/8"),     // "this network"
	mustCIDR("100.64.0.0/10"), // carrier-grade NAT
	mustCIDR("192.0.0.0/24"),  // IETF protocol assignments
	mustCIDR("198.18.0.0/15"), // benchmarking
	mustCIDR("240.0.0.0/4"),   // reserved
	mustCIDR("64:ff9b::/96"),  // NAT64, which can reach private IPv4
}

func mustCIDR(value string) *net.IPNet {
	_, network, err := net.ParseCIDR(value)
	if err != nil {
		panic(err)
	}
	return network
}

// BlockedIP reports whether ip is not a public internet address.
func BlockedIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	for _, network := range extraBlocked {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// NormalizeStoreURL turns what a person typed (a store's site or its
// catalog) into the catalog URL: a URL that doesn't end in .json gets
// rustic-store.json appended.
func NormalizeStoreURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return "", fmt.Errorf("enter the store's https address, such as https://apps.example.com/")
	}
	if parsed.User != nil {
		return "", fmt.Errorf("a store address can't contain a user name or password")
	}
	parsed.Fragment = ""
	parsed.RawFragment = ""
	parsed.Host = strings.ToLower(parsed.Host)
	if !strings.HasSuffix(strings.ToLower(parsed.Path), ".json") {
		if !strings.HasSuffix(parsed.Path, "/") {
			parsed.Path += "/"
		}
		parsed.Path += CatalogFile
		parsed.RawPath = ""
	}
	return parsed.String(), nil
}

func (c *Client) checkScheme(u *url.URL) error {
	if u.Scheme == "https" || (c.AllowLocal && u.Scheme == "http") {
		return nil
	}
	return ErrNotHTTPS
}

func (c *Client) httpClient(timeout time.Duration, maxRedirects int, sameHost bool) *http.Client {
	return &http.Client{
		Transport: c.transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("too many redirects")
			}
			if err := c.checkScheme(req.URL); err != nil {
				return fmt.Errorf("redirect to %s: %w", req.URL.Redacted(), err)
			}
			if sameHost && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				return fmt.Errorf("redirect to another host (%s) refused", req.URL.Host)
			}
			return nil
		},
	}
}

func (c *Client) get(ctx context.Context, client *http.Client, rawURL string, header http.Header) (*http.Response, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	if err := c.checkScheme(parsed); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, err
	}
	for key, values := range header {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	return client.Do(req)
}

// CatalogResponse is the result of fetching a catalog.
type CatalogResponse struct {
	Data        []byte
	ETag        string
	NotModified bool
}

// FetchCatalog fetches a catalog. With etag set, a 304 answer returns
// NotModified.
func (c *Client) FetchCatalog(ctx context.Context, catalogURL, etag string) (*CatalogResponse, error) {
	header := http.Header{"Accept": {"application/json"}}
	if etag != "" {
		header.Set("If-None-Match", etag)
	}
	resp, err := c.get(ctx, c.httpClient(catalogTimeout, catalogRedirect, true), catalogURL, header)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotModified && etag != "" {
		return &CatalogResponse{ETag: etag, NotModified: true}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the store answered %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxCatalogBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxCatalogBytes {
		return nil, fmt.Errorf("the catalog is larger than %d MiB", MaxCatalogBytes>>20)
	}
	return &CatalogResponse{Data: data, ETag: resp.Header.Get("ETag")}, nil
}

// Download fetches a package and checks it against the catalog's size and
// sha256.
func (c *Client) Download(ctx context.Context, packageURL string, size int64, sha256Hex string) ([]byte, error) {
	if size <= 0 || size > app.MaxPackageBytes {
		return nil, fmt.Errorf("%w (the limit is %d MiB)", app.ErrPackageTooLarge, app.MaxPackageBytes>>20)
	}
	resp, err := c.get(ctx, c.httpClient(packageTimeout, packageRedirect, false), packageURL, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("downloading the package: the store answered %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, size+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != size || !strings.EqualFold(hex.EncodeToString(sum[:]), sha256Hex) {
		return nil, ErrDigestMismatch
	}
	return data, nil
}

// FetchImage fetches an icon. Only image types are accepted.
func (c *Client) FetchImage(ctx context.Context, imageURL string) ([]byte, string, error) {
	resp, err := c.get(ctx, c.httpClient(imageTimeout, packageRedirect, false), imageURL, http.Header{"Accept": {"image/*"}})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("the store answered %s", resp.Status)
	}
	contentType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(contentType, "image/") {
		return nil, "", fmt.Errorf("the icon isn't an image")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxImageBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > MaxImageBytes {
		return nil, "", fmt.Errorf("the icon is larger than %d MiB", MaxImageBytes>>20)
	}
	return data, contentType, nil
}

// Get fetches a URL of at most limit bytes (redirects to any https host, at
// most 5), for store exports: release listings and packages whose digest
// isn't known yet.
func (c *Client) Get(ctx context.Context, rawURL string, header http.Header, limit int64) ([]byte, error) {
	resp, err := c.get(ctx, c.httpClient(packageTimeout, packageRedirect, false), rawURL, header)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", resp.Request.URL.Host, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", resp.Request.URL.Redacted(), limit)
	}
	return data, nil
}
