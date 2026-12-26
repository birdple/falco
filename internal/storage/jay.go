package storage

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/birdple/falco/internal/pkg/logger"
	jayclient "github.com/ivangsm/jay/proto/client"
)

// JayConfig configures a JayStorage backend.
type JayConfig struct {
	Addr      string // native protocol, e.g. "jay:4012"
	AdminAddr string // HTTP for GetStats (same port as S3 API), e.g. "jay:4010"
	TokenID   string
	Secret    string
	Bucket    string
	PoolSize  int
}

// jayClientIface is the minimal surface of jayclient.Client that JayStorage uses.
// It exists solely so tests can swap in a fake.
type jayClientIface interface {
	PutObject(ctx context.Context, bucket, key string, data io.Reader, size int64, opts *jayclient.PutOptions) (*jayclient.PutResult, error)
	GetObject(ctx context.Context, bucket, key string) (*jayclient.GetResult, error)
	GetObjectRange(ctx context.Context, bucket, key string, offset, length int64) (*jayclient.GetResult, error)
	HeadObject(ctx context.Context, bucket, key string) (*jayclient.ObjectInfo, error)
	DeleteObject(ctx context.Context, bucket, key string) error
	ListObjects(ctx context.Context, bucket string, opts *jayclient.ListOptions) (*jayclient.ListResult, error)
	HeadBucket(ctx context.Context, name string) (*jayclient.BucketInfo, error)
	CreateBucket(ctx context.Context, name string) (*jayclient.BucketInfo, error)
	Close() error
}

// JayStorage is a Falco StorageBackend backed by Jay's native protocol.
type JayStorage struct {
	client     jayClientIface
	httpClient *http.Client
	bucket     string
	adminAddr  string // "http://host:port" for stats calls (normalized in NewJayStorage)
	tokenID    string
	tokenSec   string
}

var defaultJayStatsClient = newJayStatsClient()

func newJayStatsClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:        16,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     90 * time.Second,
		},
	}
}

// NewJayStorage dials Jay, ensures the bucket exists, and returns a backend.
//
// Startup is bounded like the S3 and R2 constructors: a jay that accepts the
// TCP connection but never answers the handshake must fail the boot, not hang
// it.
func NewJayStorage(cfg *JayConfig) (*JayStorage, error) {
	if cfg == nil || cfg.Addr == "" || cfg.TokenID == "" || cfg.Secret == "" || cfg.Bucket == "" {
		return nil, fmt.Errorf("%w: jay: addr/token_id/secret/bucket are required", ErrInvalidConfiguration)
	}
	pool := cfg.PoolSize
	if pool <= 0 {
		pool = 4
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c, err := jayclient.Dial(ctx, cfg.Addr, cfg.TokenID, cfg.Secret, jayclient.WithPoolSize(pool))
	if err != nil {
		return nil, fmt.Errorf("jay: dial %s: %w", cfg.Addr, err)
	}

	// Normalize adminAddr: callers may pass "host:port" or "http://host:port"
	admin := cfg.AdminAddr
	if admin != "" && !strings.HasPrefix(admin, "http://") && !strings.HasPrefix(admin, "https://") {
		admin = "http://" + admin
	}

	js := &JayStorage{
		client:     c,
		httpClient: newJayStatsClient(),
		bucket:     cfg.Bucket,
		adminAddr:  admin,
		tokenID:    cfg.TokenID,
		tokenSec:   cfg.Secret,
	}

	// Ensure the bucket exists (idempotent).
	if _, err := c.CreateBucket(ctx, cfg.Bucket); err != nil && !isBucketAlreadyExists(err) {
		// HeadBucket fallback — if CreateBucket says it exists we're fine.
		if _, headErr := c.HeadBucket(ctx, cfg.Bucket); headErr != nil {
			_ = c.Close()
			return nil, fmt.Errorf("jay: ensure bucket %q: create: %w; head: %w", cfg.Bucket, err, headErr)
		}
	}
	return js, nil
}

func isBucketAlreadyExists(err error) bool {
	if err == nil {
		return false
	}
	if je, ok := errors.AsType[*jayclient.Error](err); ok {
		return je.Code == "BucketAlreadyExists" || je.Code == "BucketAlreadyOwnedByYou"
	}
	return false
}

// isJayNotFound reports whether a jay client error means "the object is not
// there". Named for its backend to keep it distinct from the package-level
// IsNotFound, which answers the same question for any backend.
func isJayNotFound(err error) bool {
	if err == nil {
		return false
	}
	if je, ok := errors.AsType[*jayclient.Error](err); ok {
		return je.Code == "NoSuchKey" || je.Code == "NotFound"
	}
	return false
}

// jayError preserves the underlying error while classifying availability failures.
func jayError(err error) error {
	if errors.Is(err, jayclient.ErrServerBusy) {
		return fmt.Errorf("%w: %w", ErrStorageUnavailable, err)
	}
	if je, ok := errors.AsType[*jayclient.Error](err); ok {
		switch je.Code {
		case "RateLimitExceeded":
			return fmt.Errorf("%w: %w: %w", ErrStorageUnavailable, ErrRateLimited, err)
		case "ServerBusy", "NoSuchBucket", "ObjectUnavailable":
			return fmt.Errorf("%w: %w", ErrStorageUnavailable, err)
		}
	}
	return err
}

// Store uploads an object.
func (s *JayStorage) Store(ctx context.Context, key string, data io.Reader, metadata *ImageMetadata) error {
	if metadata == nil {
		return errors.New("jay: nil metadata")
	}
	metadata.StorageKey = key
	if metadata.CreatedAt.IsZero() {
		metadata.CreatedAt = time.Now().UTC()
	}
	opts := &jayclient.PutOptions{
		ContentType: metadata.ContentType,
		Metadata:    metaToMap(metadata),
		// The native SHA-256 already identifies the bytes for delivery.
		SkipETag: true,
	}
	res, err := s.client.PutObject(ctx, s.bucket, key, data, metadata.Size, opts)
	if err != nil {
		return fmt.Errorf("jay: put %s: %w", key, jayError(err))
	}
	metadata.ETag = res.ETag
	metadata.ChecksumSHA256 = res.ChecksumSHA256
	return nil
}

// Retrieve downloads an object and reconstructs metadata from Jay headers.
func (s *JayStorage) Retrieve(ctx context.Context, key string) (io.ReadCloser, *ImageMetadata, error) {
	res, err := s.client.GetObject(ctx, s.bucket, key)
	if err != nil {
		if isJayNotFound(err) {
			return nil, nil, ErrImageNotFound
		}
		return nil, nil, fmt.Errorf("jay: get %s: %w", key, jayError(err))
	}
	return res.Body, jayObjectMetadata(key, &res.ObjectInfo), nil
}

// RetrieveRange streams a range while returning metadata for the whole object.
func (s *JayStorage) RetrieveRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, *ImageMetadata, error) {
	res, err := s.client.GetObjectRange(ctx, s.bucket, key, offset, length)
	if err != nil {
		if isJayNotFound(err) {
			return nil, nil, ErrImageNotFound
		}
		if jayclient.IsUnknownOp(err) {
			return nil, nil, fmt.Errorf("%w: %w", ErrUnsupportedOperation, err)
		}
		return nil, nil, fmt.Errorf("jay: range %s: %w", key, jayError(err))
	}
	return res.Body, jayObjectMetadata(key, &res.ObjectInfo), nil
}

func jayObjectMetadata(key string, info *jayclient.ObjectInfo) *ImageMetadata {
	meta := mapToMeta(info.Metadata, info.Size, info.ETag)
	meta.StorageKey = key
	meta.ChecksumSHA256 = info.ChecksumSHA256
	if meta.ContentType == "" {
		meta.ContentType = info.ContentType
	}
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = parseJayTime(info.LastModified, key)
	}
	return meta
}

// Stat returns an object's metadata via HeadObject, without opening its body.
func (s *JayStorage) Stat(ctx context.Context, key string) (*ImageMetadata, error) {
	info, err := s.client.HeadObject(ctx, s.bucket, key)
	if err != nil {
		if isJayNotFound(err) {
			return nil, ErrImageNotFound
		}
		return nil, fmt.Errorf("jay: head %s: %w", key, jayError(err))
	}
	return jayObjectMetadata(key, info), nil
}

// Close releases the client's connection pool. The client makes it idempotent,
// which matters: the same JayStorage can be reached through more than one
// registry entry (as a bucket and as another bucket's backup target).
func (s *JayStorage) Close(context.Context) error {
	if s.httpClient != nil {
		s.httpClient.CloseIdleConnections()
	}
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}

// Exists checks for presence via HeadObject.
func (s *JayStorage) Exists(ctx context.Context, key string) (bool, error) {
	_, err := s.client.HeadObject(ctx, s.bucket, key)
	if err == nil {
		return true, nil
	}
	if isJayNotFound(err) {
		return false, nil
	}
	return false, fmt.Errorf("jay: head %s: %w", key, jayError(err))
}

// Delete removes an object.
func (s *JayStorage) Delete(ctx context.Context, key string) error {
	if err := s.client.DeleteObject(ctx, s.bucket, key); err != nil {
		if isJayNotFound(err) {
			return ErrImageNotFound
		}
		return fmt.Errorf("jay: delete %s: %w", key, jayError(err))
	}
	return nil
}

// List returns every object under prefix, following jay's pagination. One
// page at a time is ListPage.
//
// Two things stop the walk before the prefix runs out, and both return an
// error rather than the keys gathered so far: MaxFullListingObjects, and a
// cursor that stops advancing. A short slice is an incomplete listing that
// looks complete.
func (s *JayStorage) List(ctx context.Context, prefix string) ([]ListResult, error) {
	var out []ListResult
	cursor := ""
	for {
		page, err := s.ListPage(ctx, ListOptions{Prefix: prefix, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		if len(page.Objects) > MaxFullListingObjects-len(out) {
			return nil, fmt.Errorf("%w: jay: too many objects under %q", ErrListingTooLarge, prefix)
		}
		out = append(out, page.Objects...)
		if !page.IsTruncated {
			return out, nil
		}
		if len(out) >= MaxFullListingObjects {
			return nil, fmt.Errorf("%w: jay: %q holds more than %d objects; list it a page at a time",
				ErrListingTooLarge, prefix, MaxFullListingObjects)
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			// jay says there is more and hands back no way to reach it. Looping
			// on the same cursor would hang the request forever, and stopping
			// quietly would hide that the listing is incomplete — which jay just
			// said it is.
			return nil, fmt.Errorf("jay: listing %q stalled at cursor %q after %d objects: the backend reports more but does not advance",
				prefix, cursor, len(out))
		}
		cursor = page.NextCursor
	}
}

// ListPage returns one page of objects, honouring prefix, delimiter and cursor.
func (s *JayStorage) ListPage(ctx context.Context, opts ListOptions) (*ListPage, error) {
	res, err := s.client.ListObjects(ctx, s.bucket, &jayclient.ListOptions{
		Prefix:     opts.Prefix,
		Delimiter:  opts.Delimiter,
		StartAfter: opts.Cursor,
		MaxKeys:    NormalizeMaxKeys(opts.MaxKeys),
	})
	if err != nil {
		return nil, fmt.Errorf("jay: list %s: %w", opts.Prefix, jayError(err))
	}

	out := &ListPage{
		Objects:        make([]ListResult, 0, len(res.Objects)),
		CommonPrefixes: res.CommonPrefixes,
		NextCursor:     res.NextStartAfter,
		IsTruncated:    res.IsTruncated,
	}
	for _, o := range res.Objects {
		out.Objects = append(out.Objects, ListResult{
			Key:         o.Key,
			Size:        o.Size,
			Modified:    parseJayTime(o.LastModified, o.Key),
			ContentType: o.ContentType,
			ETag:        o.ETag,
		})
	}
	return out, nil
}

// parseJayTime turns jay's timestamp into a time.Time.
//
// jay answers RFC3339 in Get/Head and "2006-01-02T15:04:05Z" in listings; both
// parse as RFC3339. A parse error is logged rather than swallowed: a zero time
// renders as year 1, and a wrong date is worse than a missing one.
func parseJayTime(v, key string) time.Time {
	if v == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		logger.Warn().Str("value", v).Str("key", key).Msg("jay: unparseable LastModified in listing")
		return time.Time{}
	}
	return t
}

// Health pings the bucket via HeadBucket.
func (s *JayStorage) Health(ctx context.Context) error {
	_, err := s.client.HeadBucket(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("jay: unhealthy: %w", jayError(err))
	}
	return nil
}

// GetStats calls the Jay admin HTTP endpoint GET /_stats/{name}.
// Authenticates with the same token used for the native protocol.
func (s *JayStorage) GetStats(ctx context.Context) (*StorageStats, error) {
	if s.adminAddr == "" {
		return nil, fmt.Errorf("%w: jay: stats admin address is not configured", ErrUnsupportedOperation)
	}
	reqURL := strings.TrimRight(s.adminAddr, "/") + "/_stats/" + url.PathEscape(s.bucket)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("jay: stats request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.tokenID+":"+s.tokenSec)

	client := s.httpClient
	if client == nil {
		client = defaultJayStatsClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jay: stats call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("jay: stats http %d: %s", resp.StatusCode, string(b))
	}
	var body struct {
		Bucket         string `json:"bucket"`
		ObjectCount    int64  `json:"object_count"`
		TotalSizeBytes int64  `json:"total_size_bytes"`
	}
	// Plain v2 defaults on purpose, NOT jsonx.Strict: jay is versioned apart
	// from falco, and a new field in its stats response is an additive change.
	// With RejectUnknownMembers that change would break GetStats and, with it,
	// /health.
	if err := jsonv2.UnmarshalRead(resp.Body, &body); err != nil {
		return nil, fmt.Errorf("jay: stats decode: %w", err)
	}
	return &StorageStats{TotalImages: body.ObjectCount, TotalSize: body.TotalSizeBytes}, nil
}

// --- metadata mapping ---

const jayMetaPrefix = "x-amz-meta-"

func metaToMap(m *ImageMetadata) map[string]string {
	out := map[string]string{
		jayMetaPrefix + "id":            m.ID,
		jayMetaPrefix + "original-name": m.OriginalName,
		jayMetaPrefix + "format":        m.Format,
		jayMetaPrefix + "width":         strconv.Itoa(m.Width),
		jayMetaPrefix + "height":        strconv.Itoa(m.Height),
		jayMetaPrefix + "content-type":  m.ContentType,
		jayMetaPrefix + "created-at":    m.CreatedAt.Format(time.RFC3339),
	}
	if m.MaxAge > 0 {
		out[jayMetaPrefix+"maxage"] = strconv.Itoa(m.MaxAge)
	}
	if m.SMaxAge > 0 {
		out[jayMetaPrefix+"smaxage"] = strconv.Itoa(m.SMaxAge)
	}
	if m.OwnerID != "" {
		out[jayMetaPrefix+"owner-id"] = m.OwnerID
	}
	return out
}

func jayMetaValue(m map[string]string, key string) string {
	if v, ok := m[jayMetaPrefix+key]; ok {
		return v
	}
	return m[key]
}

func mapToMeta(m map[string]string, size int64, etag string) *ImageMetadata {
	im := &ImageMetadata{
		ID:           jayMetaValue(m, "id"),
		OriginalName: jayMetaValue(m, "original-name"),
		Format:       jayMetaValue(m, "format"),
		ContentType:  jayMetaValue(m, "content-type"),
		Size:         size,
		ETag:         etag,
		OwnerID:      jayMetaValue(m, "owner-id"),
	}
	if w, err := strconv.Atoi(jayMetaValue(m, "width")); err == nil {
		im.Width = w
	}
	if h, err := strconv.Atoi(jayMetaValue(m, "height")); err == nil {
		im.Height = h
	}
	if ma, err := strconv.Atoi(jayMetaValue(m, "maxage")); err == nil {
		im.MaxAge = ma
	}
	if sm, err := strconv.Atoi(jayMetaValue(m, "smaxage")); err == nil {
		im.SMaxAge = sm
	}
	if t, err := time.Parse(time.RFC3339, jayMetaValue(m, "created-at")); err == nil {
		im.CreatedAt = t
	}
	return im
}
