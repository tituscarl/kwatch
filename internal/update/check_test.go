package update

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestIsNewer(t *testing.T) {
	tests := []struct {
		name    string
		current string
		latest  string
		want    bool
	}{
		{"newer patch", "v0.1.30", "v0.1.31", true},
		{"newer patch multi-digit", "v0.1.9", "v0.1.10", true},
		{"newer minor", "v0.1.31", "v0.2.0", true},
		{"newer major", "v0.9.9", "v1.0.0", true},
		{"without leading v", "0.1.30", "v0.1.31", true},
		{"same version", "v0.1.31", "v0.1.31", false},
		{"older remote", "v0.1.32", "v0.1.31", false},
		{"dirty build same version", "v0.1.31+dirty", "v0.1.31", false},
		{"dirty build newer remote", "v0.1.31+dirty", "v0.1.32", true},
		{"pseudo-version ahead of latest", "v0.1.32-0.20261216112516-abcdef123456", "v0.1.31", false},
		{"prerelease upgraded to stable", "v0.1.32-rc.1", "v0.1.32", true},
		{"prerelease upgraded to newer prerelease", "v0.1.32-rc.1", "v0.1.32-rc.2", true},
		{"stable ignores prerelease", "v0.1.31", "v0.2.0-rc.1", false},
		{"dev skipped", "dev", "v0.1.31", false},
		{"devel skipped", "(devel)", "v0.1.31", false},
		{"empty current", "", "v0.1.31", false},
		{"invalid latest", "v0.1.30", "not-a-version", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsNewer(tc.current, tc.latest); got != tc.want {
				t.Errorf("IsNewer(%q, %q) = %v, want %v", tc.current, tc.latest, got, tc.want)
			}
		})
	}
}

func TestCheckerProxyAndCache(t *testing.T) {
	var hits atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hits.Add(1)
			return jsonResponse(http.StatusOK, `{"Version":"v0.1.32","Time":"2026-12-16T00:00:00Z"}`), nil
		}),
	}

	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	cachePath := filepath.Join(t.TempDir(), "update-check.json")
	checker := &Checker{
		ProxyURL:   "https://proxy.example.test/@latest",
		CachePath:  cachePath,
		CacheTTL:   time.Hour,
		HTTPClient: client,
		Now:        func() time.Time { return now },
	}

	// First call fetches from proxy and caches.
	latest, err := checker.Check(context.Background(), "v0.1.31")
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if latest != "v0.1.32" {
		t.Fatalf("got latest %q, want v0.1.32", latest)
	}
	if hits.Load() != 1 {
		t.Fatalf("got %d proxy hits, want 1", hits.Load())
	}

	// Second call within TTL uses cache without another HTTP request.
	now = now.Add(30 * time.Minute)
	latest, err = checker.Check(context.Background(), "v0.1.31")
	if err != nil || latest != "v0.1.32" {
		t.Fatalf("cached Check = (%q, %v), want (v0.1.32, nil)", latest, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected cache hit, got %d proxy hits", hits.Load())
	}

	// Once the user upgrades to v0.1.32, the cached entry no longer triggers a notice.
	latest, err = checker.Check(context.Background(), "v0.1.32")
	if err != nil || latest != "" {
		t.Fatalf("after upgrade Check = (%q, %v), want (\"\", nil)", latest, err)
	}

	// After TTL expires, fetches again.
	now = now.Add(time.Hour)
	_, err = checker.Check(context.Background(), "v0.1.31")
	if err != nil {
		t.Fatalf("post-TTL Check failed: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("got %d proxy hits after TTL expiry, want 2", hits.Load())
	}
}

func TestCheckerFallsBackToGitHub(t *testing.T) {
	proxyURL := "https://proxy.example.test/@latest"
	ghURL := "https://api.github.example.test/releases/latest"

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.String() {
			case proxyURL:
				return jsonResponse(http.StatusServiceUnavailable, `{}`), nil
			case ghURL:
				return jsonResponse(http.StatusOK, `{"tag_name":"v0.2.0"}`), nil
			default:
				t.Fatalf("unexpected request URL: %s", r.URL.String())
				return nil, nil
			}
		}),
	}

	checker := &Checker{
		ProxyURL:   proxyURL,
		GitHubURL:  ghURL,
		CachePath:  filepath.Join(t.TempDir(), "update-check.json"),
		HTTPClient: client,
	}

	latest, err := checker.Check(context.Background(), "v0.1.31")
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if latest != "v0.2.0" {
		t.Fatalf("got %q, want v0.2.0", latest)
	}
}

func TestCheckerSkipsDevVersion(t *testing.T) {
	var hits atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hits.Add(1)
			return jsonResponse(http.StatusOK, `{"Version":"v0.1.32"}`), nil
		}),
	}

	checker := &Checker{
		ProxyURL:   "https://proxy.example.test/@latest",
		HTTPClient: client,
	}

	latest, err := checker.Check(context.Background(), "dev")
	if err != nil || latest != "" {
		t.Fatalf("Check(dev) = (%q, %v), want (\"\", nil)", latest, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls for dev build, got %d", hits.Load())
	}
}

func TestCheckLatestDisabledByEnv(t *testing.T) {
	t.Setenv(disableEnvVar, "1")
	latest, err := CheckLatest(context.Background(), "v0.1.0")
	if err != nil || latest != "" {
		t.Fatalf("CheckLatest with %s=1 = (%q, %v), want (\"\", nil)", disableEnvVar, latest, err)
	}
}

func TestCheckerFetchLatestBypassesCache(t *testing.T) {
	var hits atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			n := hits.Add(1)
			if n == 1 {
				return jsonResponse(http.StatusOK, `{"Version":"v0.1.31"}`), nil
			}
			return jsonResponse(http.StatusOK, `{"Version":"v0.1.32"}`), nil
		}),
	}

	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	checker := &Checker{
		ProxyURL:   "https://proxy.example.test/@latest",
		CachePath:  filepath.Join(t.TempDir(), "update-check.json"),
		CacheTTL:   time.Hour,
		HTTPClient: client,
		Now:        func() time.Time { return now },
	}

	// Populate cache with v0.1.31.
	if _, err := checker.Check(context.Background(), "v0.1.30"); err != nil {
		t.Fatalf("Check failed: %v", err)
	}

	// FetchLatest bypasses the fresh cache and updates it to v0.1.32.
	latest, err := checker.FetchLatest(context.Background(), "dev")
	if err != nil || latest != "v0.1.32" {
		t.Fatalf("FetchLatest = (%q, %v), want (v0.1.32, nil)", latest, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("got %d hits, want 2", hits.Load())
	}

	// Subsequent Check reads the refreshed cache (no 3rd request).
	latest, err = checker.Check(context.Background(), "v0.1.31")
	if err != nil || latest != "v0.1.32" {
		t.Fatalf("cached Check = (%q, %v), want (v0.1.32, nil)", latest, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("got %d hits, want 2", hits.Load())
	}
}
