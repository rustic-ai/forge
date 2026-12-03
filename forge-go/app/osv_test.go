package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fakeOSV(t *testing.T, batches *int32) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/querybatch", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(batches, 1)
		var body struct {
			Queries []struct {
				Package struct {
					PURL string `json:"purl"`
				} `json:"package"`
			} `json:"queries"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		type vuln struct {
			ID string `json:"id"`
		}
		var results []map[string][]vuln
		for _, q := range body.Queries {
			switch q.Package.PURL {
			case "pkg:pypi/httpx@0.28.1":
				results = append(results, map[string][]vuln{"vulns": {{ID: "GHSA-aaaa"}, {ID: "PYSEC-1"}}})
			case "pkg:pypi/diskcache@5.6.3":
				results = append(results, map[string][]vuln{"vulns": {{ID: "PYSEC-9"}, {ID: "GHSA-cccc"}}})
			case "pkg:pypi/jinja2@3.0.0":
				results = append(results, map[string][]vuln{"vulns": {{ID: "GHSA-bbbb"}}})
			default:
				results = append(results, map[string][]vuln{})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": results})
	})
	mux.HandleFunc("/v1/vulns/", func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/v1/vulns/") {
		case "GHSA-aaaa":
			_, _ = w.Write([]byte(`{"id":"GHSA-aaaa","summary":"Header injection","database_specific":{"severity":"MODERATE"}}`))
		case "PYSEC-1":
			_, _ = w.Write([]byte(`{"id":"PYSEC-1","severity":[{"type":"CVSS_V3","score":"9.8"}]}`))
		case "GHSA-cccc":
			_, _ = w.Write([]byte(`{"id":"GHSA-cccc","aliases":["CVE-1","PYSEC-9"],"summary":"Pickle","database_specific":{"severity":"HIGH"}}`))
		case "GHSA-bbbb":
			_, _ = w.Write([]byte(`{"id":"GHSA-bbbb","summary":"No rating"}`))
		case "PYSEC-9":
			_, _ = w.Write([]byte(`{"id":"PYSEC-9","aliases":["CVE-1","GHSA-cccc"],"summary":"Pickle"}`))
		default:
			http.NotFound(w, r)
		}
	})
	return httptest.NewServer(mux)
}

func TestOSVCheck(t *testing.T) {
	var batches int32
	server := fakeOSV(t, &batches)
	defer server.Close()
	client := &OSVClient{BaseURL: server.URL, Client: server.Client(), CacheDir: t.TempDir(), TTL: time.Hour}

	purls := []string{"pkg:pypi/jinja2@3.0.0", "pkg:pypi/httpx@0.28.1", "pkg:pypi/anyio@4.9.0", "pkg:pypi/httpx@0.28.1"}
	report := client.Check(context.Background(), purls)
	if report.Status != VulnStatusFound || report.Checked != 3 || len(report.Items) != 3 {
		t.Fatalf("report = %+v", report)
	}
	bySeverity := map[string]string{}
	for _, item := range report.Items {
		bySeverity[item.ID] = item.Severity
		if !strings.HasPrefix(item.URL, "https://osv.dev/vulnerability/") {
			t.Errorf("url = %s", item.URL)
		}
	}
	if bySeverity["GHSA-aaaa"] != "medium" || bySeverity["PYSEC-1"] != "critical" || bySeverity["GHSA-bbbb"] != "unknown" {
		t.Fatalf("severities = %v", bySeverity)
	}
	if report.Counts["medium"] != 1 || report.Counts["critical"] != 1 || report.Counts["unknown"] != 1 {
		t.Fatalf("counts = %v", report.Counts)
	}
	if report.Items[0].Package != "httpx" || report.Items[0].Version != "0.28.1" {
		t.Fatalf("first item = %+v", report.Items[0])
	}

	// Cached for the TTL.
	client.Check(context.Background(), purls)
	if atomic.LoadInt32(&batches) != 1 {
		t.Fatalf("queried %d times", batches)
	}
	client.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	client.Check(context.Background(), purls)
	if atomic.LoadInt32(&batches) != 2 {
		t.Fatalf("queried %d times after expiry", batches)
	}

	clean := client.Check(context.Background(), []string{"pkg:pypi/anyio@4.9.0"})
	if clean.Status != VulnStatusOK || len(clean.Items) != 0 {
		t.Fatalf("clean = %+v", clean)
	}
}

func TestOSVMergesAliases(t *testing.T) {
	var batches int32
	server := fakeOSV(t, &batches)
	defer server.Close()
	client := &OSVClient{BaseURL: server.URL, Client: server.Client(), TTL: time.Hour}
	report := client.Check(context.Background(), []string{"pkg:pypi/diskcache@5.6.3"})
	if len(report.Items) != 1 {
		t.Fatalf("items = %+v", report.Items)
	}
	item := report.Items[0]
	if item.ID != "GHSA-cccc" || item.Severity != "high" || !contains(item.Aliases, "PYSEC-9") || contains(item.Aliases, "GHSA-cccc") {
		t.Fatalf("item = %+v", item)
	}
	if report.Counts["high"] != 1 || len(report.Counts) != 1 {
		t.Fatalf("counts = %v", report.Counts)
	}
}

func TestOSVUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client := &OSVClient{BaseURL: server.URL, Client: server.Client(), CacheDir: t.TempDir(), TTL: time.Hour}
	report := client.Check(context.Background(), []string{"pkg:pypi/httpx@0.28.1"})
	if report.Status != VulnStatusUnavailable || report.Problem == "" {
		t.Fatalf("report = %+v", report)
	}
}

func TestCVSSScores(t *testing.T) {
	cases := []struct {
		kind, vector string
		want         float64
	}{
		{"CVSS_V3", "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", 9.8},
		{"CVSS_V3", "CVSS:3.1/AV:N/AC:L/PR:N/UI:R/S:C/C:L/I:L/A:N", 6.1},
		{"CVSS_V3", "CVSS:3.1/AV:N/AC:L/PR:L/UI:N/S:C/C:L/I:L/A:N", 6.4},
		{"CVSS_V3", "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:C/C:H/I:H/A:H", 10.0},
		{"CVSS_V3", "CVSS:3.1/AV:N/AC:H/PR:N/UI:N/S:U/C:H/I:N/A:N", 5.9},
		{"CVSS_V3", "CVSS:3.1/AV:L/AC:L/PR:L/UI:N/S:U/C:H/I:H/A:H", 7.8},
		{"CVSS_V3", "CVSS:3.0/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", 9.8},
		{"CVSS_V3", "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:N", 0},
		{"CVSS_V2", "AV:N/AC:L/Au:N/C:P/I:P/A:P", 7.5},
		{"CVSS_V2", "AV:N/AC:M/Au:N/C:N/I:P/A:N", 4.3},
		{"CVSS_V2", "AV:N/AC:L/Au:N/C:C/I:C/A:C", 10.0},
		{"CVSS_V3", "7.2", 7.2},
	}
	for _, tc := range cases {
		got, _, ok := cvssScore(tc.kind, tc.vector)
		if !ok || got != tc.want {
			t.Errorf("%s = %v (ok %v), want %v", tc.vector, got, ok, tc.want)
		}
	}
	for _, bad := range []string{"CVSS:3.1/AV:N/AC:L", "CVSS:3.1/AV:X/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", "AV:N/AV:L/AC:L/Au:N/C:P/I:P/A:P", "nonsense", "11"} {
		if _, _, ok := cvssScore("CVSS_V3", bad); ok {
			t.Errorf("%q scored", bad)
		}
	}
	// v4 is approximated, only for the band.
	if got, _, ok := cvssScore("CVSS_V4", "CVSS:4.0/AV:N/AC:L/AT:N/PR:N/UI:N/VC:H/VI:H/VA:H/SC:N/SI:N/SA:N"); !ok || severityBand(got) != "critical" {
		t.Errorf("v4 = %v %v", got, ok)
	}
}

func TestOSVSeverityFromRealPayload(t *testing.T) {
	// Shaped like api.osv.dev/v1/vulns/PYSEC-... answers.
	payload := `{
	  "id": "PYSEC-2023-0001",
	  "modified": "2024-01-01T00:00:00Z",
	  "aliases": ["CVE-2023-0001", "GHSA-xxxx-yyyy-zzzz"],
	  "summary": "Remote code execution",
	  "severity": [
	    {"type": "CVSS_V4", "score": "CVSS:4.0/AV:L/AC:H/AT:P/PR:H/UI:A/VC:L/VI:N/VA:N/SC:N/SI:N/SA:N"},
	    {"type": "CVSS_V3", "score": "CVSS:3.1/AV:N/AC:L/PR:N/UI:R/S:C/C:L/I:L/A:N"},
	    {"type": "CVSS_V2", "score": "AV:N/AC:L/Au:N/C:C/I:C/A:C"}
	  ],
	  "affected": [{"package": {"ecosystem": "PyPI", "name": "demo"}}]
	}`
	var v osvVuln
	if err := json.Unmarshal([]byte(payload), &v); err != nil {
		t.Fatal(err)
	}
	if got := v.severity(); got != "medium" { // the v3 score, 6.1
		t.Fatalf("severity = %s", got)
	}
	v.Severity = v.Severity[:1] // only v4 left
	if got := v.severity(); got != "low" {
		t.Fatalf("v4-only severity = %s", got)
	}
	v.Severity = nil
	if got := v.severity(); got != "unknown" {
		t.Fatalf("no severity = %s", got)
	}
}

func TestOSVDetailFailureNotCached(t *testing.T) {
	var batches, fail int32
	atomic.StoreInt32(&fail, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/querybatch", func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&batches, 1)
		_, _ = w.Write([]byte(`{"results":[{"vulns":[{"id":"GHSA-1"},{"id":"PYSEC-1"}]}]}`))
	})
	mux.HandleFunc("/v1/vulns/", func(w http.ResponseWriter, r *http.Request) {
		if atomic.LoadInt32(&fail) == 1 {
			http.Error(w, "busy", http.StatusTooManyRequests)
			return
		}
		switch strings.TrimPrefix(r.URL.Path, "/v1/vulns/") {
		case "GHSA-1":
			_, _ = w.Write([]byte(`{"id":"GHSA-1","aliases":["CVE-1"],"summary":"Bad","database_specific":{"severity":"HIGH"}}`))
		case "PYSEC-1":
			_, _ = w.Write([]byte(`{"id":"PYSEC-1","aliases":["CVE-1","GHSA-1"],"severity":[{"type":"CVSS_V3","score":"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"}]}`))
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := &OSVClient{BaseURL: server.URL, Client: server.Client(), CacheDir: t.TempDir(), TTL: time.Hour}
	purls := []string{"pkg:pypi/demo@1.0"}

	report := client.Check(context.Background(), purls)
	if !report.Incomplete || report.Status != VulnStatusFound || len(report.Items) != 2 || report.Counts["unknown"] != 2 {
		t.Fatalf("report = %+v", report)
	}
	for _, item := range report.Items {
		if !item.DetailsMissing || item.Severity != "unknown" {
			t.Fatalf("item = %+v", item)
		}
	}
	// Not cached: the next check asks again and, with details, merges the
	// GHSA/PYSEC pair into one entry.
	atomic.StoreInt32(&fail, 0)
	report = client.Check(context.Background(), purls)
	if atomic.LoadInt32(&batches) != 2 {
		t.Fatalf("queried %d times", batches)
	}
	if report.Incomplete || len(report.Items) != 1 || report.Total != 1 || report.Items[0].ID != "PYSEC-1" || report.Items[0].Severity != "critical" {
		t.Fatalf("report = %+v", report)
	}
	if got := report.Items[0].Aliases; len(got) != 2 || got[0] != "CVE-1" || got[1] != "GHSA-1" {
		t.Fatalf("aliases = %v", got)
	}
	// That one is cached.
	client.Check(context.Background(), purls)
	if atomic.LoadInt32(&batches) != 2 {
		t.Fatalf("queried %d times", batches)
	}
}

func TestOSVCancelledNotCached(t *testing.T) {
	var batches int32
	server := fakeOSV(t, &batches)
	defer server.Close()
	client := &OSVClient{BaseURL: server.URL, Client: server.Client(), CacheDir: t.TempDir(), TTL: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	report := client.Check(ctx, []string{"pkg:pypi/jinja2@3.0.0"})
	if report.Status != VulnStatusUnavailable {
		t.Fatalf("report = %+v", report)
	}
	report = client.Check(context.Background(), []string{"pkg:pypi/jinja2@3.0.0"})
	if report.Status != VulnStatusFound {
		t.Fatalf("cancelled check was cached: %+v", report)
	}
}

func TestOSVUnavailableCachedBriefly(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	now := time.Now()
	client := &OSVClient{BaseURL: server.URL, Client: server.Client(), CacheDir: t.TempDir(), TTL: 24 * time.Hour, now: func() time.Time { return now }}
	purls := []string{"pkg:pypi/httpx@0.28.1"}
	for i := 0; i < 3; i++ {
		if report := client.Check(context.Background(), purls); report.Status != VulnStatusUnavailable || report.Problem == "" {
			t.Fatalf("report = %+v", report)
		}
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("asked %d times", calls)
	}
	now = now.Add(11 * time.Minute)
	client.Check(context.Background(), purls)
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("asked %d times after 11 minutes", calls)
	}
}

func TestOSVDeadline(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	client := &OSVClient{BaseURL: server.URL, Client: server.Client(), Deadline: 50 * time.Millisecond}
	start := time.Now()
	report := client.Check(context.Background(), []string{"pkg:pypi/httpx@0.28.1"})
	if report.Status != VulnStatusUnavailable || time.Since(start) > 5*time.Second {
		t.Fatalf("report = %+v after %s", report, time.Since(start))
	}
}

func TestOSVSkip(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("OSV was asked")
	}))
	defer server.Close()
	client := &OSVClient{BaseURL: server.URL, Client: server.Client()}
	purls := []string{"pkg:pypi/httpx@0.28.1"}
	if report := client.Check(WithoutOSVCheck(context.Background()), purls); report.Status != VulnStatusOff || report.Items == nil {
		t.Fatalf("report = %+v", report)
	}
	client.Disabled = true
	if report := client.Check(context.Background(), purls); report.Status != VulnStatusOff {
		t.Fatalf("report = %+v", report)
	}
}

func TestOSVReportJSON(t *testing.T) {
	if got := mergeAliases(nil); got == nil {
		t.Fatal("mergeAliases(nil) = nil")
	}
	data, err := json.Marshal(&VulnerabilityReport{Status: VulnStatusOK, Items: mergeAliases(nil)})
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, `"items":[]`) || strings.Contains(text, "checked_at") || !strings.Contains(text, `"total":0`) {
		t.Fatalf("json = %s", text)
	}
}

func TestOSVMergesAliasesTransitively(t *testing.T) {
	items := []Vulnerability{
		{ID: "A", Package: "p", Version: "1", Severity: "low", Aliases: []string{"CVE-1"}},
		{ID: "B", Package: "p", Version: "1", Severity: "unknown", Aliases: []string{"C"}},
		{ID: "C", Package: "p", Version: "1", Severity: "high", Aliases: []string{"CVE-1"}},
		{ID: "A", Package: "q", Version: "1", Severity: "low", Aliases: []string{"CVE-1"}},
	}
	out := mergeAliases(items)
	if len(out) != 2 || out[0].ID != "C" || out[1].Package != "q" {
		t.Fatalf("out = %+v", out)
	}
	if got := strings.Join(out[0].Aliases, ","); got != "A,B,CVE-1" {
		t.Fatalf("aliases = %s", got)
	}
}

func TestOSVBatchChunksAndPages(t *testing.T) {
	var sizes []int
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/querybatch", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Queries []osvQuery `json:"queries"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		sizes = append(sizes, len(body.Queries))
		mu.Unlock()
		var results []map[string]interface{}
		for _, q := range body.Queries {
			result := map[string]interface{}{}
			if q.Package.PURL == "pkg:pypi/p0000@1" {
				switch q.PageToken {
				case "":
					result["vulns"] = []map[string]string{{"id": "V-1"}}
					result["next_page_token"] = "two"
				case "two":
					result["vulns"] = []map[string]string{{"id": "V-2"}}
				}
			}
			results = append(results, result)
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": results})
	})
	mux.HandleFunc("/v1/vulns/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"id":%q}`, strings.TrimPrefix(r.URL.Path, "/v1/vulns/"))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	var purls []string
	for i := 0; i < 2500; i++ {
		purls = append(purls, fmt.Sprintf("pkg:pypi/p%04d@1", i))
	}
	client := &OSVClient{BaseURL: server.URL, Client: server.Client()}
	report := client.Check(context.Background(), purls)
	if report.Total != 2 || len(report.Items) != 2 {
		t.Fatalf("report = %+v", report)
	}
	if fmt.Sprint(sizes) != "[1000 1000 500 1]" {
		t.Fatalf("batch sizes = %v", sizes)
	}
}

func TestOSVTruncatedTotals(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/querybatch", func(w http.ResponseWriter, _ *http.Request) {
		var vulns []map[string]string
		for i := 0; i < 60; i++ {
			vulns = append(vulns, map[string]string{"id": fmt.Sprintf("GHSA-%02d", i)})
		}
		// PYSEC-1 sorts after the GHSA ids, past the cap, and is an alias
		// of GHSA-00.
		vulns = append(vulns, map[string]string{"id": "PYSEC-1"})
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": []interface{}{map[string]interface{}{"vulns": vulns}}})
	})
	mux.HandleFunc("/v1/vulns/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/v1/vulns/")
		if id == "GHSA-00" {
			_, _ = w.Write([]byte(`{"aliases":["PYSEC-1"],"database_specific":{"severity":"HIGH"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"database_specific":{"severity":"LOW"}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := &OSVClient{BaseURL: server.URL, Client: server.Client()}
	report := client.Check(context.Background(), []string{"pkg:pypi/demo@1"})
	if !report.Truncated || len(report.Items) != maxVulnDetails || report.Total != 60 {
		t.Fatalf("truncated %v items %d total %d", report.Truncated, len(report.Items), report.Total)
	}
	if report.Counts["high"] != 1 || report.Counts["low"] != 49 || report.Counts["unknown"] != 10 {
		t.Fatalf("counts = %v", report.Counts)
	}
}
