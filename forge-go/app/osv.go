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
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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

const (
	// maxVulnDetails bounds how many advisories are fetched for details.
	maxVulnDetails = 50
	// maxBatchQueries is OSV's limit on queries in one querybatch request.
	maxBatchQueries = 1000
	// maxResultPages bounds how many pages are followed for one package.
	maxResultPages = 10
	// defaultCheckDeadline bounds a whole Check, all requests included.
	defaultCheckDeadline = 15 * time.Second
	// defaultUnavailableTTL is how long an "unavailable" result is reused,
	// so offline inspects don't wait on OSV every time.
	defaultUnavailableTTL = 10 * time.Minute
)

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
	// DetailsMissing is set when the advisory's details couldn't be
	// fetched: Severity is then "unknown" and Summary empty.
	DetailsMissing bool `json:"details_missing,omitempty"`
}

// VulnerabilityReport is the OSV check of a package's SBOM. It never blocks
// installation: it informs.
type VulnerabilityReport struct {
	Status  string `json:"status"`
	Checked int    `json:"checked"`
	// Total is the number of advisories found, after merging aliases where
	// the details allow it. It can exceed len(Items) when Truncated.
	Total int `json:"total"`
	// Counts are by severity over all Total advisories; those without
	// details count as "unknown".
	Counts    map[string]int  `json:"counts"`
	Items     []Vulnerability `json:"items"`
	Truncated bool            `json:"truncated,omitempty"`
	// Incomplete is set when some advisories' details couldn't be fetched
	// (see Vulnerability.DetailsMissing). Such reports aren't cached.
	Incomplete bool       `json:"incomplete,omitempty"`
	Problem    string     `json:"problem,omitempty"`
	CheckedAt  *time.Time `json:"checked_at,omitempty"`
}

// OSVClient queries osv.dev for known vulnerabilities.
type OSVClient struct {
	BaseURL  string
	Client   *http.Client
	CacheDir string
	TTL      time.Duration
	// UnavailableTTL is how long an "unavailable" result is cached
	// (default 10 minutes).
	UnavailableTTL time.Duration
	// Deadline bounds a whole Check (default 15 seconds).
	Deadline time.Duration
	// Disabled makes Check return an "off" report without any request.
	Disabled bool
	now      func() time.Time
}

// NewOSVClient returns a client for api.osv.dev (or FORGE_OSV_URL), with a 5
// second timeout per request, 15 seconds per Check, and a day's cache in
// FORGE_HOME/osv-cache.
func NewOSVClient() *OSVClient {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv(OSVURLEnv)), "/")
	if base == "" {
		base = "https://api.osv.dev"
	}
	return &OSVClient{
		BaseURL:        base,
		Client:         &http.Client{Timeout: 5 * time.Second},
		CacheDir:       forgepath.Resolve("osv-cache"),
		TTL:            24 * time.Hour,
		UnavailableTTL: defaultUnavailableTTL,
		Deadline:       defaultCheckDeadline,
	}
}

// OSVCheckEnabled reports whether FORGE_APP_OSV_CHECK allows the check.
func OSVCheckEnabled() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv(OSVCheckEnv)), "off")
}

type skipOSVKey struct{}

// WithoutOSVCheck returns a context under which Check returns an "off"
// report without any request. Use it where a vulnerability report isn't
// wanted, such as installing a package already inspected.
func WithoutOSVCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipOSVKey{}, true)
}

// OSVCheckSkipped reports whether ctx came from WithoutOSVCheck.
func OSVCheckSkipped(ctx context.Context) bool {
	skip, _ := ctx.Value(skipOSVKey{}).(bool)
	return skip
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
	if c.Disabled || OSVCheckSkipped(ctx) {
		report.Status = VulnStatusOff
		return report
	}
	if len(purls) == 0 {
		return report
	}
	cachePath := ""
	if c.CacheDir != "" {
		sum := sha256.Sum256([]byte(c.BaseURL + "\n" + strings.Join(purls, "\n")))
		cachePath = filepath.Join(c.CacheDir, hex.EncodeToString(sum[:16])+".json")
		if cached := c.readCache(cachePath); cached != nil {
			return cached
		}
	}

	parent := ctx
	deadline := c.Deadline
	if deadline <= 0 {
		deadline = defaultCheckDeadline
	}
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()

	found, err := c.queryBatch(ctx, purls)
	if err != nil {
		report.Status = VulnStatusUnavailable
		report.Problem = err.Error()
		// The caller giving up says nothing about OSV: don't remember it.
		if parent.Err() == nil {
			c.writeCache(cachePath, report)
		}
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
	var rest []hit
	if len(hits) > maxVulnDetails {
		hits, rest = hits[:maxVulnDetails], hits[maxVulnDetails:]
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
			detail, err := c.vuln(ctx, item.ID)
			if err != nil {
				item.DetailsMissing = true
				return
			}
			item.Severity = detail.severity()
			item.Summary = detail.Summary
			item.Aliases = removeValue(uniqueSorted(detail.Aliases), item.ID)
		}(&items[i])
	}
	wg.Wait()

	for _, item := range items {
		if item.DetailsMissing {
			report.Incomplete = true
		}
	}
	items = mergeAliases(items)
	report.Items = items
	for _, item := range items {
		report.Counts[item.Severity]++
	}
	report.Total = len(items)
	// Advisories past the cap have no details; skip those the listed ones
	// name as aliases, and count the rest as unknown.
	for _, h := range rest {
		name, version := purlNameVersion(h.purl)
		if knownAlias(items, name, version, h.id) {
			continue
		}
		report.Total++
		report.Counts["unknown"]++
	}
	if report.Total > 0 {
		report.Status = VulnStatusFound
	}
	now := c.clock()
	report.CheckedAt = &now
	if !report.Incomplete && parent.Err() == nil {
		c.writeCache(cachePath, report)
	}
	return report
}

func knownAlias(items []Vulnerability, name, version, id string) bool {
	for _, item := range items {
		if item.Package == name && item.Version == version && (item.ID == id || contains(item.Aliases, id)) {
			return true
		}
	}
	return false
}

func (c *OSVClient) readCache(path string) *VulnerabilityReport {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cached VulnerabilityReport
	if json.Unmarshal(data, &cached) != nil || cached.CheckedAt == nil {
		return nil
	}
	ttl := c.TTL
	if cached.Status == VulnStatusUnavailable {
		ttl = c.UnavailableTTL
		if ttl <= 0 {
			ttl = defaultUnavailableTTL
		}
	}
	age := c.clock().Sub(*cached.CheckedAt)
	if age < 0 || age >= ttl {
		return nil
	}
	if cached.Counts == nil {
		cached.Counts = map[string]int{}
	}
	if cached.Items == nil {
		cached.Items = []Vulnerability{}
	}
	return &cached
}

func (c *OSVClient) writeCache(path string, report *VulnerabilityReport) {
	if path == "" {
		return
	}
	if report.CheckedAt == nil {
		now := c.clock()
		report.CheckedAt = &now
	}
	data, err := json.Marshal(report)
	if err != nil || os.MkdirAll(c.CacheDir, 0o755) != nil {
		return
	}
	tmp, err := os.CreateTemp(c.CacheDir, ".osv-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name())
	}
}

type osvQuery struct {
	Package struct {
		PURL string `json:"purl"`
	} `json:"package"`
	PageToken string `json:"page_token,omitempty"`
}

// queryBatch returns the vulnerability ids for each purl, in order. It sends
// at most maxBatchQueries per request and follows each result's
// next_page_token up to maxResultPages pages.
func (c *OSVClient) queryBatch(ctx context.Context, purls []string) ([][]string, error) {
	ids := make([][]string, len(purls))
	pending := make([]int, len(purls)) // indexes into purls still to query
	tokens := make([]string, len(purls))
	for i := range purls {
		pending[i] = i
	}
	for page := 0; len(pending) > 0 && page < maxResultPages; page++ {
		var next []int
		for start := 0; start < len(pending); start += maxBatchQueries {
			chunk := pending[start:min(start+maxBatchQueries, len(pending))]
			queries := make([]osvQuery, len(chunk))
			for j, index := range chunk {
				queries[j].Package.PURL = purls[index]
				queries[j].PageToken = tokens[index]
			}
			results, err := c.postBatch(ctx, queries)
			if err != nil {
				return nil, err
			}
			for j, result := range results {
				index := chunk[j]
				for _, vuln := range result.Vulns {
					if vuln.ID != "" && !contains(ids[index], vuln.ID) {
						ids[index] = append(ids[index], vuln.ID)
					}
				}
				tokens[index] = result.NextPageToken
				if result.NextPageToken != "" {
					next = append(next, index)
				}
			}
		}
		pending = next
	}
	return ids, nil
}

type osvBatchResult struct {
	Vulns []struct {
		ID string `json:"id"`
	} `json:"vulns"`
	NextPageToken string `json:"next_page_token"`
}

func (c *OSVClient) postBatch(ctx context.Context, queries []osvQuery) ([]osvBatchResult, error) {
	payload, err := json.Marshal(struct {
		Queries []osvQuery `json:"queries"`
	}{queries})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/querybatch", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	var out struct {
		Results []osvBatchResult `json:"results"`
	}
	if err := c.do(req, &out); err != nil {
		return nil, err
	}
	if len(out.Results) != len(queries) {
		return nil, fmt.Errorf("OSV answered %d results for %d packages", len(out.Results), len(queries))
	}
	return out.Results, nil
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
// (GitHub's CRITICAL/HIGH/MODERATE/LOW), else a CVSS score. CVSS v3 is
// preferred, then v2, then a plain number, then an approximation of v4.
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
	best, bestRank := 0.0, 0
	for _, s := range v.Severity {
		score, rank, ok := cvssScore(s.Type, s.Score)
		if ok && score > 0 && rank > bestRank {
			best, bestRank = score, rank
		}
	}
	return severityBand(best)
}

func severityBand(score float64) string {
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
	return "unknown"
}

// cvssScore scores one OSV severity entry. rank orders the kinds by how
// much they are trusted: v3 (4), v2 (3), a plain number (2), v4 (1).
func cvssScore(kind, value string) (score float64, rank int, ok bool) {
	value = strings.TrimSpace(value)
	if n, err := strconv.ParseFloat(value, 64); err == nil {
		if n < 0 || n > 10 {
			return 0, 0, false
		}
		return n, 2, true
	}
	switch {
	case strings.HasPrefix(value, "CVSS:3."):
		score, ok = cvss3(value)
		return score, 4, ok
	case strings.HasPrefix(value, "CVSS:4."):
		score, ok = cvss4Approx(value)
		return score, 1, ok
	case strings.EqualFold(kind, "CVSS_V2") || strings.HasPrefix(value, "AV:"):
		score, ok = cvss2(value)
		return score, 3, ok
	}
	return 0, 0, false
}

// cvssMetrics splits "A:B/C:D" into a map, skipping a leading "CVSS:x.y".
// Repeated metrics make the vector invalid.
func cvssMetrics(vector string) (map[string]string, bool) {
	metrics := map[string]string{}
	for i, part := range strings.Split(vector, "/") {
		key, value, found := strings.Cut(part, ":")
		if !found {
			return nil, false
		}
		if i == 0 && key == "CVSS" {
			continue
		}
		if _, seen := metrics[key]; seen {
			return nil, false
		}
		metrics[key] = value
	}
	return metrics, true
}

func pick(metrics map[string]string, key string, weights map[string]float64) (float64, bool) {
	weight, ok := weights[metrics[key]]
	return weight, ok
}

// cvss3 is the CVSS v3.0/v3.1 base score, as in section 7 of the
// specification.
func cvss3(vector string) (float64, bool) {
	m, ok := cvssMetrics(vector)
	if !ok {
		return 0, false
	}
	changed := m["S"] == "C"
	if m["S"] != "U" && !changed {
		return 0, false
	}
	prWeights := map[string]float64{"N": 0.85, "L": 0.62, "H": 0.27}
	if changed {
		prWeights = map[string]float64{"N": 0.85, "L": 0.68, "H": 0.5}
	}
	cia := map[string]float64{"H": 0.56, "L": 0.22, "N": 0}
	av, ok1 := pick(m, "AV", map[string]float64{"N": 0.85, "A": 0.62, "L": 0.55, "P": 0.2})
	ac, ok2 := pick(m, "AC", map[string]float64{"L": 0.77, "H": 0.44})
	pr, ok3 := pick(m, "PR", prWeights)
	ui, ok4 := pick(m, "UI", map[string]float64{"N": 0.85, "R": 0.62})
	c, ok5 := pick(m, "C", cia)
	i, ok6 := pick(m, "I", cia)
	a, ok7 := pick(m, "A", cia)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 {
		return 0, false
	}
	roundup := roundup31
	if strings.HasPrefix(vector, "CVSS:3.0/") {
		roundup = roundup30
	}
	iss := 1 - (1-c)*(1-i)*(1-a)
	var impact float64
	if changed {
		impact = 7.52*(iss-0.029) - 3.25*math.Pow(iss-0.02, 15)
	} else {
		impact = 6.42 * iss
	}
	exploitability := 8.22 * av * ac * pr * ui
	if impact <= 0 {
		return 0, true
	}
	if changed {
		return roundup(math.Min(1.08*(impact+exploitability), 10)), true
	}
	return roundup(math.Min(impact+exploitability, 10)), true
}

// roundup31 is CVSS v3.1's Roundup (Appendix A), which avoids
// floating-point surprises.
func roundup31(value float64) float64 {
	n := int64(math.Round(value * 100000))
	if n%10000 == 0 {
		return float64(n) / 100000
	}
	return float64(n/10000+1) / 10
}

// roundup30 is CVSS v3.0's Roundup: the smallest one-decimal number not
// below value.
func roundup30(value float64) float64 {
	return math.Ceil(value*10) / 10
}

// cvss2 is the CVSS v2 base score (section 3.2.1 of the v2 guide).
func cvss2(vector string) (float64, bool) {
	m, ok := cvssMetrics(vector)
	if !ok {
		return 0, false
	}
	cia := map[string]float64{"N": 0, "P": 0.275, "C": 0.660}
	av, ok1 := pick(m, "AV", map[string]float64{"L": 0.395, "A": 0.646, "N": 1.0})
	ac, ok2 := pick(m, "AC", map[string]float64{"H": 0.35, "M": 0.61, "L": 0.71})
	au, ok3 := pick(m, "Au", map[string]float64{"M": 0.45, "S": 0.56, "N": 0.704})
	c, ok4 := pick(m, "C", cia)
	i, ok5 := pick(m, "I", cia)
	a, ok6 := pick(m, "A", cia)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
		return 0, false
	}
	impact := 10.41 * (1 - (1-c)*(1-i)*(1-a))
	exploitability := 20 * av * ac * au
	f := 1.176
	if impact == 0 {
		f = 0
	}
	return math.Round(((0.6*impact)+(0.4*exploitability)-1.5)*f*10) / 10, true
}

// cvss4Approx approximates a CVSS v4.0 base score from the vulnerable
// system's metrics with the v3.1 formula (scope unchanged). The real v4
// score comes from a large lookup table; this is used only when no v3 or v2
// score is given, and only to pick a severity band. AT:P is treated as
// AC:H, and UI:P or UI:A as UI:R.
func cvss4Approx(vector string) (float64, bool) {
	m, ok := cvssMetrics(vector)
	if !ok {
		return 0, false
	}
	ac := m["AC"]
	if m["AT"] == "P" {
		ac = "H"
	}
	ui := map[string]string{"N": "N", "P": "R", "A": "R"}[m["UI"]]
	v3 := fmt.Sprintf("CVSS:3.1/AV:%s/AC:%s/PR:%s/UI:%s/S:U/C:%s/I:%s/A:%s", m["AV"], ac, m["PR"], ui, m["VC"], m["VI"], m["VA"])
	return cvss3(v3)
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
	client := c.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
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
// (GitHub's GHSA and PyPI's PYSEC, say), keeping the entry with the highest
// known severity. Aliasing is followed transitively, so A~B and B~C list A,
// B and C once. It never returns nil.
func mergeAliases(items []Vulnerability) []Vulnerability {
	parent := make([]int, len(items))
	for i := range parent {
		parent[i] = i
	}
	find := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	for i := range items {
		for j := i + 1; j < len(items); j++ {
			if items[i].Package == items[j].Package && items[i].Version == items[j].Version && sameIssue(items[i], items[j]) {
				parent[find(j)] = find(i)
			}
		}
	}

	rank := map[string]int{"critical": 5, "high": 4, "medium": 3, "low": 2, "unknown": 1}
	groups := map[int][]int{}
	var roots []int
	for i := range items {
		root := find(i)
		if _, seen := groups[root]; !seen {
			roots = append(roots, root)
		}
		groups[root] = append(groups[root], i)
	}
	out := make([]Vulnerability, 0, len(roots))
	for _, root := range roots {
		members := groups[root]
		keep := items[members[0]]
		for _, index := range members[1:] {
			item := items[index]
			if rank[item.Severity] > rank[keep.Severity] || (keep.DetailsMissing && !item.DetailsMissing) {
				keep = item
			}
		}
		if len(members) > 1 {
			var aliases []string
			for _, index := range members {
				aliases = append(aliases, items[index].ID)
				aliases = append(aliases, items[index].Aliases...)
				if keep.Summary == "" {
					keep.Summary = items[index].Summary
				}
			}
			keep.Aliases = removeValue(uniqueSorted(aliases), keep.ID)
		}
		out = append(out, keep)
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
	out := make([]string, 0, len(values))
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
