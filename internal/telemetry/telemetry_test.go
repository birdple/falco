package telemetry

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/birdple/falco/internal/version"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// Without an endpoint, telemetry must be off: no SDK provider installed and a
// shutdown that does not wait on a collector timeout.
func TestInit_NoEndpointIsOff(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")

	shutdown, err := Init(context.Background(), "falco-test")
	if err != nil {
		t.Fatal(err)
	}
	if _, isSDK := otel.GetTracerProvider().(*sdktrace.TracerProvider); isSDK {
		t.Fatal("SDK TracerProvider installed with no endpoint configured")
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatalf("shutdown took %v with telemetry off", time.Since(start))
	}
}

// OTEL_TRACES_SAMPLER is what keeps 100% of spans from reaching the collector.
// Outside production the default stays parentbased_always_on, and a bad value
// must not take the service down.
func TestSamplerFromEnv(t *testing.T) {
	cases := []struct {
		name    string
		sampler string
		arg     string
		want    string
	}{
		{"default", "", "", "ParentBased{"},
		{"always_on", "always_on", "", "AlwaysOnSampler"},
		{"always_off", "always_off", "", "AlwaysOffSampler"},
		{"traceidratio", "traceidratio", "0.25", "TraceIDRatioBased{0.25}"},
		{"parentbased_traceidratio", "parentbased_traceidratio", "0.1", "TraceIDRatioBased{0.1}"},
		{"parentbased_always_off", "parentbased_always_off", "", "AlwaysOffSampler"},
		// An unknown sampler falls back to the default instead of failing.
		{"unknown", "nonsense", "", "ParentBased{"},
		// An out-of-range ratio samples everything: the mistake that loses no data.
		{"bad_ratio", "parentbased_traceidratio", "7", "TraceIDRatioBased{1}"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_DEPLOYMENT_ENV", "development")
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
			t.Setenv("ENV", "development")
			t.Setenv("OTEL_TRACES_SAMPLER", tc.sampler)
			t.Setenv("OTEL_TRACES_SAMPLER_ARG", tc.arg)

			if got := samplerFromEnv().Description(); !strings.Contains(got, tc.want) {
				t.Errorf("sampler description = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

func TestSamplerFromEnv_ProductionDefaultsTo20Percent(t *testing.T) {
	t.Setenv("OTEL_DEPLOYMENT_ENV", "production")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	t.Setenv("OTEL_TRACES_SAMPLER", "")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "")

	got := samplerFromEnv().Description()
	if !strings.Contains(got, "ParentBased{root:TraceIDRatioBased{0.2}") {
		t.Errorf("production default sampler = %q, want ParentBased{root:TraceIDRatioBased{0.2}...}", got)
	}
}

func TestTemporalitySelectorFromEnv(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE", "")
	sel := temporalitySelectorFromEnv()
	if got := sel(metric.InstrumentKindCounter); got != metricdata.DeltaTemporality {
		t.Errorf("counter temporality = %v, want Delta", got)
	}
	if got := sel(metric.InstrumentKindHistogram); got != metricdata.DeltaTemporality {
		t.Errorf("histogram temporality = %v, want Delta", got)
	}
	if got := sel(metric.InstrumentKindObservableCounter); got != metricdata.DeltaTemporality {
		t.Errorf("observable counter temporality = %v, want Delta", got)
	}
	if got := sel(metric.InstrumentKindUpDownCounter); got != metricdata.CumulativeTemporality {
		t.Errorf("updown counter temporality = %v, want Cumulative", got)
	}

	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE", "cumulative")
	selCum := temporalitySelectorFromEnv()
	if got := selCum(metric.InstrumentKindCounter); got != metricdata.CumulativeTemporality {
		t.Errorf("cumulative override counter = %v, want Cumulative", got)
	}
}

type recordingLogProcessor struct {
	records []sdklog.Record
}

func (r *recordingLogProcessor) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }
func (r *recordingLogProcessor) OnEmit(_ context.Context, rec *sdklog.Record) error {
	r.records = append(r.records, rec.Clone())
	return nil
}
func (r *recordingLogProcessor) Shutdown(context.Context) error   { return nil }
func (r *recordingLogProcessor) ForceFlush(context.Context) error { return nil }

func TestMinSeverityProcessor_FiltersInProduction(t *testing.T) {
	rec := &recordingLogProcessor{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(&minSeverityProcessor{
		minSeverity: minOTLPLogSeverityForEnv("production"),
		next:        rec,
	}))
	prev := otel.GetLoggerProvider()
	otel.SetLoggerProvider(lp)
	otlpLogMinSeverity.Store(int32(minOTLPLogSeverityForEnv("production")))
	otlpLogEnabled.Store(true)
	t.Cleanup(func() {
		otlpLogEnabled.Store(false)
		otlpLogMinSeverity.Store(0)
		otel.SetLoggerProvider(prev)
	})

	w := NewLogWriter()
	_, _ = w.Write([]byte(`{"level":"debug","message":"ignored debug"}`))
	_, _ = w.Write([]byte(`{"level":"info","message":"ignored info"}`))
	_, _ = w.Write([]byte(`{"level":"warn","message":"kept warn"}`))
	_, _ = w.Write([]byte(`{"level":"error","message":"kept error"}`))

	if len(rec.records) != 2 {
		t.Fatalf("expected 2 OTLP log records (warn+error), got %d", len(rec.records))
	}
	if rec.records[0].Severity() != otellog.SeverityWarn || rec.records[1].Severity() != otellog.SeverityError {
		t.Fatalf("unexpected severities: %v, %v", rec.records[0].Severity(), rec.records[1].Severity())
	}
}

func TestLogWriter_DisabledInDevelopment(t *testing.T) {
	rec := &recordingLogProcessor{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(rec))
	prev := otel.GetLoggerProvider()
	otel.SetLoggerProvider(lp)
	otlpLogEnabled.Store(false)
	t.Cleanup(func() {
		otel.SetLoggerProvider(prev)
	})

	w := NewLogWriter()
	_, _ = w.Write([]byte(`{"level":"error","message":"not exported when disabled"}`))
	if len(rec.records) != 0 {
		t.Fatalf("expected 0 records when OTLP log export is disabled, got %d", len(rec.records))
	}
}

// The resource is the only place service.version, service.instance.id and the
// environment can come from; without them a backend cannot tell deploys apart
// or separate replicas.
func TestBuildResource_CarriesServiceIdentity(t *testing.T) {
	t.Setenv("OTEL_DEPLOYMENT_ENV", "staging")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=production,team.owner=birdple")

	res, err := buildResource(context.Background(), "falco-test")
	if err != nil {
		t.Fatal(err)
	}

	attrs := make(map[attribute.Key]string, len(res.Attributes()))
	for _, kv := range res.Attributes() {
		attrs[kv.Key] = kv.Value.AsString()
	}

	if got := attrs[semconv.ServiceNameKey]; got != "falco-test" {
		t.Errorf("service.name = %q, want falco-test", got)
	}
	if got := attrs[semconv.ServiceVersionKey]; got != version.Version {
		t.Errorf("service.version = %q, want %q", got, version.Version)
	}
	if got := attrs[semconv.ServiceNamespaceKey]; got != serviceNamespace {
		t.Errorf("service.namespace = %q, want %q", got, serviceNamespace)
	}
	if attrs[semconv.ServiceInstanceIDKey] == "" {
		t.Error("service.instance.id is empty")
	}
	// OTEL_RESOURCE_ATTRIBUTES wins over the OTEL_DEPLOYMENT_ENV fallback: it is
	// what the compose file and Dokploy actually set.
	if got := attrs[semconv.DeploymentEnvironmentKey]; got != "production" {
		t.Errorf("deployment.environment = %q, want production", got)
	}
	if got := attrs["team.owner"]; got != "birdple" {
		t.Errorf("team.owner = %q, want birdple", got)
	}
}
