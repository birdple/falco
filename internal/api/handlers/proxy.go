package handlers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/sync/singleflight"

	"github.com/birdple/falco/internal/api/utils"
	"github.com/birdple/falco/internal/pkg/httputil"
	"github.com/birdple/falco/internal/pkg/logger"
	"github.com/birdple/falco/internal/pkg/metrics"
	"github.com/birdple/falco/internal/processor"
	"github.com/birdple/falco/internal/storage"
)

// defaultProxyAllowedHosts is the fallback allowlist when PROXY_ALLOWED_HOSTS is not set.
const defaultProxyAllowedHosts = "lh3.googleusercontent.com,lh4.googleusercontent.com,lh5.googleusercontent.com,lh6.googleusercontent.com,cf.geekdo-images.com,geekdo-images.com,boardgamegeek.com"

// proxyMaxBodyBytes caps the external image body to 10 MB.
const proxyMaxBodyBytes = 10 * 1024 * 1024

// proxyMaxAge / proxySMaxAge are the CDN TTLs applied to proxy responses.
// Used on both the cache-hit and cache-miss paths below so the same
// resource never emits a different Cache-Control depending on LRU state.
const (
	proxyMaxAge  = 86400
	proxySMaxAge = 2592000
)

// defaultProxyMaxWidth is the fallback max width applied when no w/h params
// are provided. Override with PROXY_MAX_WIDTH env var. Sized to trigger a
// downscale on BGG's __itemrep@2x variant (~984 px wide).
const defaultProxyMaxWidth = 600

// defaultProxyQuality is the fallback webp/jpeg quality applied when no q
// param is provided. Override with PROXY_DEFAULT_QUALITY env var. Lower than
// delivery's 85 because proxy images come from external CDNs and never need
// archival quality.
const defaultProxyQuality = 75

// proxyAllowedHosts parses PROXY_ALLOWED_HOSTS from the environment, falling
// back to defaultProxyAllowedHosts. Returns a map for O(1) lookup.
func proxyAllowedHosts() map[string]struct{} {
	raw := strings.TrimSpace(os.Getenv("PROXY_ALLOWED_HOSTS"))
	if raw == "" {
		raw = defaultProxyAllowedHosts
	}
	m := make(map[string]struct{})
	for h := range strings.SplitSeq(raw, ",") {
		if t := strings.TrimSpace(h); t != "" {
			m[strings.ToLower(t)] = struct{}{}
		}
	}
	return m
}

var (
	proxyAllowlistOnce  sync.Once
	proxyAllowlistCache map[string]struct{}
)

func cachedProxyAllowedHosts() map[string]struct{} {
	proxyAllowlistOnce.Do(func() {
		proxyAllowlistCache = proxyAllowedHosts()
	})
	return proxyAllowlistCache
}

// proxyExtFromSegment extracts the known image extension from a path segment
// like "a1b2c3.webp" and returns (strippedSegment, mappedFormat).
// If the segment has no dot, returns (segment, defaultFormat).
// If the segment has an unknown extension, returns ("", "").
func proxyExtFromSegment(segment, defaultFormat string) (id, format string) {
	base, possibleExt, found := strings.CutLast(segment, ".")
	if !found {
		// No extension — use the default format.
		return segment, defaultFormat
	}
	mapped, ok := AllowedImageExtensions[strings.ToLower(possibleExt)]
	if !ok {
		return "", ""
	}
	return base, mapped
}

// proxyNamespace is the cache namespace for proxied URLs. It cannot collide
// with a bucket name: those come from environment variable suffixes and
// aliases, and this one is reserved here.
const proxyNamespace = "proxy:"

// proxyCacheKey is the transform cache key for a proxied URL. It goes through
// the same generateCacheKey as delivery, so every parameter that changes the
// bytes — orient and meta included, which the old hand-rolled key left out —
// is part of it.
func (h *Handler) proxyCacheKey(rawURL string, params *processor.ProcessingParams) string {
	return h.imageProcessor.GenerateCacheKey(cacheObjectKey(proxyNamespace, rawURL), params)
}

// proxyFailureKey is the negative-cache key for a URL. Failures are a property
// of the URL, not of the requested size, so varying ?w= must not get around
// them.
func proxyFailureKey(rawURL string) string {
	return cacheObjectKey(proxyNamespace+"fail", rawURL)
}

// HandleProxy fetches an image from an external URL, processes it with
// libvips, caches the result, and serves it with long-lived CDN headers.
//
// Route: GET /api/v1/proxy/*
// The wildcard captures "{hash}.{ext}" (e.g. "a1b2c3d4e5f6.webp").
//
// It is protected by the host allowlist (PROXY_ALLOWED_HOSTS) and SSRF guards.
// When PROXY_HMAC_REQUIRED=true (or when a ?sig= query parameter is supplied),
// it requires an HMAC signature over path and query, exactly like delivery.
func (h *Handler) HandleProxy(w http.ResponseWriter, r *http.Request) {
	// Parsed once for the whole handler (see HandleDelivery).
	query := r.URL.Query()

	if h.config.Security.ProxyHMACRequired || query.Get("sig") != "" {
		authorized, rNew := h.authorizeDelivery(w, r, query)
		if !authorized {
			return
		}
		r = rNew
	}

	target, targetErr := h.resolveProxyTarget(r, query)
	if targetErr != nil {
		h.sendError(w, targetErr.status, targetErr.code, targetErr.message)
		return
	}
	rawURL, extFormat := target.rawURL, target.extFormat

	params, paramErr := h.parseProxyParams(query, extFormat)
	if paramErr != nil {
		h.sendError(w, http.StatusBadRequest, paramErr.code, paramErr.message)
		return
	}

	// Same fallback chain as delivery: requested, then configured, then webp.
	// Resolved before the key is built, so the key is deterministic.
	params.Format = h.resolveOutputFormat(params.Format)

	cacheKey := h.proxyCacheKey(rawURL, params)
	if cachedData, found := h.imageProcessor.GetFromCache(cacheKey); found {
		h.serveImage(w, r, bytes.NewReader(cachedData), h.buildProxyCachedMetadata(cacheKey, params.Format, len(cachedData)))
		return
	}

	if fe, found := h.recallFailure(proxyFailureKey(rawURL)); found {
		h.sendError(w, fe.status, fe.code, fe.message)
		return
	}

	// Fetch + process, deduplicated by cacheKey: sf.Do collapses N concurrent
	// requests for the same URL and parameters into one fetch+decode+encode.
	ch := h.sf.DoChan(cacheKey, func() (any, error) {
		return h.fetchAndProcessRemote(rawURL, cacheKey, params)
	})
	var res singleflight.Result
	select {
	case res = <-ch:
	case <-r.Context().Done():
		return
	}

	if res.Err != nil {
		if fe, ok := errors.AsType[*fetchError](res.Err); ok {
			h.sendError(w, fe.status, fe.code, fe.message)
		} else {
			logger.Error().Err(res.Err).Str("url", rawURL).Msg("Unexpected proxy singleflight error")
			h.sendError(w, http.StatusBadGateway, "FETCH_FAILED", "Failed to fetch external image")
		}
		return
	}

	result := res.Val.(*deliveryResult)
	h.serveImage(w, r, bytes.NewReader(result.data), result.meta)
}

// proxyTarget is a proxy request whose destination has been validated.
type proxyTarget struct {
	rawURL    string
	extFormat string
}

// resolveProxyTarget validates everything about where the request points before
// a single byte is fetched.
//
// The checks run before any network activity:
//
//  1. the path extension has to name a known image format;
//  2. the url parameter has to be an absolute http/https URL within the length
//     cap;
//  3. its host has to be on the allowlist.
//
// There is deliberately no DNS lookup here. The SSRF guard that matters runs at
// dial time in httputil.NewSafeHTTPClient, on the addresses actually dialled
// (which also defeats DNS rebinding), and only on a cache miss. A lookup here
// ran on every request, cache hits included, and turned a resolver hiccup into
// 403s for images already in cache.
func (h *Handler) resolveProxyTarget(r *http.Request, query url.Values) (proxyTarget, *fetchError) {
	segment := chi.URLParam(r, "*")
	if segment == "" {
		return proxyTarget{}, &fetchError{http.StatusBadRequest, "MISSING_SEGMENT", "Missing path segment"}
	}

	_, extFormat := proxyExtFromSegment(segment, h.resolveOutputFormat(""))
	if extFormat == "" {
		return proxyTarget{}, &fetchError{http.StatusBadRequest, "INVALID_EXTENSION", "Unknown or missing image extension"}
	}

	rawURL := query.Get("url")
	switch {
	case rawURL == "":
		return proxyTarget{}, &fetchError{http.StatusBadRequest, "MISSING_URL", "url query parameter is required"}
	case len(rawURL) > MaxURLLength:
		return proxyTarget{}, &fetchError{http.StatusBadRequest, "URL_TOO_LONG", "url exceeds maximum allowed length"}
	}

	parsed, err := url.ParseRequestURI(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return proxyTarget{}, &fetchError{http.StatusBadRequest, "INVALID_URL", "url must be an absolute http/https URL"}
	}
	hostname := parsed.Hostname()

	if _, ok := cachedProxyAllowedHosts()[strings.ToLower(hostname)]; !ok {
		logger.Warn().Str("host", hostname).Msg("Proxy request to disallowed host")
		return proxyTarget{}, &fetchError{http.StatusForbidden, "HOST_NOT_ALLOWED", "host is not in the proxy allowlist"}
	}

	return proxyTarget{rawURL: rawURL, extFormat: extFormat}, nil
}

// parseProxyParams turns the proxy query string into processing parameters.
//
// It accepts a narrower set than delivery does — no crop, rotation or colour
// adjustment — because the proxy exists to re-encode somebody else's image at a
// sane size, not to be a general-purpose editor pointed at third-party CDNs.
//
// Two defaults that delivery does not apply:
//
//   - with neither w nor h given, width is capped at PROXY_MAX_WIDTH so that a
//     cache miss on a full-resolution original does not push a huge file to the
//     browser. Height stays unset so libvips scales proportionally, never crops.
//   - quality defaults lower than delivery's, because these images come from
//     external CDNs and are not archival.
func (h *Handler) parseProxyParams(query url.Values, extFormat string) (*processor.ProcessingParams, *paramError) {
	params, perr := h.parseSizeAndEncoding(query, extFormat)
	if perr != nil {
		return nil, perr
	}

	if params.Width == 0 && params.Height == 0 {
		params.Width = envPositiveInt("PROXY_MAX_WIDTH", defaultProxyMaxWidth, 0)
	}
	if params.Quality == 0 {
		params.Quality = envPositiveInt("PROXY_DEFAULT_QUALITY", defaultProxyQuality, maxQuality)
	}

	return params, nil
}

// envPositiveInt reads a positive integer override from the environment,
// falling back to fallback when it is unset, unparseable, or outside
// (0, maxValue]. A maxValue of 0 means "no upper bound".
func envPositiveInt(name string, fallback, maxValue int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 || (maxValue > 0 && v > maxValue) {
		return fallback
	}
	return v
}

// buildProxyCachedMetadata describes proxied bytes served from the LRU cache.
//
// CreatedAt is a fixed epoch rather than time.Now(): cacheKey is already a
// content hash of (url, format, w, h, q, fit), so any real timestamp would be
// arbitrary — and a moving one changes the ETag on every response (base.go
// folds CreatedAt.Unix() into it), which defeats conditional GETs at the CDN
// edge.
func (h *Handler) buildProxyCachedMetadata(cacheKey, format string, size int) *storage.ImageMetadata {
	return &storage.ImageMetadata{
		ID:          cacheKey,
		ContentType: h.imageProcessor.GetContentType(format),
		Format:      format,
		Size:        int64(size),
		CreatedAt:   time.Unix(0, 0),
		MaxAge:      proxyMaxAge,
		SMaxAge:     proxySMaxAge,
	}
}

// fetchAndProcessRemote downloads an external image and re-encodes it. It is
// the body shared by every request that collapsed onto the same cache key.
//
// Its contexts come from context.Background(), not the request's: the work is
// shared, so one client hanging up must not cancel the fetch the others are
// still waiting on.
//
// Which failures get negative-cached is a deliberate distinction. A dead link
// (404/410), a non-image response or an oversized body are stable properties of
// the URL and are remembered, so a crawler hammering the same bad URL does not
// cost a fetch every time. Timeouts, connection errors, upstream 403/429/5xx and
// processing failures are NOT remembered: they can be transient, and caching
// them would keep serving an error after the cause is gone.
func (h *Handler) fetchAndProcessRemote(rawURL, cacheKey string, params *processor.ProcessingParams) (*deliveryResult, error) {
	// Re-check transform cache: a sibling request may have just populated it
	// while this goroutine was queued behind sf.Do's internal lock.
	if cachedData, found := h.imageProcessor.GetFromCache(cacheKey); found {
		return &deliveryResult{
			data: cachedData,
			meta: h.buildProxyCachedMetadata(cacheKey, params.Format, len(cachedData)),
		}, nil
	}

	src, err := h.fetchRemoteSource(rawURL)
	if err != nil {
		return nil, err
	}

	m := metrics.Default()

	// Processing failures are not negative-cached: unlike a dead link or
	// a non-image response, they're not a stable property of the URL
	// (could be a transient libvips/memory hiccup), so retrying on the
	// next request is the right default. Duration (semaphore_wait +
	// transform) is recorded inside Process() itself — vips_processor.go.
	processCtx, processCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer processCancel()
	processedImage, err := h.imageProcessor.Process(processCtx, bytes.NewReader(src.body), params, cacheKey)
	if err != nil {
		m.ImageProcessingTotal.WithLabelValues(src.inputLabel, params.Format, "error").Inc()
		logger.Warn().Err(err).Str("url", rawURL).Msg("Failed to process proxy image")
		return nil, processFailure(err)
	}
	m.ImageProcessingTotal.WithLabelValues(src.inputLabel, params.Format, "success").Inc()
	defer func() { _ = processedImage.Data.Close() }()
	data, err := processedBytes(processedImage)
	if err != nil {
		logger.Error().Err(err).Str("url", rawURL).Msg("Failed to read processed proxy image")
		return nil, &fetchError{http.StatusInternalServerError, "PROCESSING_FAILED", "Failed to read processed image"}
	}

	meta := &storage.ImageMetadata{
		ID:          cacheKey,
		Format:      processedImage.Metadata.Format,
		Size:        processedImage.Metadata.Size,
		Width:       processedImage.Metadata.Width,
		Height:      processedImage.Metadata.Height,
		ContentType: processedImage.Metadata.ContentType,
		// Stable epoch, not processedImage.Metadata.CreatedAt (time.Now()):
		// see the cache-hit branch above — the same cacheKey must always
		// produce the same ETag, whether served from cold processing or a
		// warm LRU hit.
		CreatedAt: time.Unix(0, 0),
		// Proxy responses get long CDN TTLs; no per-request override.
		MaxAge:  proxyMaxAge,
		SMaxAge: proxySMaxAge,
	}
	if meta.ContentType == "" {
		meta.ContentType = h.imageProcessor.GetContentType(meta.Format)
	}
	return &deliveryResult{data: data, meta: meta}, nil
}

type proxySource struct {
	body       []byte
	inputLabel string
}

// fetchRemoteSource returns the original upstream bytes for rawURL, hitting the
// short-lived source LRU first and deduplicating concurrent fetches across
// different output widths via proxySourceSF.
func (h *Handler) fetchRemoteSource(rawURL string) (*proxySource, error) {
	if src, ok := h.getProxySource(rawURL); ok {
		return src, nil
	}

	failureKey := proxyFailureKey(rawURL)
	if fe, found := h.recallFailure(failureKey); found {
		return nil, fe
	}

	val, err, _ := h.proxySourceSF.Do(rawURL, func() (any, error) {
		if src, ok := h.getProxySource(rawURL); ok {
			return src, nil
		}
		if fe, found := h.recallFailure(failureKey); found {
			return nil, fe
		}

		m := metrics.Default()

		// The allowlist travels with the context so that it survives a redirect:
		// the check in resolveProxyTarget only ever sees the first hop, and an
		// allowed host answering with a Location elsewhere would otherwise turn
		// the proxy into an open image relay (and poison the LRU under a cache
		// key derived from the allowed URL).
		fetchCtx, fetchCancel := context.WithTimeout(
			httputil.WithHostAllowlist(context.Background(), cachedProxyAllowedHosts()),
			10*time.Second,
		)
		defer fetchCancel()
		fetchReq, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			logger.Error().Err(err).Str("url", rawURL).Msg("Failed to build proxy fetch request")
			return nil, &fetchError{http.StatusBadRequest, "INVALID_URL", "Could not build request for url"}
		}
		fetchReq.Header.Set("User-Agent", "falco-proxy/1.0")

		// "fetch" is observed once, below, only on a successful read of the
		// full body — mixing in fast failures (bad host, connection refused)
		// would skew the histogram toward looking artificially fast and
		// defeat its purpose: telling "the CDN is slow" apart from "there's
		// a queue" (see the semaphore_wait metric in vips_processor.go).
		fetchStart := time.Now()
		resp, err := h.httpClient.Do(fetchReq)
		if err != nil {
			logger.Warn().Err(err).Str("url", rawURL).Msg("Proxy fetch failed")
			return nil, classifyFetchNetworkError(err, "Failed to fetch external image")
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			logger.Warn().Int("status", resp.StatusCode).Str("url", rawURL).Msg("Proxy upstream non-2xx")
			fe, cacheNegative := mapUpstreamStatusError(resp.StatusCode)
			if cacheNegative {
				h.rememberFailure(failureKey, fe)
			}
			return nil, fe
		}

		// A raster image only: SVG is image/* too, and is script-capable.
		ct := resp.Header.Get("Content-Type")
		if !utils.IsImageContentType(ct) {
			logger.Warn().Str("content_type", ct).Str("url", rawURL).Msg("Proxy upstream returned non-image content type")
			fe := &fetchError{http.StatusUnsupportedMediaType, "NOT_AN_IMAGE", "Upstream did not return an image"}
			h.rememberFailure(failureKey, fe)
			return nil, fe
		}
		inputLabel := proxyInputLabel(ct)

		limitedBody := io.LimitReader(resp.Body, proxyMaxBodyBytes+1)
		bodyBytes, err := io.ReadAll(limitedBody)
		if err != nil {
			logger.Error().Err(err).Str("url", rawURL).Msg("Failed to read proxy response body")
			return nil, classifyFetchNetworkError(err, "Failed to read external image")
		}
		m.ImageProcessingDuration.WithLabelValues("fetch").Observe(time.Since(fetchStart).Seconds())
		if int64(len(bodyBytes)) > proxyMaxBodyBytes {
			fe := &fetchError{http.StatusRequestEntityTooLarge, "IMAGE_TOO_LARGE", "External image exceeds maximum allowed size"}
			h.rememberFailure(failureKey, fe)
			return nil, fe
		}

		h.putProxySource(rawURL, inputLabel, bodyBytes)
		return &proxySource{body: bodyBytes, inputLabel: inputLabel}, nil
	})
	if err != nil {
		return nil, err
	}
	return val.(*proxySource), nil
}

func (h *Handler) getProxySource(rawURL string) (*proxySource, bool) {
	if h.proxySourceCache == nil {
		return nil, false
	}
	raw, found := h.proxySourceCache.Get(proxySourceCacheKey(rawURL))
	if !found {
		return nil, false
	}
	return decodeProxySource(raw)
}

func (h *Handler) putProxySource(rawURL, inputLabel string, body []byte) {
	if h.proxySourceCache == nil {
		return
	}
	encoded, ok := encodeProxySource(inputLabel, body)
	if !ok {
		return
	}
	ttl := proxySourceCacheTTL
	if h.config != nil && h.config.Cache.TTLHrs > 0 {
		ttl = min(h.config.GetCacheTTL(), proxySourceCacheTTL)
	}
	_ = h.proxySourceCache.Set(proxySourceCacheKey(rawURL), encoded, ttl)
}

func proxySourceCacheKey(rawURL string) string {
	return cacheObjectKey(proxyNamespace+"src", rawURL)
}

func encodeProxySource(inputLabel string, body []byte) ([]byte, bool) {
	if len(inputLabel) > 255 {
		return nil, false
	}
	out := make([]byte, 1+len(inputLabel)+len(body))
	out[0] = byte(len(inputLabel))
	copy(out[1:], inputLabel)
	copy(out[1+len(inputLabel):], body)
	return out, true
}

func decodeProxySource(raw []byte) (*proxySource, bool) {
	if len(raw) < 1 {
		return nil, false
	}
	labelLen := int(raw[0])
	if len(raw) < 1+labelLen {
		return nil, false
	}
	return &proxySource{
		inputLabel: string(raw[1 : 1+labelLen]),
		body:       raw[1+labelLen:],
	}, true
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func classifyFetchNetworkError(err error, fallbackMsg string) *fetchError {
	if isTimeoutError(err) {
		return &fetchError{http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "Upstream request timed out"}
	}
	return &fetchError{http.StatusBadGateway, "FETCH_FAILED", fallbackMsg}
}

func mapUpstreamStatusError(statusCode int) (fe *fetchError, cacheNegative bool) {
	switch statusCode {
	case http.StatusNotFound, http.StatusGone:
		return &fetchError{http.StatusNotFound, "UPSTREAM_NOT_FOUND", "External image not found"}, true
	case http.StatusForbidden, http.StatusUnauthorized:
		return &fetchError{http.StatusForbidden, "UPSTREAM_FORBIDDEN", "Upstream denied access to external image"}, false
	case http.StatusTooManyRequests:
		return &fetchError{http.StatusTooManyRequests, "UPSTREAM_RATE_LIMITED", "Upstream rate limited external image request"}, false
	case http.StatusGatewayTimeout:
		return &fetchError{http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "Upstream timed out"}, false
	default:
		if statusCode >= 500 {
			return &fetchError{http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream returned a 5xx status"}, false
		}
		return &fetchError{http.StatusBadGateway, "UPSTREAM_ERROR", "Upstream returned a non-2xx status"}, false
	}
}

// proxyInputLabel maps an upstream Content-Type onto a bounded metric label.
// The header is chosen by a third party, and using it raw as a Prometheus label
// would let any allowlisted host mint a new time series per response.
func proxyInputLabel(contentType string) string {
	mediaType, _, _ := strings.Cut(strings.ToLower(contentType), ";")
	switch strings.TrimSpace(mediaType) {
	case "image/jpeg", "image/jpg":
		return "jpeg"
	case "image/png":
		return "png"
	case "image/webp":
		return "webp"
	case "image/gif":
		return "gif"
	case "image/avif":
		return "avif"
	case "image/heic", "image/heif":
		return "heic"
	default:
		return "other"
	}
}
