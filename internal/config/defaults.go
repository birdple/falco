package config

import "github.com/spf13/viper"

// DefaultSetter defines the interface for setting default configurations
type DefaultSetter interface {
	SetDefaults(v *viper.Viper)
}

// defaultsProvider implements DefaultSetter
type defaultsProvider struct{}

// NewDefaultsProvider creates a new defaults provider
func NewDefaultsProvider() DefaultSetter {
	return &defaultsProvider{}
}

// SetDefaults sets default configuration values
func (d *defaultsProvider) SetDefaults(v *viper.Viper) {
	d.setServerDefaults(v)
	d.setStorageDefaults(v)
	d.setCacheDefaults(v)
	d.setProcessingDefaults(v)
	d.setSecurityDefaults(v)
	d.setLoggingDefaults(v)
	d.setDevelopmentDefaults(v)
}

// setServerDefaults sets server default values
func (d *defaultsProvider) setServerDefaults(v *viper.Viper) {
	v.SetDefault("server.port", 8080)
	v.SetDefault("server.host", "0.0.0.0")
	v.SetDefault("server.read_timeout", "30s")
	v.SetDefault("server.write_timeout", "30s")
	v.SetDefault("server.idle_timeout", "60s")
	v.SetDefault("server.shutdown_timeout", "30s")
	// 64 KiB of headers and 100 values are plenty for a real request behind
	// Cloudflare; the stdlib defaults (1 MiB and 500) are looser than a
	// public-facing image CDN has any use for.
	v.SetDefault("server.max_header_bytes", 64*1024)
	v.SetDefault("server.max_header_value_count", 100)
}

// setStorageDefaults registers no default bucket: with no bucket configured,
// validation must fail at startup.
func (d *defaultsProvider) setStorageDefaults(v *viper.Viper) {
	// Intentionally empty. See validator.validateStorage.
}

// setCacheDefaults sets cache default values
func (d *defaultsProvider) setCacheDefaults(v *viper.Viper) {
	v.SetDefault("cache.size_mb", 256)
	v.SetDefault("cache.ttl_hours", 24)
	v.SetDefault("cache.cleanup_interval", "10m")
	v.SetDefault("cache.default_max_age", 31536000)
	v.SetDefault("cache.default_smax_age", 31536000)
}

// setProcessingDefaults sets processing default values
func (d *defaultsProvider) setProcessingDefaults(v *viper.Viper) {
	// 10 MB: the same limit config.yaml, the compose files, birdple-api and
	// the app set. A different default would reject with 413 images the rest
	// of the stack accepts.
	v.SetDefault("processing.max_file_size_mb", 10)
	v.SetDefault("processing.max_source_size_mb", 64)
	v.SetDefault("processing.max_in_flight", 8)
	v.SetDefault("processing.max_queued", 32)
	v.SetDefault("processing.memory_mb", 512)
	v.SetDefault("processing.queue_timeout_ms", 1000)
	v.SetDefault("processing.default_quality", 85)
	v.SetDefault("processing.default_format", "webp")
	v.SetDefault("processing.concurrent_workers", 4)
	v.SetDefault("processing.webp_effort", 4)
	v.SetDefault("processing.max_dimensions.width", 2048)
	v.SetDefault("processing.max_dimensions.height", 2048)
	v.SetDefault("processing.max_megapixels", 100)
}

// setSecurityDefaults sets security default values. api_key_required and
// hmac_required have no default: a misconfigured deployment must not boot
// silently with no auth and no signing. Only values that are safe to default
// (format tweaks, rate limit knobs, CORS development fallbacks) are set here.
func (d *defaultsProvider) setSecurityDefaults(v *viper.Viper) {
	v.SetDefault("security.cors.origins", []string{"http://localhost:*", "https://localhost:*"})
	v.SetDefault("security.cors.methods", []string{"GET", "POST", "OPTIONS"})
	v.SetDefault("security.cors.headers", []string{"Content-Type", "Authorization"})
	v.SetDefault("security.rate_limit.requests_per_minute", 1000)
	v.SetDefault("security.rate_limit.burst", 100)
	v.SetDefault("security.hmac_signature_size", 32)
	// api_key_required: NO default — must be explicit
	// hmac_required: NO default — must be explicit
}

// setLoggingDefaults sets logging default values
func (d *defaultsProvider) setLoggingDefaults(v *viper.Viper) {
	v.SetDefault("logging.level", "info")
	v.SetDefault("logging.format", "json")
	v.SetDefault("logging.output", "stdout")
	v.SetDefault("logging.enable_caller", false)
}

// setDevelopmentDefaults sets development default values
func (d *defaultsProvider) setDevelopmentDefaults(v *viper.Viper) {
	v.SetDefault("development.enable_pprof", false)
	v.SetDefault("development.enable_metrics", false)
}
