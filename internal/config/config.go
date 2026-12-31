// Package config loads and validates the llm-router JSON configuration.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"unicode"
)

// EndpointConfig describes one OpenAI-compatible model server.
type EndpointConfig struct {
	// Parallelism is the shared inference capacity across all IDs on this endpoint.
	Parallelism int    `json:"parallelism,omitempty"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	// APIKey is sent as a bearer token for discovery and proxied requests to this endpoint.
	APIKey string `json:"api_key,omitempty"`
	// APIKeyEnv names an environment variable that contains the API key.
	APIKeyEnv string `json:"api_key_env,omitempty"`
	// ModelPrefix is added to every model ID that the endpoint lists. The router removes it
	// from the model field before it forwards a request, so the endpoint sees its own IDs.
	ModelPrefix string `json:"model_prefix,omitempty"`
}

// maxModelPrefixLength is the longest accepted endpoints[].model_prefix.
const maxModelPrefixLength = 64

// validModelPrefix reports whether prefix is 1 to maxModelPrefixLength printable characters without spaces.
func validModelPrefix(prefix string) bool {
	if prefix == "" || len(prefix) > maxModelPrefixLength {
		return false
	}
	for _, char := range prefix {
		if !unicode.IsPrint(char) || unicode.IsSpace(char) {
			return false
		}
	}
	return true
}

// Config is the router configuration.
type Config struct {
	Hub                      *Hub         `json:"hub,omitempty"`
	Contributor              *Contributor `json:"contributor,omitempty"`
	Listen                   string       `json:"listen"`
	DiscoveryIntervalSeconds int          `json:"discovery_interval_seconds"`
	DiscoveryTimeoutSeconds  int          `json:"discovery_timeout_seconds"`
	MaxRequestBytes          int64        `json:"max_request_bytes"`
	// ResponseHeaderTimeoutSeconds limits the wait for upstream response headers; streams are not limited.
	ResponseHeaderTimeoutSeconds int `json:"response_header_timeout_seconds"`
	// ShutdownTimeoutSeconds limits the wait for open requests and streams on SIGTERM or SIGINT.
	ShutdownTimeoutSeconds int `json:"shutdown_timeout_seconds"`
	// DiscoveryGraceSeconds keeps the models of a failed endpoint for this time and returns 503 for them.
	DiscoveryGraceSeconds int `json:"discovery_grace_seconds"`
	// MaxIdleConnsPerHost sets the idle HTTP connection pool size per upstream host.
	MaxIdleConnsPerHost int `json:"max_idle_conns_per_host"`
	// CanonicalizeTools sorts tool definitions and their JSON keys to improve upstream prefix-cache hits.
	CanonicalizeTools bool `json:"canonicalize_tools,omitempty"`
	// PrefixCacheDiagnostics tracks per-conversation prefix hash drift without retaining prompts.
	PrefixCacheDiagnostics bool `json:"prefix_cache_diagnostics,omitempty"`
	// ClientAPIKey enables bearer-token authentication for clients. LLM_ROUTER_API_KEY overrides it.
	ClientAPIKey string `json:"client_api_key,omitempty"`
	// GuestsFile points to a read-only JSON file of named guest API keys and limits.
	GuestsFile string `json:"guests_file,omitempty"`
	// GuestsMaxInFlight caps total concurrent inference requests across all guest keys. 0 disables the shared cap.
	GuestsMaxInFlight int `json:"guests_max_in_flight,omitempty"`
	// AuthTrustedCIDRs lists client IP addresses or CIDR ranges allowed without an API key when auth is enabled.
	AuthTrustedCIDRs []string `json:"auth_trusted_cidrs,omitempty"`
	// AuthExemptPaths lists paths that do not need the client API key: /metrics, /health or /ready.
	AuthExemptPaths []string `json:"auth_exempt_paths,omitempty"`
	// TrustedProxies lists proxy addresses or CIDR ranges. Only these proxies can set the client IP with X-Forwarded-For.
	TrustedProxies []string         `json:"trusted_proxies"`
	Endpoints      []EndpointConfig `json:"endpoints"`
	// Top-level fields merged into a model's /v1/models entry, e.g. architecture.input_modalities.
	ModelMetadata map[string]map[string]json.RawMessage `json:"model_metadata"`
	// Browser origins allowed by CORS, or "*". Empty disables CORS. LLM_ROUTER_CORS_ORIGINS overrides it.
	CORSAllowedOrigins []string `json:"cors_allowed_origins"`
	// AutoRouting enables the virtual model "auto". Nil disables it.
	AutoRouting *AutoRouting `json:"auto_routing,omitempty"`
}

// AutoModel is the model ID that requests auto routing.
const AutoModel = "auto"

// AutoRouting configures how the router selects a model for model "auto".
// Model capabilities come from the /v1/models entries, including model_metadata.
type AutoRouting struct {
	// SelectorModel is the discovered model that selects a candidate.
	SelectorModel string `json:"selector_model"`
	// SelectorTimeoutMS limits the selector call. The default is 1000.
	SelectorTimeoutMS int `json:"selector_timeout_ms,omitempty"`
	// FallbackModel is used when the selector fails, if it is eligible. Empty disables the fallback.
	FallbackModel string `json:"fallback_model,omitempty"`
	// CompactionModel is used for unpinned standalone compaction or conversation-summary requests, if eligible.
	CompactionModel string `json:"compaction_model,omitempty"`
	// Candidates maps each selectable model ID to a short description of the tasks it suits.
	Candidates map[string]string `json:"candidates"`
}

func (c *AutoRouting) validate() error {
	if c == nil {
		return nil
	}
	if c.SelectorTimeoutMS == 0 {
		c.SelectorTimeoutMS = 1000
	}
	if strings.TrimSpace(c.SelectorModel) == "" || c.SelectorModel == AutoModel ||
		c.SelectorTimeoutMS < 1 || c.SelectorTimeoutMS > 10000 || len(c.Candidates) < 1 || len(c.Candidates) > 16 {
		return errors.New("auto_routing: set selector_model, selector_timeout_ms from 1 to 10000, and 1 to 16 candidates")
	}
	for model, description := range c.Candidates {
		if strings.TrimSpace(model) == "" || model == AutoModel || strings.TrimSpace(description) == "" || len(description) > 512 {
			return fmt.Errorf("auto_routing: invalid candidate %q", model)
		}
	}
	if _, ok := c.Candidates[c.FallbackModel]; c.FallbackModel != "" && !ok {
		return errors.New("auto_routing: fallback_model must be a candidate")
	}
	if _, ok := c.Candidates[c.CompactionModel]; c.CompactionModel != "" && !ok {
		return errors.New("auto_routing: compaction_model must be a candidate")
	}
	return nil
}

// Default returns the configuration defaults.
func Default() Config {
	return Config{
		Listen:                       "127.0.0.1:1234",
		DiscoveryIntervalSeconds:     15,
		DiscoveryTimeoutSeconds:      4,
		MaxRequestBytes:              32 << 20,
		ResponseHeaderTimeoutSeconds: 600,
		ShutdownTimeoutSeconds:       30,
		DiscoveryGraceSeconds:        60,
		MaxIdleConnsPerHost:          32,
		TrustedProxies:               []string{"127.0.0.0/8", "::1/128"},
	}
}

// Load reads, validates and completes the configuration file at path.
func Load(path string) (Config, error) {
	config := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return Config{}, fmt.Errorf("decode config: %w", err)
	}
	return Complete(config)
}

// Complete validates settings from a file or the contributor CLI and resolves environment variables.
func Complete(config Config) (Config, error) {
	if config.Listen == "" || (len(config.Endpoints) == 0 && config.Hub == nil) {
		return Config{}, errors.New("listen and at least one endpoint are required")
	}
	if config.DiscoveryIntervalSeconds < 1 || config.DiscoveryTimeoutSeconds < 1 || config.MaxRequestBytes < 1024 || config.ResponseHeaderTimeoutSeconds < 1 || config.ShutdownTimeoutSeconds < 1 || config.DiscoveryGraceSeconds < 0 || config.MaxIdleConnsPerHost < 1 {
		return Config{}, errors.New("invalid discovery interval, timeout, grace, response header timeout, shutdown timeout, idle connection pool size, or request size")
	}
	if key := os.Getenv("LLM_ROUTER_API_KEY"); key != "" {
		config.ClientAPIKey = key
	}
	if _, err := ParseTrustedProxies(config.TrustedProxies); err != nil {
		return Config{}, err
	}
	if config.GuestsMaxInFlight < 0 {
		return Config{}, errors.New("guests_max_in_flight must be 0 or greater")
	}
	if config.GuestsMaxInFlight > 0 && strings.TrimSpace(config.GuestsFile) == "" {
		return Config{}, errors.New("guests_max_in_flight requires guests_file")
	}
	config.GuestsFile = strings.TrimSpace(config.GuestsFile)
	if err := config.validateFederation(); err != nil {
		return Config{}, err
	}
	if len(config.AuthTrustedCIDRs) > 0 {
		if config.ClientAPIKey == "" && config.GuestsFile == "" {
			return Config{}, errors.New("auth_trusted_cidrs requires client_api_key or guests_file")
		}
		if _, err := ParseTrustedProxies(config.AuthTrustedCIDRs); err != nil {
			return Config{}, fmt.Errorf("auth_trusted_cidrs: %w", err)
		}
	}
	for _, path := range config.AuthExemptPaths {
		if path != "/metrics" && path != "/health" && path != "/ready" {
			return Config{}, fmt.Errorf("auth_exempt_paths: %q is not /metrics, /health or /ready", path)
		}
	}
	names := map[string]bool{}
	for index, item := range config.Endpoints {
		if item.Parallelism < 0 {
			return Config{}, fmt.Errorf("endpoint %q: parallelism must not be negative", item.Name)
		}
		item.URL = normalizeEndpointURL(item.URL)
		config.Endpoints[index].URL = item.URL
		parsed, parseErr := url.ParseRequestURI(item.URL)
		if item.Name == "" || names[item.Name] || parseErr != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return Config{}, fmt.Errorf("invalid or duplicate endpoint at index %d", index)
		}
		names[item.Name] = true
		if item.APIKey != "" && item.APIKeyEnv != "" {
			return Config{}, fmt.Errorf("endpoint %q: set api_key or api_key_env, not both", item.Name)
		}
		if item.ModelPrefix != "" && !validModelPrefix(item.ModelPrefix) {
			return Config{}, fmt.Errorf("endpoint %q: model_prefix must be 1 to %d printable characters without spaces", item.Name, maxModelPrefixLength)
		}
		if item.APIKeyEnv != "" {
			key := os.Getenv(item.APIKeyEnv)
			if key == "" {
				return Config{}, fmt.Errorf("endpoint %q: environment variable %s is empty", item.Name, item.APIKeyEnv)
			}
			config.Endpoints[index].APIKey = key
		}
	}
	for model, fields := range config.ModelMetadata {
		if _, ok := fields["id"]; ok {
			return Config{}, fmt.Errorf("model_metadata for %q must not override id", model)
		}
	}
	if err := config.AutoRouting.validate(); err != nil {
		return Config{}, err
	}
	if value, ok := os.LookupEnv("LLM_ROUTER_CORS_ORIGINS"); ok {
		config.CORSAllowedOrigins = nil
		for _, origin := range strings.Split(value, ",") {
			if origin = strings.TrimSpace(origin); origin != "" {
				config.CORSAllowedOrigins = append(config.CORSAllowedOrigins, origin)
			}
		}
	}
	for _, origin := range config.CORSAllowedOrigins {
		parsed, err := url.Parse(origin)
		if origin != "*" && (err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.User != nil) {
			return Config{}, fmt.Errorf("invalid CORS origin %q", origin)
		}
	}
	return config, nil
}

// normalizeEndpointURL removes trailing slashes and a trailing /v1, because the router adds /v1 paths itself.
func normalizeEndpointURL(raw string) string {
	trimmed := strings.TrimRight(raw, "/")
	if strings.HasSuffix(trimmed, "/v1") {
		trimmed = strings.TrimRight(strings.TrimSuffix(trimmed, "/v1"), "/")
	}
	return trimmed
}

// ParseTrustedProxies parses addresses and CIDR ranges from trusted_proxies.
func ParseTrustedProxies(values []string) ([]*net.IPNet, error) {
	result := make([]*net.IPNet, 0, len(values))
	for _, value := range values {
		if !strings.Contains(value, "/") {
			ip := net.ParseIP(value)
			if ip == nil {
				return nil, fmt.Errorf("trusted_proxies: invalid address %q", value)
			}
			bits := 128
			if ip.To4() != nil {
				ip, bits = ip.To4(), 32
			}
			result = append(result, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		_, network, err := net.ParseCIDR(value)
		if err != nil {
			return nil, fmt.Errorf("trusted_proxies: invalid CIDR %q", value)
		}
		result = append(result, network)
	}
	return result, nil
}
