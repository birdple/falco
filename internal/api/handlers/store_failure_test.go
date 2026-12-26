package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	apimw "github.com/birdple/falco/internal/api/middleware"
	"github.com/birdple/falco/internal/processor"
	"github.com/birdple/falco/internal/storage"
)

type unconfirmedWrite struct{ error }

func (unconfirmedWrite) Indeterminate() bool { return true }

type failingStore struct {
	storage.StorageBackend
	err error
}

func (s failingStore) Store(context.Context, string, io.Reader, *storage.ImageMetadata) error {
	return s.err
}

type imageTransport struct{ image []byte }

func (t imageTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"image/jpeg"}}, Body: io.NopCloser(bytes.NewReader(t.image)), ContentLength: int64(len(t.image))}, nil
}

func TestStoreFailuresSurfaceWithoutBackendDetails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"unavailable", fmt.Errorf("secret backend: %w", storage.ErrStorageUnavailable), 503},
		{"other", errors.New("secret backend"), 500},
		{"unknown", fmt.Errorf("wrapped: %w", unconfirmedWrite{errors.New("secret backend")}), 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := scopeHandler(t)
			h.config.Processing.MaxFileSizeMB = 10
			image := jpegWithEXIF(t)
			// Seed the object before installing the failing backend for update.
			if w := uploadAs(t, h, &apimw.APIScope{IsAdmin: true}, "owner", "?id=k", image); w.Code != 201 {
				t.Fatal(w.Body.String())
			}
			original, err := h.storageRegistry.Get("main")
			if err != nil {
				t.Fatal(err)
			}
			h.storageRegistry.Register("broken", failingStore{original, tc.err})
			w := uploadAs(t, h, &apimw.APIScope{IsAdmin: true}, "", "?b=broken", image)
			if w.Code != tc.status || strings.Contains(w.Body.String(), "secret backend") {
				t.Fatalf("upload: %d %s", w.Code, w.Body.String())
			}
			h.httpClient = &http.Client{Transport: imageTransport{image}}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/update", strings.NewReader(`{"url":"https://example.com/a.jpg","bucket":"broken","key":"k","quality":80}`))
			req = req.WithContext(apimw.WithScope(req.Context(), &apimw.APIScope{IsAdmin: true}))
			w = httptest.NewRecorder()
			h.HandleUpdate(w, req)
			if w.Code != tc.status || strings.Contains(w.Body.String(), "secret backend") {
				t.Fatalf("update: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

type observedStorage struct {
	storage.StorageBackend
	stats, stores atomic.Int32
	fail          error
}

func (s *observedStorage) Stat(ctx context.Context, key string) (*storage.ImageMetadata, error) {
	s.stats.Add(1)
	if s.fail != nil {
		return nil, s.fail
	}
	return s.StorageBackend.Stat(ctx, key)
}
func (s *observedStorage) Store(ctx context.Context, key string, data io.Reader, m *storage.ImageMetadata) error {
	s.stores.Add(1)
	return s.StorageBackend.Store(ctx, key, data, m)
}
func TestAdminUpdatePreservesOwnerAndRequiresStat(t *testing.T) {
	h := scopeHandler(t)
	defer h.Close()
	h.config.Processing.MaxFileSizeMB = 10
	image := jpegWithEXIF(t)
	admin := &apimw.APIScope{IsAdmin: true}
	if w := uploadAs(t, h, admin, "alice", "?id=k", image); w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	original, err := h.storageRegistry.Get("main")
	if err != nil {
		t.Fatal(err)
	}
	tracked := &observedStorage{StorageBackend: original}
	h.storageRegistry.Register("observed", tracked)
	h.httpClient = &http.Client{Transport: imageTransport{image}}
	for _, failure := range []error{storage.ErrStorageUnavailable, nil} {
		tracked.fail = failure
		req := httptest.NewRequest(http.MethodPost, "/api/v1/update", strings.NewReader(`{"url":"https://example.com/a.jpg","bucket":"observed","key":"k","quality":80}`))
		req.Header.Set("X-Owner-Id", "another-owner")
		w := httptest.NewRecorder()
		h.HandleUpdate(w, req.WithContext(apimw.WithScope(req.Context(), admin)))
		if tracked.stats.Swap(0) != 1 {
			t.Fatal("update must use one metadata snapshot")
		}
		if failure != nil {
			if w.Code != 503 || tracked.stores.Load() != 0 || w.Header().Get("Retry-After") == "" {
				t.Fatalf("failed stat: %d %s", w.Code, w.Body.String())
			}
			continue
		}
		m, err := original.Stat(t.Context(), "k")
		if w.Code != 200 || err != nil || tracked.stores.Load() != 1 || m.OwnerID != "alice" {
			t.Fatalf("update: %d %v %+v", w.Code, err, m)
		}
	}
}

type partialPurge struct{ processor.ImageProcessor }

func (partialPurge) PurgeChecked(...string) (int, error) { return 2, errors.New("cache unavailable") }
func TestPurgeFailureReportsPartialCount(t *testing.T) {
	h := scopeHandler(t)
	defer h.Close()
	h.imageProcessor = partialPurge{h.imageProcessor}
	for _, suffix := range []string{"", "?key=k"} {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/cache"+suffix, nil)
		w := httptest.NewRecorder()
		h.HandleCachePurge(w, req)
		if w.Code != 503 || !strings.Contains(w.Body.String(), `"success":false`) || !strings.Contains(w.Body.String(), `"purged":2`) {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
	}
}
