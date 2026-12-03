package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rustic-ai/forge/forge-go/forgepath"
)

// OSV check settings.
const (
	// OSVCheckEnv set to "off" turns the vulnerability check off.
	OSVCheckEnv = "FORGE_APP_OSV_CHECK"
	// OSVURLEnv overrides the OSV API base URL (default https://api.osv.dev).
	OSVURLEnv = "FORGE_OSV_URL"
)

// Vulnerability check statuses.
const (
	VulnStatusOK          = "ok"          // checked, nothing known
	VulnStatusFound       = "found"       // checked, some known vulnerabilities
	VulnStatusUnavailable = "unavailable" // OSV couldn't be reached
	VulnStatusOff         = "off"         // turned off
)

// maxVulnDetails bounds how many advisories are fetched for details.
const maxVulnDetails = 50

// Vulnerability is one known advisory for a locked package.
type Vulnerability struct {
	ID       string `json:"id"`
	Package  string `json:"package"`
	Version  string `json:"version"`
	Severity string `json:"severity"` // critical, high, medium, low or unknown
	Summary  string `json:"summary,omitempty"`
	URL      string `json:"url"`
	// Aliases are other ids for the same issue (a CVE, a PYSEC id).
	Aliases []string `json:"aliases,omitempty"`
}

// VulnerabilityReport is the OSV check of a package's SBOM. It never blocks
// installation: it informs.
type VulnerabilityReport struct {
	Status    string          `json:"status"`
	Checked   int             `json:"checked"`
	Counts    map[string]int  `json:"counts"`
	Items     []Vulnerability `json:"items"`
	Truncated bool            `json:"truncated,omitempty"`
	Problem   string          `json:"problem,omitempty"`
	CheckedAt time.Time       `json:"checked_at,omitempty"`
}

// OSVClient queries osv.dev for known vulnerabilities.
type OSVClient struct {
	BaseURL  string
	Client   *http.Client
	CacheDir string
	TTL      time.Duration
	now      func() time.Time
}

// NewOSVClient returns a client for api.osv.dev (or FORGE_OSV_URL), with a 5
// second timeout per request and a day's cache in FORGE_HOME/osv-cache.
func NewOSVClient() *OSVClient {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv(OSVURLEnv)), "/")
	if base == "" {
		base = "https://api.osv.dev"
	}
	return &OSVClient{
		BaseURL:  base,
		Client:   &http.Client{Timeout: 5 * time.Second},
		CacheDir: forgepath.Resolve("osv-cache"),
		TTL:      24 * time.Hour,
	}
}

// OSVCheckEnabled reports whether FORGE_APP_OSV_CHECK allows the check.
func OSVCheckEnabled() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv(OSVCheckEnv)), "off")
}

func (c *OSVClient) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// Check looks up purls (pkg:pypi/name@version) on OSV.
func (c *OSVClient) Check(ctx context.Context, purls []string) *VulnerabilityReport {
	purls = uniqueSorted(purls)
	report := &VulnerabilityReport{Status: VulnStatusOK, Checked: len(purls), Counts: map[string]int{}, Items: []Vulnerability{}}
	if len(purls) == 0 {
		return report
	}
	cachePath := ""
	if c.CacheDir != "" {
		sum := sha256.Sum256([]byte(c.BaseURL + "\n" + strings.Join(purls, "\n")))
		cachePath = filepath.Join(c.CacheDir, hex.EncodeToString(sum[:16])+".json")
		if data, err := os.ReadFile(cachePath); err == nil {
			var cached VulnerabilityReport
			if json.Unmarshal(data, &cached) == nil && c.clock().Sub(cached.CheckedAt) < c.TTL {
				return &cached
			}
		}
	}

	found, err := c.queryBatch(ctx, purls)
	if err != nil {
		report.Status = VulnStatusUnavailable
		report.Problem = err.Error()
		return report
	}
	type hit struct{ id, purl string }
	var hits []hit
	for i, ids := range found {
		for _, id := range ids {
			hits = append(hits, hit{id, purls[i]})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].purl != hits[j].purl {
			return hits[i].purl < hits[j].purl
		}
		return hits[i].id < hits[j].id
	})
	if len(hits) > maxVulnDetails {
		hits = hits[:maxVulnDetails]
		report.Truncated = true
	}

	items := make([]Vulnerability, len(hits))
	var wg sync.WaitGroup
	limit := make(chan struct{}, 8)
	for i, h := range hits {
		name, version := purlNameVersion(h.purl)
		items[i] = Vulnerability{ID: h.id, Package: name, Version: version, Severity: "unknown", URL: "https://osv.dev/vulnerability/" + url.PathEscape(h.id)}
		wg.Add(1)
		go func(item *Vulnerability) {
			defer wg.Done()
			limit <- struct{}{}
			defer func() { <-limit }()
			if detail, err := c.vuln(ctx, item.ID); err == nil {
				item.Severity = detail.severity()
				item.Summary = detail.Summary
				item.Aliases = detail.Aliases
			}
		}(&items[i])
	}
	wg.Wait()

	items = mergeAliases(items)
	report.Items = items
	for _, item := range items {
		report.Counts[item.Severity]++
	}
	if len(items) > 0 {
		report.Status = VulnStatusFound
	}
	report.CheckedAt = c.clock()
	if cachePath != "" {
		if data, err := json.Marshal(report); err == nil && os.MkdirAll(c.CacheDir, 0o755) == nil {
			_ = os.WriteFile(cachePath, data, 0o644)
		}
	}
	return report
}

// queryBatch returns the vulnerability ids for each purl, in order.
func (c *OSVClient) queryBatch(ctx context.Context, purls []string) ([][]string, error) {
	type query struct {
		Package struct {
			PURL string `json:"purl"`
		} `json:"package"`
	}
	body := struct {
		Queries []query `json:"queries"`
	}{}
	for _, purl := range purls {
		var q query
		q.Package.PURL = purl
		body.Queries = append(body.Queries, q)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/querybatch", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	var out struct {
		Results []struct {
			Vulns []struct {
				ID string `json:"id"`
			} `json:"vulns"`
		} `json:"results"`
	}
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	if len(out.Results) != len(purls) {
		return nil, fmt.Errorf("OSV answered %d results for %d packages", len(out.Results), len(purls))
	}
	ids := make([][]string, len(purls))
	for i, result := range out.Results {
		for _, vuln := range result.Vulns {
			if vuln.ID != "" {
				ids[i] = append(ids[i], vuln.ID)
			}
		}
	}
	return ids, nil
}

type osvVuln struct {
	Summary  string   `json:"summary"`
	Aliases  []string `json:"aliases"`
	Severity []struct {
		Type  string `json:"type"`
		Score string `json:"score"`
	} `json:"severity"`
	DatabaseSpecific struct {
		Severity string `json:"severity"`
	} `json:"database_specific"`
}

// severity reads the advisory's severity: the database's own rating
// (GitHub's CRITICAL/HIGH/MODERATE/LOW), else a numeric CVSS score.
func (v *osvVuln) severity() string {
	switch strings.ToUpper(strings.TrimSpace(v.DatabaseSpecific.Severity)) {
	case "CRITICAL":
		return "critical"
	case "HIGH":
		return "high"
	case "MODERATE", "MEDIUM":
		return "medium"
	case "LOW":
		return "low"
	}
	for _, s := range v.Severity {
		var score float64
		if _, err := fmt.Sscanf(s.Score, "%g", &score); err == nil {
			switch {
			case score >= 9:
				return "critical"
			case score >= 7:
				return "high"
			case score >= 4:
				return "medium"
			case score > 0:
				return "low"
			}
		}
	}
	return "unknown"
}

func (c *OSVClient) vuln(ctx context.Context, id string) (*osvVuln, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v1/vulns/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	var out osvVuln
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *OSVClient) do(req *http.Request, out interface{}) error {
	resp, err := c.Client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("OSV %s: %s", req.URL.Path, resp.Status)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return errors.New("OSV answered something that isn't JSON")
	}
	return nil
}

// mergeAliases lists an issue once when OSV returns it under several ids
// (GitHub's GHSA and PyPI's PYSEC, say), keeping the entry with a known
// severity.
func mergeAliases(items []Vulnerability) []Vulnerability {
	rank := map[string]int{"critical": 5, "high": 4, "medium": 3, "low": 2, "unknown": 1}
	var out []Vulnerability
	for _, item := range items {
		merged := false
		for i := range out {
			if out[i].Package != item.Package || out[i].Version != item.Version || !sameIssue(out[i], item) {
				continue
			}
			keep, other := out[i], item
			if rank[item.Severity] > rank[keep.Severity] {
				keep, other = item, out[i]
			}
			keep.Aliases = uniqueSorted(append(append(append([]string{}, keep.Aliases...), other.Aliases...), other.ID))
			keep.Aliases = removeValue(keep.Aliases, keep.ID)
			if keep.Summary == "" {
				keep.Summary = other.Summary
			}
			out[i] = keep
			merged = true
			break
		}
		if !merged {
			out = append(out, item)
		}
	}
	return out
}

func sameIssue(a, b Vulnerability) bool {
	return contains(a.Aliases, b.ID) || contains(b.Aliases, a.ID) || overlaps(a.Aliases, b.Aliases)
}

func overlaps(a, b []string) bool {
	for _, value := range a {
		if contains(b, value) {
			return true
		}
	}
	return false
}

func removeValue(values []string, drop string) []string {
	out := values[:0]
	for _, value := range values {
		if value != drop {
			out = append(out, value)
		}
	}
	return out
}

// purlNameVersion splits pkg:pypi/name@version.
func purlNameVersion(purl string) (string, string) {
	rest := strings.TrimPrefix(purl, "pkg:pypi/")
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	name, version, _ := strings.Cut(rest, "@")
	if unescaped, err := url.PathUnescape(name); err == nil {
		name = unescaped
	}
	return name, version
}
