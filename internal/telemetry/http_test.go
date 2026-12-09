package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestWrapHandler_CarriesHTTPRouteOnMetrics(t *testing.T) {
	prev := otel.GetMeterProvider()
	reader := metric.NewManualReader()
	otel.SetMeterProvider(metric.NewMeterProvider(metric.WithReader(reader)))
	t.Cleanup(func() { otel.SetMeterProvider(prev) })

	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r)
			TagRoute(r.Context(), r.Method, chi.RouteContext(r.Context()).RoutePattern())
		})
	})
	router.Get("/api/v1/images/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	handler := WrapHandler(router, "falco-test")
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/images/abc123", nil))

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}

	for _, attrs := range metricAttributes(rm) {
		for _, attr := range attrs {
			if attr.Key == "http.route" && attr.Value.AsString() == "/api/v1/images/{id}" {
				return
			}
		}
	}
	t.Fatal("no metric carried http.route=/api/v1/images/{id}")
}

func TestWrapHandler_ExcludesHealthAndMetricsFromSpansAndMetrics(t *testing.T) {
	prevMP := otel.GetMeterProvider()
	prevTP := otel.GetTracerProvider()
	reader := metric.NewManualReader()
	otel.SetMeterProvider(metric.NewMeterProvider(metric.WithReader(reader)))
	spanRecorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetMeterProvider(prevMP)
		otel.SetTracerProvider(prevTP)
	})

	router := chi.NewRouter()
	ok := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}
	router.Get("/health", ok)
	router.Head("/health", ok)
	router.Get("/health/ready", ok)
	router.Get("/metrics", ok)
	router.Get("/api/v1/images/{id}", ok)

	handler := WrapHandler(router, "falco-test")

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/health", nil),
		httptest.NewRequest(http.MethodHead, "/health", nil),
		httptest.NewRequest(http.MethodGet, "/health/ready", nil),
		httptest.NewRequest(http.MethodGet, "/metrics", nil),
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status = %d, want 200", req.Method, req.URL.Path, rec.Code)
		}
	}

	if got := len(spanRecorder.Ended()); got != 0 {
		t.Fatalf("expected 0 spans for excluded endpoints, got %d", got)
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	if got := len(metricAttributes(rm)); got != 0 {
		t.Fatalf("expected 0 metric points for excluded endpoints, got %d", got)
	}

	// Regular endpoint still emits spans and metrics.
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/images/abc", nil))
	if got := len(spanRecorder.Ended()); got != 1 {
		t.Fatalf("expected 1 span for /api/v1/images/abc, got %d", got)
	}
	rm = metricdata.ResourceMetrics{}
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	if got := len(metricAttributes(rm)); got == 0 {
		t.Fatal("expected metrics for /api/v1/images/abc, got 0")
	}
}

func metricAttributes(rm metricdata.ResourceMetrics) [][]attribute.KeyValue {
	var out [][]attribute.KeyValue
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Histogram[float64]:
				for _, dp := range data.DataPoints {
					out = append(out, dp.Attributes.ToSlice())
				}
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					out = append(out, dp.Attributes.ToSlice())
				}
			}
		}
	}
	return out
}
