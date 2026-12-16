package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// ModulePath is the Go module path used for update checks and install instructions.
	ModulePath = "github.com/tituscarl/kwatch"

	// InstallCmd is the Go toolchain command to install the latest release.
	InstallCmd = "go install " + ModulePath + "@latest"

	// UpdateCmd is the built-in CLI subcommand to upgrade kwatch.
	UpdateCmd = "kwatch update"

	defaultGitHubTagsURL = "https://api.github.com/repos/tituscarl/kwatch/git/matching-refs/tags"
	defaultProxyURL      = "https://proxy.golang.org/" + ModulePath + "/@latest"

	defaultCacheTTL = 15 * time.Minute
	defaultTimeout  = 10 * time.Second
	maxResponseSize = 512 * 1024

	disableEnvVar = "KWATCH_NO_UPDATE_CHECK"
)

// Checker queries remote registries for newer kwatch releases, caching results on disk.
type Checker struct {
	GitHubTagsURL string
	ProxyURL      string
	CachePath     string
	CacheTTL      time.Duration
	HTTPClient    *http.Client
	Now           func() time.Time
}

type cacheEntry struct {
	LatestVersion string    `json:"latest_version"`
	CheckedAt     time.Time `json:"checked_at"`
}

// DefaultChecker returns a Checker configured for kwatch with on-disk caching.
func DefaultChecker() *Checker {
	cachePath := ""
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		cachePath = filepath.Join(dir, "kwatch", "update-check.json")
	}
	return &Checker{
		GitHubTagsURL: defaultGitHubTagsURL,
		ProxyURL:      defaultProxyURL,
		CachePath:     cachePath,
		CacheTTL:      defaultCacheTTL,
		HTTPClient:    &http.Client{Timeout: defaultTimeout},
		Now:           time.Now,
	}
}

// CheckLatest checks whether a version newer than currentVersion is available.
// It returns the newer version tag (e.g. "v0.1.32") or "" if up to date,
// running a dev build, or disabled via KWATCH_NO_UPDATE_CHECK.
func CheckLatest(ctx context.Context, currentVersion string) (string, error) {
	if isDisabled() {
		return "", nil
	}
	return DefaultChecker().Check(ctx, currentVersion)
}

// FetchLatest queries the remote registry for the latest published kwatch version,
// bypassing the local cache and updating it on success.
func FetchLatest(ctx context.Context, currentVersion string) (string, error) {
	return DefaultChecker().FetchLatest(ctx, currentVersion)
}

func isDisabled() bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(disableEnvVar)))
	return v != "" && v != "0" && v != "false"
}

// FetchLatest queries remote endpoints directly (bypassing the cache) and returns
// the latest valid SemVer tag, refreshing the on-disk cache on success.
func (c *Checker) FetchLatest(ctx context.Context, currentVersion string) (string, error) {
	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	latest, err := c.fetchLatest(ctx, currentVersion)
	if err != nil {
		return "", err
	}
	if _, ok := parseSemver(latest); !ok {
		return "", fmt.Errorf("invalid remote version %q", latest)
	}

	c.writeCache(cacheEntry{
		LatestVersion: latest,
		CheckedAt:     nowFn(),
	})
	return latest, nil
}

// Check returns the latest version string if it is strictly newer than currentVersion,
// or "" otherwise. Non-semver current versions (like "dev") skip network calls.
func (c *Checker) Check(ctx context.Context, currentVersion string) (string, error) {
	if _, ok := parseSemver(currentVersion); !ok {
		return "", nil
	}

	nowFn := c.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	ttl := c.CacheTTL
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}

	// Ignore a cached value that is older than the currently running binary,
	// since that proves the cache predates at least one newer release.
	if cached, ok := c.readCache(now, ttl); ok && !IsNewer(cached, currentVersion) {
		if IsNewer(currentVersion, cached) {
			return cached, nil
		}
		return "", nil
	}

	latest, err := c.FetchLatest(ctx, currentVersion)
	if err != nil {
		return "", err
	}

	if IsNewer(currentVersion, latest) {
		return latest, nil
	}
	return "", nil
}

func (c *Checker) fetchLatest(ctx context.Context, currentVersion string) (string, error) {
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}

	var firstErr error
	if c.GitHubTagsURL != "" {
		v, err := fetchGitHubTagsVersion(ctx, client, c.GitHubTagsURL, currentVersion)
		if err == nil && v != "" {
			return v, nil
		}
		firstErr = err
	}

	if c.ProxyURL != "" {
		v, err := fetchProxyVersion(ctx, client, c.ProxyURL, currentVersion)
		if err == nil && v != "" {
			return v, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}

	if firstErr != nil {
		return "", firstErr
	}
	return "", errors.New("no update endpoints configured")
}

func fetchGitHubTagsVersion(ctx context.Context, client *http.Client, url, currentVersion string) (string, error) {
	body, err := doGet(ctx, client, url, currentVersion)
	if err != nil {
		return "", err
	}
	var refs []struct {
		Ref string `json:"ref"`
	}
	if err := json.Unmarshal(body, &refs); err != nil {
		return "", err
	}

	cur, curOK := parseSemver(currentVersion)
	allowPre := curOK && cur.pre != ""

	var bestRaw string
	var bestSem semver
	found := false
	for _, item := range refs {
		tag := strings.TrimPrefix(item.Ref, "refs/tags/")
		sv, ok := parseSemver(tag)
		if !ok {
			continue
		}
		if sv.pre != "" && !allowPre {
			continue
		}
		if !found || compareSemver(sv, bestSem) > 0 {
			bestRaw = tag
			bestSem = sv
			found = true
		}
	}
	if !found {
		return "", errors.New("no valid semver tags in GitHub response")
	}
	return bestRaw, nil
}

func fetchProxyVersion(ctx context.Context, client *http.Client, url, currentVersion string) (string, error) {
	body, err := doGet(ctx, client, url, currentVersion)
	if err != nil {
		return "", err
	}
	var payload struct {
		Version string `json:"Version"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", err
	}
	if payload.Version == "" {
		return "", errors.New("empty version in proxy response")
	}
	return payload.Version, nil
}

func doGet(ctx context.Context, client *http.Client, url, currentVersion string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "kwatch/"+currentVersion)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
}

func (c *Checker) readCache(now time.Time, ttl time.Duration) (string, bool) {
	if c.CachePath == "" {
		return "", false
	}
	data, err := os.ReadFile(c.CachePath)
	if err != nil {
		return "", false
	}
	var entry cacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return "", false
	}
	if entry.LatestVersion == "" || entry.CheckedAt.IsZero() {
		return "", false
	}
	age := now.Sub(entry.CheckedAt)
	if age < 0 || age >= ttl {
		return "", false
	}
	return entry.LatestVersion, true
}

func (c *Checker) writeCache(entry cacheEntry) {
	if c.CachePath == "" {
		return
	}
	dir := filepath.Dir(c.CachePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "update-check-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, c.CachePath); err != nil {
		os.Remove(tmpPath)
	}
}

type semver struct {
	major int
	minor int
	patch int
	pre   string
}

// IsNewer reports whether latest is strictly newer than current using SemVer 2.0.
// Non-semver strings return false, and prerelease versions are not offered to
// users running a stable release.
func IsNewer(current, latest string) bool {
	cur, ok := parseSemver(current)
	if !ok {
		return false
	}
	lat, ok := parseSemver(latest)
	if !ok {
		return false
	}
	if lat.pre != "" && cur.pre == "" {
		return false
	}
	return compareSemver(lat, cur) > 0
}

// IsValidVersion reports whether v is a valid SemVer 2.0 version string (with optional leading "v").
func IsValidVersion(v string) bool {
	_, ok := parseSemver(v)
	return ok
}

func parseSemver(raw string) (semver, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return semver{}, false
	}

	// Ignore build metadata per SemVer 2.0.
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}

	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
		if pre == "" {
			return semver{}, false
		}
	}

	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semver{}, false
	}

	major, ok := parseUint(parts[0])
	if !ok {
		return semver{}, false
	}
	minor, ok := parseUint(parts[1])
	if !ok {
		return semver{}, false
	}
	patch, ok := parseUint(parts[2])
	if !ok {
		return semver{}, false
	}

	return semver{major: major, minor: minor, patch: patch, pre: pre}, true
}

func parseUint(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func compareSemver(a, b semver) int {
	if a.major != b.major {
		return cmpInt(a.major, b.major)
	}
	if a.minor != b.minor {
		return cmpInt(a.minor, b.minor)
	}
	if a.patch != b.patch {
		return cmpInt(a.patch, b.patch)
	}
	if a.pre == b.pre {
		return 0
	}
	if a.pre == "" {
		return 1
	}
	if b.pre == "" {
		return -1
	}
	return comparePrerelease(a.pre, b.pre)
}

func comparePrerelease(a, b string) int {
	aParts := strings.Split(a, ".")
	bParts := strings.Split(b, ".")
	n := len(aParts)
	if len(bParts) < n {
		n = len(bParts)
	}
	for i := 0; i < n; i++ {
		if aParts[i] == bParts[i] {
			continue
		}
		aNum, aIsNum := parseUint(aParts[i])
		bNum, bIsNum := parseUint(bParts[i])
		switch {
		case aIsNum && bIsNum:
			return cmpInt(aNum, bNum)
		case aIsNum:
			return -1
		case bIsNum:
			return 1
		default:
			if aParts[i] < bParts[i] {
				return -1
			}
			return 1
		}
	}
	return cmpInt(len(aParts), len(bParts))
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}
