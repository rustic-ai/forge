package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
