package handlers

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/birdple/falco/internal/cache"
	"github.com/birdple/falco/internal/config"
	"github.com/birdple/falco/internal/processor"
	"github.com/birdple/falco/internal/storage"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func testPNGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: 180, G: 90, B: 40, A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func newProxyTestHandler(t *testing.T, cacheSizeMB int, rt roundTripFunc) (*Handler, *chi.Mux) {
	t.Helper()
	fs, err := storage.NewFilesystemStorage(t.TempDir())
	require.NoError(t, err)

	cfg := &config.Config{}
	cfg.Cache.SizeMB = cacheSizeMB
	cfg.Cache.TTLHrs = 24
	cfg.Processing.DefaultFormat = "webp"
	cfg.Processing.DefaultQuality = 85
	cfg.Processing.MaxFileSizeMB = 10
	cfg.Processing.MaxDimensions.Width = 4096
	cfg.Processing.MaxDimensions.Height = 4096

	proc := processor.NewVipsProcessor(10, 85, processor.FormatWebP, 4096, 4096)
	if cacheSizeMB > 0 {
		sc := cache.NewShardedCache(int64(cacheSizeMB)*1024*1024, time.Minute)
		t.Cleanup(sc.Stop)
		proc.SetCache(sc)
	}

	h := NewHandler(cfg, fs, proc, time.Now())
	t.Cleanup(h.Close)
	h.httpClient = &http.Client{Transport: rt}

	r := chi.NewRouter()
	r.Get("/api/v1/proxy/*", h.HandleProxy)
	return h, r
}

func TestHandleProxy_UpstreamStatusMappingAndNegativeCache(t *testing.T) {
	cases := []struct {
		name           string
		upstreamStatus int
		upstreamErr    error
		wantStatus     int
		wantCode       string
		wantCached     bool
	}{
		{"404 maps to 404 and is negative-cached", http.StatusNotFound, nil, http.StatusNotFound, "UPSTREAM_NOT_FOUND", true},
		{"410 maps to 404 and is negative-cached", http.StatusGone, nil, http.StatusNotFound, "UPSTREAM_NOT_FOUND", true},
		{"403 maps to 403 and is not negative-cached", http.StatusForbidden, nil, http.StatusForbidden, "UPSTREAM_FORBIDDEN", false},
		{"401 maps to 403 and is not negative-cached", http.StatusUnauthorized, nil, http.StatusForbidden, "UPSTREAM_FORBIDDEN", false},
		{"429 maps to 429 and is not negative-cached", http.StatusTooManyRequests, nil, http.StatusTooManyRequests, "UPSTREAM_RATE_LIMITED", false},
		{"500 maps to 502 and is not negative-cached", http.StatusInternalServerError, nil, http.StatusBadGateway, "UPSTREAM_ERROR", false},
		{"503 maps to 502 and is not negative-cached", http.StatusServiceUnavailable, nil, http.StatusBadGateway, "UPSTREAM_ERROR", false},
		{"504 maps to 504 and is not negative-cached", http.StatusGatewayTimeout, nil, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", false},
		{"context deadline maps to 504", 0, context.DeadlineExceeded, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", false},
		{"network failure maps to 502", 0, errors.New("dial tcp: connection refused"), http.StatusBadGateway, "FETCH_FAILED", false},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var upstreamCalls atomic.Int32
			_, router := newProxyTestHandler(t, 32, func(r *http.Request) (*http.Response, error) {
				upstreamCalls.Add(1)
				if tc.upstreamErr != nil {
					return nil, tc.upstreamErr
				}
				return &http.Response{
					StatusCode: tc.upstreamStatus,
					Header:     make(http.Header),
					Body:       io.NopCloser(bytes.NewReader(nil)),
					Request:    r,
				}, nil
			})

			target := "https://cf.geekdo-images.com/item-" + string(rune('a'+i)) + ".jpg"
			q := url.QueryEscape(target)

			// First request
			w1 := httptest.NewRecorder()
			router.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, "/api/v1/proxy/x.webp?w=64&url="+q, nil))
			assert.Equal(t, tc.wantStatus, w1.Code, w1.Body.String())
			assert.Contains(t, w1.Body.String(), tc.wantCode)
			assert.Equal(t, int32(1), upstreamCalls.Load())

			// Second request with a different width: 404/410 must hit negativeCache.
			w2 := httptest.NewRecorder()
			router.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/api/v1/proxy/x.webp?w=128&url="+q, nil))
			assert.Equal(t, tc.wantStatus, w2.Code, w2.Body.String())
			assert.Contains(t, w2.Body.String(), tc.wantCode)
			if tc.wantCached {
				assert.Equal(t, int32(1), upstreamCalls.Load(), "expected negative cache hit on second width")
			} else {
				assert.Equal(t, int32(2), upstreamCalls.Load(), "transient failure must not be negative-cached")
			}
		})
	}
}

func TestHandleProxy_CachesUpstreamSourceAcrossResponsiveWidths(t *testing.T) {
	pngData := testPNGBytes(t, 800, 600)
	var upstreamCalls atomic.Int32

	_, router := newProxyTestHandler(t, 64, func(r *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		// Slight delay so concurrent requests exercise proxySourceSF too.
		time.Sleep(15 * time.Millisecond)
		hdr := make(http.Header)
		hdr.Set("Content-Type", "image/png")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     hdr,
			Body:       io.NopCloser(bytes.NewReader(pngData)),
			Request:    r,
		}, nil
	})

	target := url.QueryEscape("https://cf.geekdo-images.com/boxart-123.png")
	widths := []string{"64", "128", "256", "384", "640"}

	// Concurrent burst for 5 responsive widths of the same URL.
	var wg sync.WaitGroup
	for _, wParam := range widths {
		wg.Add(1)
		go func(width string) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/proxy/box.webp?w="+width+"&url="+target, nil))
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, "image/webp", rec.Header().Get("Content-Type"))
			assert.NotEmpty(t, rec.Body.Bytes())
		}(wParam)
	}
	wg.Wait()

	assert.Equal(t, int32(1), upstreamCalls.Load(), "concurrent burst across 5 widths must only fetch upstream once")

	// A 6th uncached width arrives later and must hit proxySourceCache without hitting upstream.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/proxy/box.webp?w=512&url="+target, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, int32(1), upstreamCalls.Load(), "subsequent width must reuse cached upstream source bytes")
}
