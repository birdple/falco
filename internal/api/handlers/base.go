package handlers

import (
	"bytes"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	apimw "github.com/birdple/falco/internal/api/middleware"
	"github.com/birdple/falco/internal/api/types"
	"github.com/birdple/falco/internal/cache"
	"github.com/birdple/falco/internal/config"
	"github.com/birdple/falco/internal/jsonx"
	"github.com/birdple/falco/internal/pkg/hashutil"
	"github.com/birdple/falco/internal/pkg/httputil"
	"github.com/birdple/falco/internal/pkg/logger"
	"github.com/birdple/falco/internal/processor"
	"github.com/birdple/falco/internal/storage"
	"github.com/birdple/falco/internal/telemetry"
)

// negativeCacheSize / negativeCacheCleanup size the small side-cache used to
// remember recent upstream fetch failures (see rememberProxyFailure). Entries
// are a few dozen bytes each, so this cap is generous headroom, not a real
// memory concern.
const (
	negativeCacheSize     = 2 * 1024 * 1024
	negativeCacheCleanup  = 5 * time.Minute
	proxyNegativeCacheTTL = 3 * time.Minute

	// proxySourceCache caps how many fetched upstream originals stay in RAM
	// so responsive widths (64/128/256/384/640) for the same URL share one
	// external CDN fetch.
	proxySourceCacheMinSize     = 16 * 1024 * 1024
	proxySourceCacheMaxSize     = 64 * 1024 * 1024
	proxySourceCacheDefaultSize = 32 * 1024 * 1024
	proxySourceCacheCleanup     = 2 * time.Minute
	proxySourceCacheTTL         = 5 * time.Minute
)

// Handler contains dependencies for all API handlers
type Handler struct {
	config          *config.Config
	storage         storage.StorageBackend
	storageRegistry *storage.Registry
	imageProcessor  processor.ImageProcessor
	startTime       time.Time
	httpClient      *http.Client
	admission       *admissionController

	// sf deduplicates concurrent fetch-and-process work that shares a cache
	// key (proxy and delivery): N requests for the same cold image pay for one
	// fetch, decode and encode.
	sf flightGroup

	// proxySourceSF deduplicates concurrent upstream fetches for the same raw
	// URL across different output widths/formats.
	proxySourceSF flightGroup

	// negativeCache remembers recent upstream fetch failures (dead links,
	// non-2xx, non-image content-type) so a broken URL isn't re-fetched on
	// every single request. Separate from imageProcessor's image cache:
	// different eviction/size semantics, and entries here are tiny.
	negativeCache *cache.LRUCache

	// proxySourceCache caches fetched upstream original image bytes briefly
	// (bounded by config.Cache) so responsive width variants don't re-fetch
	// the same external CDN asset. Nil when caching is disabled.
	proxySourceCache *cache.LRUCache
}

// NewHandler creates a new handler instance
func NewHandler(
	cfg *config.Config,
	storageBackend storage.StorageBackend,
	imageProc processor.ImageProcessor,
	startTime time.Time,
) *Handler {
	return &Handler{
		config:           cfg,
		storage:          storageBackend,
		imageProcessor:   imageProc,
		startTime:        startTime,
		httpClient:       newOutboundClient(),
		admission:        newAdmissionController(cfg),
		negativeCache:    cache.NewLRUCache(negativeCacheSize, negativeCacheCleanup),
		proxySourceCache: newProxySourceCache(cfg),
	}
}

func newProxySourceCache(cfg *config.Config) *cache.LRUCache {
	if cfg == nil || !cfg.CacheEnabled() {
		return nil
	}
	size := int64(proxySourceCacheDefaultSize)
	if cfg.Cache.SizeMB > 0 {
		size = min(max(cfg.GetCacheSizeBytes()/4, proxySourceCacheMinSize), proxySourceCacheMaxSize)
	}
	return cache.NewLRUCache(size, proxySourceCacheCleanup)
}

// newOutboundClient is the client for proxy, watermark and upload-by-URL
// fetches: the SSRF-guarded client, with its transport traced so an outbound
// fetch shows up as a child span of the request that caused it.
func newOutboundClient() *http.Client {
	client := httputil.NewSafeHTTPClient(outboundFetchTimeout)
	client.Transport = telemetry.WrapTransport(client.Transport)
	return client
}

// outboundFetchTimeout bounds every outbound fetch end to end.
const outboundFetchTimeout = 30 * time.Second

// Close stops the handler's background work.
func (h *Handler) Close() {
	if h.negativeCache != nil {
		h.negativeCache.Stop()
	}
	if h.proxySourceCache != nil {
		h.proxySourceCache.Stop()
	}
}

// SetRegistry sets the storage registry for multi-backend support.
func (h *Handler) SetRegistry(r *storage.Registry) {
	h.storageRegistry = r
}

// sendError sends a JSON error response. Logs at a level based on statusCode:
//   - 5xx -> Error
//   - 4xx -> Warn
//   - other -> Info
//
// Callers should NOT log the same error before calling sendError; this is the
// single place where the API error response is recorded.
func (h *Handler) sendError(w http.ResponseWriter, statusCode int, code, message string) {
	if statusCode == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	response := types.ErrorResponse{
		Success: false,
		Error: &types.APIError{
			Code:    code,
			Message: message,
		},
	}
	// An error is never cacheable: without this a CDN may keep a 404 for an
	// image that is uploaded a moment later.
	w.Header().Set("Cache-Control", "no-store")

	event := logger.Info()
	switch {
	case statusCode >= 500:
		event = logger.Error()
	case statusCode >= 400:
		event = logger.Warn()
	}
	event.
		Str("error_code", code).
		Int("status_code", statusCode).
		Str("error_message", message).
		Msg("API error response")

	writeJSON(w, statusCode, response)
}

// writeJSON marshals v and sends it with the requested status.
//
// It marshals BEFORE touching the ResponseWriter on purpose: if the marshal
// fails there is still time to answer an honest 500, whereas a streaming encoder
// would already have sent a 200 with a body cut off halfway.
//
// Uses encoding/json/v2's defaults, which do not escape &, < or >. That is a
// change in bytes from v1 but not in meaning: every consumer goes through a JSON
// parser and none of them drop the raw response into HTML.
func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	data, err := jsonv2.Marshal(v)
	if err != nil {
		logger.Error().Err(err).Int("status_code", statusCode).Msg("Failed to marshal JSON response")
		http.Error(w, `{"success":false,"error":{"code":"ENCODING_ERROR","message":"Failed to encode response"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if _, err := w.Write(data); err != nil {
		logger.Error().Err(err).Msg("Failed to write JSON response body")
	}
}

// fetchError is a failure with the HTTP response it maps to: status, API code
// and message. Helpers that do I/O return it instead of writing the response
// themselves.
//
// That matters most inside a singleflight closure: when several requests block
// on the same in-flight key, only one goroutine runs the closure; every caller
// gets this error back and sends its own response to its own ResponseWriter —
// sendError is deliberately NOT called from inside the closure.
type fetchError struct {
	status  int
	code    string
	message string
}

func (e *fetchError) Error() string { return e.message }

// negativeCacheEntry is the JSON payload stored in Handler.negativeCache.
type negativeCacheEntry struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// rememberFailure records a fetchError under key for proxyNegativeCacheTTL.
// Marshal failure is intentionally swallowed — negative caching is a
// best-effort optimization, never a correctness requirement.
func (h *Handler) rememberFailure(key string, fe *fetchError) {
	data, err := jsonv2.Marshal(negativeCacheEntry{Status: fe.status, Code: fe.code, Message: fe.message}, jsonx.Wire)
	if err != nil {
		return
	}
	_ = h.negativeCache.Set("neg:"+key, data, proxyNegativeCacheTTL)
}

// recallFailure returns a previously remembered fetchError for key, if any
// entry is still within its TTL.
func (h *Handler) recallFailure(key string) (*fetchError, bool) {
	data, found := h.negativeCache.Get("neg:" + key)
	if !found {
		return nil, false
	}
	var entry negativeCacheEntry
	if err := jsonv2.Unmarshal(data, &entry, jsonx.Wire); err != nil {
		return nil, false
	}
	return &fetchError{status: entry.Status, code: entry.Code, message: entry.Message}, true
}

// dropOriginVary removes the Origin token from the Vary response header,
// leaving every other token untouched.
//
// The CORS middleware adds `Vary: Origin` to every response it handles, but
// the delivery and proxy paths overwrite Access-Control-Allow-Origin with a
// literal `*` regardless of who asked (see serveImage). The bytes and the
// headers are therefore identical for every Origin, so advertising the
// variance only shards downstream caches over a variant that never differs.
//
// Only tokens already present when the handler runs are rewritten. The
// compression middleware appends `Vary: Accept-Encoding` later, from
// WriteHeader, so its token is added after this runs and survives.
func dropOriginVary(w http.ResponseWriter) {
	values := w.Header().Values("Vary")
	if len(values) == 0 {
		return
	}

	kept := make([]string, 0, len(values))
	for _, value := range values {
		for token := range strings.SplitSeq(value, ",") {
			token = strings.TrimSpace(token)
			if token == "" || strings.EqualFold(token, "Origin") {
				continue
			}
			kept = append(kept, token)
		}
	}

	w.Header().Del("Vary")
	for _, token := range kept {
		w.Header().Add("Vary", token)
	}
}

// Rendered validators describe the actual representation, including encoder fallbacks.
func (h *Handler) serveBytes(w http.ResponseWriter, r *http.Request, data []byte, meta *storage.ImageMetadata) {
	out := *meta
	out.ChecksumSHA256 = hashutil.GenerateSHA256(data)
	out.Size = int64(len(data))
	h.serveImage(w, r, bytes.NewReader(data), &out)
}

func representationTag(m *storage.ImageMetadata) string {
	if m.ChecksumSHA256 != "" {
		return `"sha256-` + m.ChecksumSHA256 + `"`
	}
	if m.ETag != "" && !strings.HasPrefix(m.ETag, "W/") {
		return `"` + strings.Trim(m.ETag, `"`) + `"`
	}
	return ""
}

func (h *Handler) imageHeaders(w http.ResponseWriter, r *http.Request, metadata *storage.ImageMetadata) {
	// Content-Type must be set before ServeContent so it doesn't sniff.
	w.Header().Set("Content-Type", metadata.ContentType)

	// Images are public-by-design (HMAC signing protects against tampering, not
	// sharing). Emitting a wildcard ACAO lets cross-origin canvas/snapdom reads
	// work without per-origin CORS allowlisting, matching the proxy path.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	// ...which makes the CORS middleware's `Vary: Origin` a lie: this
	// response is byte-identical for every Origin.
	dropOriginVary(w)

	// Smart cache control based on metadata if available, otherwise defaults from config
	maxAge := h.config.Cache.DefaultMaxAge
	sMaxAge := h.config.Cache.DefaultSMaxAge

	if metadata.MaxAge > 0 {
		maxAge = metadata.MaxAge
	}
	if metadata.SMaxAge > 0 {
		sMaxAge = metadata.SMaxAge
	}

	// Stored objects are mutable, so a shared cache must revalidate regularly.
	// Proxy sources keep their own policy because they are not updated here.
	if strings.HasPrefix(r.URL.Path, "/api/v1/images/") {
		const mutableMaxAge = 300
		maxAge = min(maxAge, mutableMaxAge)
		sMaxAge = min(sMaxAge, mutableMaxAge)
	}
	// A cache must not reuse a signed response past the signature's expiry.
	// The signature has already been verified by the corresponding handler.
	signed := (strings.HasPrefix(r.URL.Path, "/api/v1/images/") && h.config.Security.HMACRequired) ||
		(strings.HasPrefix(r.URL.Path, "/api/v1/proxy/") && h.config.Security.ProxyHMACRequired)
	if signed {
		if exp, err := strconv.ParseInt(r.URL.Query().Get("exp"), 10, 64); err == nil && exp > 0 {
			remaining := exp - time.Now().Unix() - 1
			if remaining <= 0 {
				w.Header().Set("Cache-Control", "no-store")
			} else {
				maxAge = min(maxAge, int(remaining))
				sMaxAge = min(sMaxAge, int(remaining))
			}
		}
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d, s-maxage=%d", maxAge, sMaxAge))
	}

	if etag := representationTag(metadata); etag != "" {
		w.Header().Set("ETag", etag)
	}
	if metadata.CreatedAt.Unix() > 0 {
		w.Header().Set("Last-Modified", metadata.CreatedAt.UTC().Format(http.TimeFormat))
	}
}

func (h *Handler) serveImage(w http.ResponseWriter, r *http.Request, reader io.Reader, metadata *storage.ImageMetadata) {
	h.imageHeaders(w, r, metadata)
	// If the reader is seekable, use http.ServeContent so clients get
	// automatic If-None-Match (304), If-Modified-Since (304), and
	// Range (206) handling. Pass "" as name to skip Content-Type sniffing
	// (already set above).
	if rs, ok := reader.(io.ReadSeeker); ok {
		http.ServeContent(w, r, "", metadata.CreatedAt, rs)
		return
	}

	// The native range path is handled before opening a full stream.
	if metadata.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(metadata.Size, 10))
	}
	if w.Header().Get("Accept-Ranges") == "" {
		w.Header().Set("Accept-Ranges", "none")
	}
	// Conditional requests on the streaming path too (no body transfer on 304),
	// with the same rules ServeContent applies on the seekable one.
	if notModified(r, representationTag(metadata), metadata.CreatedAt) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	if _, err := io.Copy(w, reader); err != nil {
		// Headers are already flushed by io.Copy on first write; we can only log.
		logger.Warn().Err(err).
			Str("image_id", metadata.ID).
			Msg("Failed to stream image body to client")
	}
}

// notModified evaluates If-None-Match and If-Modified-Since for a response
// with the given ETag and modification time.
//
// If-None-Match takes precedence when present (RFC 9110 §13.2.2) and uses weak
// comparison: it may list several tags, carry W/ prefixes, or be "*".
// If-Modified-Since is only consulted without it, at one-second resolution,
// and never for the zero/epoch time that cached renders carry.
func notModified(r *http.Request, etag string, modified time.Time) bool {
	if inm := r.Header.Get("If-None-Match"); inm != "" {
		want := strings.TrimPrefix(etag, "W/")
		for candidate := range strings.SplitSeq(inm, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == "*" || (want != "" && strings.TrimPrefix(candidate, "W/") == want) {
				return true
			}
		}
		return false
	}
	if ims := r.Header.Get("If-Modified-Since"); ims != "" && modified.Unix() > 0 {
		t, err := http.ParseTime(ims)
		return err == nil && !modified.Truncate(time.Second).After(t)
	}
	return false
}

// getStorageBackendScoped resolves a storage backend and enforces scope from the request.
func (h *Handler) getStorageBackendScoped(r *http.Request, storageName, bucket string) (storage.StorageBackend, error) {
	scope := apimw.GetScope(r.Context())

	storageName, bucket, err := h.authorizeBucket(scope, storageName, bucket)
	if err != nil {
		return nil, err
	}
	return h.getStorageBackendWithScope(scope, storageName, bucket)
}

// authorizeBucket canonicalises a (storage, bucket) pair and checks it against
// scope. It is the one place that decides which bucket a request reaches, so
// every handler and /sign — which authorises a URL for later — answer the same
// question the same way.
//
// Names are canonicalised through the registry's aliases BEFORE the check, so
// one bucket is always authorized under one name. Checking the alias instead
// would let the same bucket be reachable under one spelling and refused under
// another, and a scope is configured in registry names — that is what the
// panel and /stats enumerate.
//
// A request that names no bucket at all goes to the default one, and is
// checked as such: skipping the check would let a key scoped to bucket B read,
// write and delete in the default bucket just by leaving ?b= out.
func (h *Handler) authorizeBucket(scope *apimw.APIScope, storageName, bucket string) (string, string, error) {
	storageName = h.canonicalBucket(storageName)
	bucket = h.canonicalBucket(bucket)

	if scope == nil || scope.IsAdmin {
		return storageName, bucket, nil
	}

	effectiveBucket := storageName
	if effectiveBucket == "" {
		effectiveBucket = bucket
	}
	if effectiveBucket == "" {
		effectiveBucket = h.defaultBucketName()
	}
	if !scope.CanAccessBucket(effectiveBucket) {
		return "", "", fmt.Errorf("access denied to bucket %q", effectiveBucket)
	}

	// Enforce bucket-level access for the provider bucket override
	if bucket != "" && !scope.CanAccessBucket(bucket) {
		return "", "", fmt.Errorf("access denied to bucket %q", bucket)
	}

	return storageName, bucket, nil
}

// backendNamespace names the backend a (storage, bucket) pair resolves to, for
// keys that must not be shared between buckets: the transform cache, the
// singleflight that shares fetches, and the watermark cache.
//
// The storage key alone is not enough. "avatar" in bucket A and "avatar" in
// bucket B are different objects, and keying the cache (and the singleflight
// that shares fetches) on "avatar" served one tenant's image to another and let
// either pre-warm the other's variants.
//
// It mirrors getStorageBackendWithScope: a named backend, optionally switched
// to a remote bucket; a ?b= that is a registry name; a ?b= that switches the
// default backend's remote bucket; or the default.
func (h *Handler) backendNamespace(storageName, bucket string) string {
	storageName = h.canonicalBucket(storageName)
	bucket = h.canonicalBucket(bucket)

	switch {
	case storageName != "" && bucket != "":
		return storageName + "/" + bucket
	case storageName != "":
		return storageName
	case bucket != "" && h.isRegistryBucket(bucket):
		return bucket
	case bucket != "":
		return h.defaultBucketName() + "/" + bucket
	default:
		return h.defaultBucketName()
	}
}

// cacheObjectKey is the object key handed to the processor's cache API for a
// storage key in a backend namespace. NUL cannot appear in either part.
func cacheObjectKey(namespace, storageKey string) string {
	return namespace + "\x00" + storageKey
}

// isRegistryBucket reports whether name is a registered backend.
func (h *Handler) isRegistryBucket(name string) bool {
	if h.storageRegistry == nil {
		return false
	}
	_, err := h.storageRegistry.Get(name)
	return err == nil
}

// defaultBucketName is the registry name requests without ?b= or ?storage= go
// to.
func (h *Handler) defaultBucketName() string {
	if h.storageRegistry != nil {
		if name := h.storageRegistry.DefaultName(); name != "" {
			return name
		}
	}
	return h.config.Storage.Default
}

// canonicalBucket maps a caller-supplied bucket name onto the registry name it
// stands for. Names that are neither a bucket nor a declared alias come back
// unchanged, for getStorageBackendWithScope to accept or refuse.
//
// An empty name stays empty: it means "whatever the default is", and resolving
// it to the default's name here would make the scope check treat an unnamed
// request as an explicit one.
func (h *Handler) canonicalBucket(name string) string {
	if name == "" || h.storageRegistry == nil {
		return name
	}
	return h.storageRegistry.Canonical(name)
}

// sendStorageBackendError maps a getStorageBackendScoped failure onto the right
// response: a bucket the key may not touch is a 403; a bucket that does not
// exist is a 400, not a scope problem.
func (h *Handler) sendStorageBackendError(w http.ResponseWriter, err error) {
	if errors.Is(err, storage.ErrBucketNotHonoured) || errors.Is(err, storage.ErrBackendNotFound) {
		h.sendError(w, http.StatusBadRequest, "UNKNOWN_BUCKET", err.Error())
		return
	}
	h.sendError(w, http.StatusForbidden, "ACCESS_DENIED", err.Error())
}

// ownershipError is checkOwnership's refusal: the caller may not mutate the
// object. Any other error it returns comes from the backend and says nothing
// about the caller.
type ownershipError struct{ reason string }

func (e *ownershipError) Error() string { return e.reason }

// checkOwnership verifies that the authenticated caller is allowed to mutate
// the object at `key` in `backend`. Rules:
//
//   - Admin-scoped keys (scope == nil || scope.IsAdmin) always pass.
//   - Otherwise the caller MUST present X-Owner-Id and it MUST match the
//     object's stored owner-id metadata.
//   - Objects with an empty stored owner-id are legacy (uploaded before
//     owner tracking). They are treated as immutable for scoped keys —
//     only admin keys may mutate them. This is fail-closed: we do not
//     allow any caller to "claim" a legacy image by supplying a matching
//     empty header.
//
// Returns nil on allow, an error describing the denial reason otherwise.
// Missing keys return storage.ErrImageNotFound so callers can distinguish
// "not found" from "forbidden" and map to the correct HTTP status.
func (h *Handler) checkOwnership(r *http.Request, backend storage.StorageBackend, key string) error {
	scope := apimw.GetScope(r.Context())
	if scope == nil || scope.IsAdmin {
		return nil
	}

	metadata, err := backend.Stat(r.Context(), key)
	if err != nil {
		return err
	}

	return verifyOwner(r, key, metadata)
}

func verifyOwner(r *http.Request, key string, metadata *storage.ImageMetadata) error {
	scope := apimw.GetScope(r.Context())
	if scope == nil || scope.IsAdmin {
		return nil
	}
	storedOwner := ""
	if metadata != nil {
		storedOwner = metadata.OwnerID
	}

	callerOwner := r.Header.Get("X-Owner-Id")

	if storedOwner == "" {
		// Legacy / unowned object — only admin may mutate, and admin is
		// already handled above. Deny for scoped callers regardless of what
		// header they send.
		logger.Warn().
			Str("key", key).
			Str("key_name", scope.KeyName).
			Msg("Denied mutation of legacy (unowned) image by scoped key")
		return &ownershipError{"image has no recorded owner; admin scope required"}
	}

	if callerOwner == "" {
		return &ownershipError{"X-Owner-Id header is required"}
	}
	if callerOwner != storedOwner {
		logger.Warn().
			Str("key", key).
			Str("key_name", scope.KeyName).
			Msg("Owner mismatch on mutation attempt")
		return &ownershipError{"caller is not the owner of this image"}
	}
	return nil
}

// defaultStorageType returns the configured type of the default storage bucket
// for use in Prometheus metric labels.
func (h *Handler) defaultStorageType() string {
	if h.config.Storage.Default != "" {
		if b, ok := h.config.Storage.Buckets[h.config.Storage.Default]; ok && b.Type != "" {
			return b.Type
		}
	}
	return "unknown"
}

// getStorageBackendWithScope is the internal resolver. It answers which backend
// the bytes of this request go to, in three steps, in this order:
//
//  1. The name is a registered bucket (or a declared alias for one): use that
//     backend. This is what `?b=` means to a caller, and it is exact.
//  2. The resolved backend can genuinely switch to a remote bucket of that
//     name (S3, and R2 through it): use the switched backend, after checking
//     the switch actually happened.
//  3. Neither: refuse with storage.ErrBucketNotHonoured.
//
// Step 3 is the one that matters. WithBucket returns a backend, not an error,
// and the circuit-breaker wrapper implements it for every backend by handing
// back itself when the one underneath cannot switch: the type assertion in
// step 2 always passes, so the switch has to be checked for real. Falling back
// to the default bucket is not an option: a caller that named a destination
// cannot get a 201 from another one. A name that has to keep working without
// being a bucket is declared as an alias (Registry.RegisterAlias).
func (h *Handler) getStorageBackendWithScope(scope *apimw.APIScope, storageName, bucket string) (storage.StorageBackend, error) {
	var backend storage.StorageBackend

	if h.storageRegistry != nil && storageName != "" {
		b, err := h.storageRegistry.Get(storageName)
		if err != nil {
			return nil, err
		}
		backend = b
	} else if h.storageRegistry != nil {
		backend = h.storageRegistry.Default()
	} else {
		backend = h.storage
	}

	if bucket == "" {
		return backend, nil
	}

	// Step 1. Only when no explicit `?storage=` was given: `?storage=X&b=Y`
	// means "backend X, remote bucket Y", and honouring Y as a backend name
	// would silently discard X.
	if storageName == "" && h.storageRegistry != nil {
		if b, err := h.storageRegistry.Get(bucket); err == nil {
			return b, nil
		}
	}

	// Step 2.
	if bucketAware, ok := backend.(storage.BucketAware); ok {
		switched := bucketAware.WithBucket(bucket)
		if current, ok := switched.(storage.BucketAware); ok && current.GetCurrentBucket() == bucket {
			return switched, nil
		}
	}

	// Step 3.
	keyName := ""
	if scope != nil {
		keyName = scope.KeyName
	}
	logger.Warn().
		Str("requested_bucket", bucket).
		Str("storage", storageName).
		Str("key_name", keyName).
		Str("backend", h.defaultStorageType()).
		Msg("Refused a request naming a bucket that is neither registered nor reachable")

	return nil, fmt.Errorf(
		"%w: %q is not a configured bucket or alias, and the backend cannot switch to it",
		storage.ErrBucketNotHonoured, bucket,
	)
}
