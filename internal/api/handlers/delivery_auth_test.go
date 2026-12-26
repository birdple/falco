package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	apimw "github.com/birdple/falco/internal/api/middleware"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func deliveryRouter(h *Handler) *chi.Mux {
	r := chi.NewRouter()
	r.Get("/api/v1/images/*", h.HandleDelivery)
	return r
}

func TestHandleDelivery_SignatureGate(t *testing.T) {
	h := scopeHandler(t)
	h.config.Security.HMACRequired = true
	h.config.Security.APIKeyRequired = true
	t.Setenv("HMAC_REQUIRE_EXPIRY", "true")
	h.config.Processing.MaxDimensions.Width = 4096
	h.config.Processing.MaxDimensions.Height = 4096
	router := deliveryRouter(h)

	serve := func(url string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
		return w
	}

	// Unsigned and badly signed URLs are refused.
	w := serve("/api/v1/images/missing?w=100")
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Contains(t, w.Body.String(), "INVALID_SIGNATURE")
	assert.Equal(t, http.StatusForbidden, serve("/api/v1/images/missing?w=100&sig=AAAA").Code)

	// A valid signature gets through to storage (and the object is missing).
	sw := signRequest(t, h, nil, `{"path":"/api/v1/images/missing?w=100","expires_in":60}`)
	require.Equal(t, http.StatusOK, sw.Code)
	var signed SignURLResponse
	require.NoError(t, json.Unmarshal(sw.Body.Bytes(), &signed))
	w = serve(signed.SignedURL)
	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())

	// Changing a parameter after signing breaks the signature.
	assert.Equal(t, http.StatusForbidden, serve(signed.SignedURL+"&h=50").Code)

	// Without an expiry policy the route fails closed instead of guessing.
	t.Setenv("HMAC_REQUIRE_EXPIRY", "")
	w = serve(signed.SignedURL)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), "CONFIG_ERROR")
}

func TestSignedDeliveryExpiryAndCache(t *testing.T) {
	h := scopeHandler(t)
	h.config.Security.HMACRequired = true
	h.config.Cache.DefaultMaxAge = 31536000
	h.config.Cache.DefaultSMaxAge = 31536000
	t.Setenv("HMAC_REQUIRE_EXPIRY", "true")
	require.Equal(t, http.StatusCreated, uploadAs(t, h, &apimw.APIScope{IsAdmin: true}, "", "?id=pic&format=jpeg", jpegWithEXIF(t)).Code)
	missing := signRequest(t, h, nil, `{"path":"/api/v1/images/pic"}`)
	require.Equal(t, http.StatusBadRequest, missing.Code)
	for _, body := range []string{
		`{"path":"/api/v1/images/pic","expires_in":-1}`,
		`{"path":"/api/v1/images/pic","expires_in":9223372036854775807}`,
		`{"path":"/api/v1/images/pic","expires_at":1}`,
		`{"path":"/api/v1/images/pic","expires_in":30,"expires_at":123}`,
	} {
		require.Equal(t, http.StatusBadRequest, signRequest(t, h, nil, body).Code)
	}
	sw := signRequest(t, h, nil, `{"path":"/api/v1/images/pic","expires_in":10}`)
	require.Equal(t, http.StatusOK, sw.Code, sw.Body.String())
	var signed SignURLResponse
	require.NoError(t, json.Unmarshal(sw.Body.Bytes(), &signed))
	w := httptest.NewRecorder()
	deliveryRouter(h).ServeHTTP(w, httptest.NewRequest(http.MethodGet, signed.SignedURL, nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var maxAge, sharedAge int
	_, err := fmt.Sscanf(w.Header().Get("Cache-Control"), "public, max-age=%d, s-maxage=%d", &maxAge, &sharedAge)
	require.NoError(t, err)
	assert.LessOrEqual(t, maxAge, int(signed.ExpiresAt-time.Now().Unix()-1))
	assert.Equal(t, maxAge, sharedAge)
	assert.False(t, strings.Contains(w.Header().Get("Cache-Control"), "31536000"))
}
