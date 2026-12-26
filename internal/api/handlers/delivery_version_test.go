package handlers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/birdple/falco/internal/cache"
	"github.com/birdple/falco/internal/pkg/hashutil"
	"github.com/birdple/falco/internal/processor"
	"github.com/birdple/falco/internal/storage"
)

// A read snapshots the current version and can be paused across a replacement.
type versionStore struct {
	storage.StorageBackend
	current             atomic.Pointer[[]byte]
	total, active, peak atomic.Int64
	gate                chan struct{}
}

func (s *versionStore) Stat(context.Context, string) (*storage.ImageMetadata, error) {
	return versionMeta(*s.current.Load()), nil
}
func versionMeta(data []byte) *storage.ImageMetadata {
	return &storage.ImageMetadata{ContentType: "image/png", Format: "png", Size: int64(len(data)), ChecksumSHA256: hashutil.GenerateSHA256(data)}
}

type versionReader struct {
	io.Reader
	store *versionStore
	ctx   context.Context
	gate  chan struct{}
}

func (r *versionReader) Read(p []byte) (int, error) {
	if r.gate != nil {
		select {
		case <-r.gate:
			r.gate = nil
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		}
	}
	return r.Reader.Read(p)
}
func (r *versionReader) Close() error { r.store.active.Add(-1); return nil }
func (s *versionStore) Retrieve(ctx context.Context, key string) (io.ReadCloser, *storage.ImageMetadata, error) {
	data := *s.current.Load()
	n := s.active.Add(1)
	for peak := s.peak.Load(); peak < n; peak = s.peak.Load() {
		if s.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	gate := s.gate
	s.total.Add(1)
	return &versionReader{bytes.NewReader(data), s, ctx, gate}, versionMeta(data), nil
}

func versionHandler(t *testing.T) (*Handler, *versionStore, http.Handler) {
	t.Helper()
	h := scopeHandler(t)
	t.Cleanup(h.Close)
	h.config.Processing.MaxDimensions.Width = 4096
	h.config.Processing.MaxDimensions.Height = 4096
	s := &versionStore{gate: make(chan struct{})}
	data := testPNGBytes(t, 128, 128)
	s.current.Store(&data)
	h.storage, h.storageRegistry = s, nil
	c := cache.NewLRUCache(1<<20, time.Minute)
	t.Cleanup(c.Stop)
	h.imageProcessor.(*processor.VipsProcessor).SetCache(c)
	router := deliveryRouter(h)
	router.Head("/api/v1/images/*", h.HandleDelivery)
	return h, s, router
}

func versionGET(ctx context.Context, r http.Handler, q string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/api/v1/images/photo?"+q, nil))
	return w
}

func TestStoredFlightAndReaderBudget(t *testing.T) {
	for _, q := range []string{"f=jpeg", "w=32&f=jpeg", "w=%d&f=jpeg"} {
		t.Run(q, func(t *testing.T) {
			h, s, r := versionHandler(t)
			var wg sync.WaitGroup
			distinct := q == "w=%d&f=jpeg"
			for i := range 32 {
				wg.Go(func() {
					query := q
					if distinct {
						query = fmt.Sprintf(q, i+20)
					}
					w := versionGET(t.Context(), r, query)
					if w.Code != 200 || w.Body.Len() == 0 {
						t.Errorf("unexpected response %d", w.Code)
					}
				})
			}
			want := int64(1)
			if distinct {
				want = int64(h.admission.maxOperations)
			}
			ready := func() bool {
				if distinct {
					return s.active.Load() == want
				}
				h.sf.mu.Lock()
				defer h.sf.mu.Unlock()
				for _, call := range h.sf.calls {
					if call.waiters == 32 {
						return true
					}
				}
				return false
			}
			deadline := time.Now().Add(800 * time.Millisecond)
			for !ready() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			joined := ready()
			close(s.gate)
			wg.Wait()
			require.True(t, joined)
			require.Equal(t, want, s.peak.Load())
			require.Zero(t, s.active.Load())
			if distinct {
				require.Equal(t, int64(32), s.total.Load())
			} else {
				require.Equal(t, int64(1), s.total.Load())
			}
			t.Logf("32 requests, %d original reads, peak %d open streams", s.total.Load(), s.peak.Load())
		})
	}
}

func TestOldRenderCannotRepopulateNewGeneration(t *testing.T) {
	_, s, r := versionHandler(t)
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- versionGET(t.Context(), r, "f=jpeg") }()
	require.Eventually(t, func() bool { return s.total.Load() == 1 }, time.Second, time.Millisecond)
	gate := s.gate
	s.gate = nil
	replacement := testPNGBytes(t, 64, 64)
	s.current.Store(&replacement)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	current := versionGET(ctx, r, "f=jpeg")
	close(gate)
	old := <-first
	require.Equal(t, 200, current.Code)
	require.Equal(t, 200, old.Code)
	require.NotEqual(t, old.Body.Bytes(), current.Body.Bytes())
	require.Equal(t, current.Body.Bytes(), versionGET(t.Context(), r, "f=jpeg").Body.Bytes())
	require.Equal(t, int64(2), s.total.Load())
}

func TestDeliveryCancellationAndMetadataOnly(t *testing.T) {
	_, s, r := versionHandler(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); versionGET(ctx, r, "f=jpeg") }()
	require.Eventually(t, func() bool { return s.active.Load() == 1 }, time.Second, time.Millisecond)
	cancel()
	<-done
	require.Eventually(t, func() bool { return s.active.Load() == 0 }, time.Second, time.Millisecond)
	head := httptest.NewRecorder()
	r.ServeHTTP(head, httptest.NewRequest(http.MethodHead, "/api/v1/images/photo", nil))
	require.Equal(t, 200, head.Code)
	tag := head.Header().Get("ETag")
	require.NotEmpty(t, tag)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/images/photo", nil)
	req.Header.Set("If-None-Match", tag)
	out := httptest.NewRecorder()
	r.ServeHTTP(out, req)
	require.Equal(t, 304, out.Code)
	require.Equal(t, int64(1), s.total.Load())
}

func TestTooLargeSourceNeverOpensStream(t *testing.T) {
	h, s, r := versionHandler(t)
	h.config.Processing.MaxSourceSizeMB = 1
	data := make([]byte, (1<<20)+1)
	s.current.Store(&data)
	require.Equal(t, 422, versionGET(t.Context(), r, "f=jpeg").Code)
	require.Zero(t, s.total.Load())
}
