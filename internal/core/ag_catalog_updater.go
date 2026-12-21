package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	DefaultAGCatalogSourceURL       = "https://raw.githubusercontent.com/cassianpan/antigravity-usage-monitor/main/shared/pricing-catalog.json"
	DefaultAGCatalogRefreshInterval = 12 * time.Hour
	DefaultAGCatalogFailureBackoff  = 15 * time.Minute
	DefaultAGCatalogRequestTimeout  = 10 * time.Second
	agCatalogMaxRedirects           = 3
)

var TrustedAGCatalogHosts = map[string]bool{
	"raw.githubusercontent.com": true,
}

type AGPricingCatalogCacheEnvelope struct {
	Version     int    `json:"version"`
	Revision    int    `json:"revision"`
	FetchedAt   string `json:"fetchedAt"`
	ETag        string `json:"etag,omitempty"`
	SourceURL   string `json:"sourceURL"`
	CatalogJSON string `json:"catalogJSON"`
}

func (e AGPricingCatalogCacheEnvelope) GetVersion() int { return e.Version }

type AGCatalogFetchTransport func(ctx context.Context, urlStr, etag string, timeout time.Duration) (statusCode int, body []byte, respETag string, err error)

// IsTrustedAGCatalogURL enforces strict HTTPS host allowlist, no userinfo, and port 443.
func IsTrustedAGCatalogURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if !TrustedAGCatalogHosts[host] {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return true
}

// AGPricingCatalogUpdater manages silent background hot-updates for pricing-catalog.json
// with ETag 304 support, 12h TTL, 15m failure backoff, single-flight guard, and fail-closed validation.
type AGPricingCatalogUpdater struct {
	sourceURL            string
	cachePath            string
	refreshInterval      time.Duration
	failureBackoff       time.Duration
	requestTimeout       time.Duration
	remoteRefreshEnabled bool
	registry             *AGCatalogRegistry
	transport            AGCatalogFetchTransport

	mu                    sync.Mutex
	hasLoadedCache        bool
	inFlight              bool
	readOnlyFutureVersion bool
	lastSuccessAt         time.Time
	lastFailedAt          time.Time
	etag                  string
	cachedRevision        int
	cachedCatalogJSON     string
}

type AGCatalogUpdaterOptions struct {
	SourceURL            string
	CachePath            string
	Registry             *AGCatalogRegistry
	RefreshInterval      time.Duration
	FailureBackoff       time.Duration
	RequestTimeout       time.Duration
	RemoteRefreshEnabled *bool
	Transport            AGCatalogFetchTransport
}

func NewAGPricingCatalogUpdater(opts AGCatalogUpdaterOptions) *AGPricingCatalogUpdater {
	src := strings.TrimSpace(opts.SourceURL)
	if src == "" {
		src = DefaultAGCatalogSourceURL
	}
	reg := opts.Registry
	if reg == nil {
		reg = DefaultAGCatalogRegistry
	}
	refInt := opts.RefreshInterval
	if refInt <= 0 {
		refInt = DefaultAGCatalogRefreshInterval
	}
	backoff := opts.FailureBackoff
	if backoff <= 0 {
		backoff = DefaultAGCatalogFailureBackoff
	}
	timeout := opts.RequestTimeout
	if timeout <= 0 {
		timeout = DefaultAGCatalogRequestTimeout
	}
	remoteEnabled := true
	if opts.RemoteRefreshEnabled != nil {
		remoteEnabled = *opts.RemoteRefreshEnabled
	}
	return &AGPricingCatalogUpdater{
		sourceURL:            src,
		cachePath:            strings.TrimSpace(opts.CachePath),
		refreshInterval:      refInt,
		failureBackoff:       backoff,
		requestTimeout:       timeout,
		remoteRefreshEnabled: remoteEnabled,
		registry:             reg,
		transport:            opts.Transport,
	}
}

// LoadCachedIfNewer reads the disk cache and activates it if valid and strictly newer than embedded/current.
func (u *AGPricingCatalogUpdater) LoadCachedIfNewer(now time.Time) bool {
	u.mu.Lock()
	cachePath := u.cachePath
	u.mu.Unlock()
	if cachePath == "" {
		u.mu.Lock()
		u.hasLoadedCache = true
		u.mu.Unlock()
		return false
	}

	env, status := LoadAGVersionedJSON[AGPricingCatalogCacheEnvelope](cachePath, 1, now)
	switch status {
	case AGJSONEmpty:
		u.mu.Lock()
		u.hasLoadedCache = true
		u.mu.Unlock()
		return false
	case AGJSONFutureVersion:
		u.mu.Lock()
		u.hasLoadedCache = true
		u.readOnlyFutureVersion = true
		u.mu.Unlock()
		return false
	case AGJSONUnreadable:
		u.mu.Lock()
		u.hasLoadedCache = true
		u.mu.Unlock()
		return false
	}

	raw := []byte(env.CatalogJSON)
	activated, active, err := u.registry.ActivateIfNewer(raw)
	if err != nil {
		u.mu.Lock()
		u.hasLoadedCache = true
		u.mu.Unlock()
		return false
	}
	fetchedAt, _ := ParseAGISO8601(env.FetchedAt)
	u.mu.Lock()
	u.hasLoadedCache = true
	if env.Revision >= active.Revision {
		u.etag = strings.TrimSpace(env.ETag)
		u.cachedRevision = env.Revision
		u.cachedCatalogJSON = env.CatalogJSON
		if !fetchedAt.IsZero() && !fetchedAt.After(now.Add(time.Minute)) {
			u.lastSuccessAt = fetchedAt.UTC()
		}
	}
	u.mu.Unlock()
	return activated
}

func (u *AGPricingCatalogUpdater) RefreshIfStale(ctx context.Context, proxyURL string, now time.Time) (bool, error) {
	u.mu.Lock()
	if !u.remoteRefreshEnabled || u.inFlight {
		u.mu.Unlock()
		return false, nil
	}
	if !u.lastSuccessAt.IsZero() && now.Sub(u.lastSuccessAt) < u.refreshInterval {
		u.mu.Unlock()
		return false, nil
	}
	if !u.lastFailedAt.IsZero() && now.Sub(u.lastFailedAt) < u.failureBackoff {
		u.mu.Unlock()
		return false, nil
	}
	srcURL := u.sourceURL
	etag := u.etag
	timeout := u.requestTimeout
	transport := u.transport
	u.inFlight = true
	u.mu.Unlock()

	defer func() {
		u.mu.Lock()
		u.inFlight = false
		u.mu.Unlock()
	}()

	if !IsTrustedAGCatalogURL(srcURL) {
		u.mu.Lock()
		u.lastFailedAt = now.UTC()
		u.mu.Unlock()
		return false, fmt.Errorf("untrusted catalog URL: %s", srcURL)
	}

	if transport == nil {
		transport = defaultAGCatalogTransport(proxyURL)
	}

	statusCode, body, respETag, err := transport(ctx, srcURL, etag, timeout)
	if err != nil {
		u.mu.Lock()
		u.lastFailedAt = now.UTC()
		u.mu.Unlock()
		return false, err
	}

	if statusCode == http.StatusNotModified {
		u.mu.Lock()
		u.lastSuccessAt = now.UTC()
		u.lastFailedAt = time.Time{}
		if strings.TrimSpace(respETag) != "" {
			u.etag = strings.TrimSpace(respETag)
		}
		ro := u.readOnlyFutureVersion
		cachePath := u.cachePath
		rev := u.cachedRevision
		cachedJSON := u.cachedCatalogJSON
		curETag := u.etag
		u.mu.Unlock()
		if !ro && cachePath != "" && cachedJSON != "" && rev > 0 {
			if b, mErr := json.Marshal(AGPricingCatalogCacheEnvelope{
				Version:     1,
				Revision:    rev,
				FetchedAt:   now.UTC().Format(time.RFC3339),
				ETag:        curETag,
				SourceURL:   srcURL,
				CatalogJSON: cachedJSON,
			}); mErr == nil {
				_ = SaveAGVersionedJSON(cachePath, b)
			}
		}
		return false, nil
	}

	if statusCode != http.StatusOK {
		u.mu.Lock()
		u.lastFailedAt = now.UTC()
		u.mu.Unlock()
		return false, fmt.Errorf("catalog HTTP %d", statusCode)
	}

	if len(body) > AGMaxCatalogPayloadBytes {
		u.mu.Lock()
		u.lastFailedAt = now.UTC()
		u.mu.Unlock()
		return false, fmt.Errorf("catalog payload too large: %d bytes", len(body))
	}

	activated, active, err := u.registry.ActivateIfNewer(body)
	if err != nil {
		u.mu.Lock()
		u.lastFailedAt = now.UTC()
		u.mu.Unlock()
		return false, err
	}

	newETag := strings.TrimSpace(respETag)
	if newETag == "" {
		newETag = etag
	}
	u.mu.Lock()
	u.lastSuccessAt = now.UTC()
	u.lastFailedAt = time.Time{}
	u.etag = newETag
	u.cachedRevision = active.Revision
	u.cachedCatalogJSON = string(body)
	ro := u.readOnlyFutureVersion
	cachePath := u.cachePath
	u.mu.Unlock()

	if !ro && cachePath != "" {
		if b, mErr := json.Marshal(AGPricingCatalogCacheEnvelope{
			Version:     1,
			Revision:    active.Revision,
			FetchedAt:   now.UTC().Format(time.RFC3339),
			ETag:        newETag,
			SourceURL:   srcURL,
			CatalogJSON: string(body),
		}); mErr == nil {
			_ = SaveAGVersionedJSON(cachePath, b)
		}
	}
	return activated, nil
}

func defaultAGCatalogTransport(proxyURL string) AGCatalogFetchTransport {
	return func(ctx context.Context, urlStr, etag string, timeout time.Duration) (int, []byte, string, error) {
		client := BuildHTTPClient(proxyURL, "tcp4", timeout)
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= agCatalogMaxRedirects {
				return errors.New("catalog redirect limit exceeded")
			}
			if !IsTrustedAGCatalogURL(req.URL.String()) {
				return fmt.Errorf("untrusted catalog redirect URL: %s", req.URL.String())
			}
			return nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
		if err != nil {
			return 0, nil, "", err
		}
		req.Header.Set("User-Agent", "cc-usage-monitor/"+AppVersion)
		req.Header.Set("Accept", "application/json")
		if strings.TrimSpace(etag) != "" {
			req.Header.Set("If-None-Match", strings.TrimSpace(etag))
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, "", err
		}
		defer resp.Body.Close()

		respETag := strings.TrimSpace(resp.Header.Get("ETag"))
		if resp.StatusCode == http.StatusNotModified {
			return resp.StatusCode, nil, respETag, nil
		}
		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			return resp.StatusCode, nil, respETag, nil
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, AGMaxCatalogPayloadBytes+1))
		if err != nil {
			return 0, nil, respETag, err
		}
		if len(body) > AGMaxCatalogPayloadBytes {
			return 0, nil, respETag, fmt.Errorf("catalog payload exceeded %d bytes", AGMaxCatalogPayloadBytes)
		}
		return resp.StatusCode, body, respETag, nil
	}
}
