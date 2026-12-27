package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestLoadConfigRejectsMetadataIDOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	config := `{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"model_metadata":{"m":{"id":"other"}}}`
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected id override error")
	}
}

func TestLoadConfigRejectsUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	if err := os.WriteFile(path, []byte(`{"listen":"127.0.0.1:1","endpoints":[],"unknown":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected unknown field error")
	}
}

func TestLoadConfigCORSOrigins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	write := func(origins string) {
		t.Helper()
		config := `{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"cors_allowed_origins":` + origins + `}`
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`["https://app.example.com"]`)
	config, err := Load(path)
	if err != nil || len(config.CORSAllowedOrigins) != 1 {
		t.Fatalf("config=%v err=%v", config.CORSAllowedOrigins, err)
	}
	t.Setenv("LLM_ROUTER_CORS_ORIGINS", " https://a.example.com , http://localhost:3000 ")
	config, err = Load(path)
	if err != nil || strings.Join(config.CORSAllowedOrigins, "|") != "https://a.example.com|http://localhost:3000" {
		t.Fatalf("config=%v err=%v", config.CORSAllowedOrigins, err)
	}
	t.Setenv("LLM_ROUTER_CORS_ORIGINS", "")
	if config, err = Load(path); err != nil || len(config.CORSAllowedOrigins) != 0 {
		t.Fatalf("empty variable did not disable CORS: %v %v", config.CORSAllowedOrigins, err)
	}
	for _, origin := range []string{"example.com", "https://example.com/", "ftp://example.com", "https://example.com/path"} {
		t.Setenv("LLM_ROUTER_CORS_ORIGINS", origin)
		if _, err := Load(path); err == nil {
			t.Fatalf("accepted origin %q", origin)
		}
	}
}

func TestLoadConfigAPIKeyEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	write := func(config string) {
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TEST_BACKEND_KEY", "from-env")
	write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2","api_key_env":"TEST_BACKEND_KEY"}]}`)
	config, err := Load(path)
	if err != nil || config.Endpoints[0].APIKey != "from-env" {
		t.Fatalf("config=%+v err=%v", config, err)
	}
	write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2","api_key_env":"TEST_MISSING_KEY"}]}`)
	if _, err := Load(path); err == nil {
		t.Fatal("expected empty environment variable error")
	}
	write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2","api_key":"x","api_key_env":"TEST_BACKEND_KEY"}]}`)
	if _, err := Load(path); err == nil {
		t.Fatal("expected api_key and api_key_env conflict error")
	}
}

func TestLoadConfigModelPrefix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	load := func(prefix string) (Config, error) {
		config := `{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2","model_prefix":` + strconv.Quote(prefix) + `}]}`
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	for _, prefix := range []string{"annika/", "remote-", "ä/", strings.Repeat("p", 64)} {
		if config, err := load(prefix); err != nil || config.Endpoints[0].ModelPrefix != prefix {
			t.Fatalf("%q: config=%+v err=%v", prefix, config, err)
		}
	}
	for _, prefix := range []string{"two words/", "tab\t", "new\nline", "\u0000", strings.Repeat("p", 65)} {
		if _, err := load(prefix); err == nil {
			t.Fatalf("%q: expected model_prefix error", prefix)
		}
	}
}

func TestLoadConfigClientAuth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	write := func(config string) {
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"client_api_key":"from-file"}`)
	t.Setenv("LLM_ROUTER_API_KEY", "from-env")
	config, err := Load(path)
	if err != nil || config.ClientAPIKey != "from-env" {
		t.Fatalf("key=%q err=%v", config.ClientAPIKey, err)
	}
	write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"auth_exempt_paths":["/v1/models"]}`)
	if _, err := Load(path); err == nil {
		t.Fatal("expected invalid exempt path error")
	}
}

func TestLoadConfigTrustedProxies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "router.json")
	write := func(config string) {
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}]}`)
	config, err := Load(path)
	if err != nil || len(config.TrustedProxies) != 2 {
		t.Fatalf("default trusted proxies=%v err=%v", config.TrustedProxies, err)
	}
	write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"trusted_proxies":[]}`)
	if config, err := Load(path); err != nil || len(config.TrustedProxies) != 0 {
		t.Fatalf("trusted proxies=%v err=%v", config.TrustedProxies, err)
	}
	write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"trusted_proxies":["10.0.0.0/33"]}`)
	if _, err := Load(path); err == nil {
		t.Fatal("expected invalid CIDR error")
	}
}

func TestNormalizeEndpointURL(t *testing.T) {
	for input, expected := range map[string]string{
		"http://192.0.2.1:8000":         "http://192.0.2.1:8000",
		"http://192.0.2.1:8000/":        "http://192.0.2.1:8000",
		"http://192.0.2.1:8000/v1":      "http://192.0.2.1:8000",
		"http://192.0.2.1:8000/v1/":     "http://192.0.2.1:8000",
		"https://example.com/proxy/v1/": "https://example.com/proxy",
		"https://example.com/v10":       "https://example.com/v10",
	} {
		if actual := normalizeEndpointURL(input); actual != expected {
			t.Errorf("normalizeEndpointURL(%q)=%q, want %q", input, actual, expected)
		}
	}
}

func TestLoadConfigAutoRouting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	load := func(auto string) (Config, error) {
		t.Helper()
		config := `{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"auto_routing":` + auto + `}`
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	config, err := load(`{"selector_model":"small","fallback_model":"big","candidates":{"fast":"Routine tasks","big":"Complex work"}}`)
	if err != nil || config.AutoRouting.SelectorTimeoutMS != 1000 {
		t.Fatalf("valid auto_routing: %v %+v", err, config.AutoRouting)
	}
	for _, invalid := range []string{
		`{"selector_model":"small","fallback_model":"other","candidates":{"fast":"Routine tasks"}}`,
		`{"selector_model":"small","candidates":{"auto":"Loops"}}`,
		`{"selector_model":"small","candidates":{"fast":" "}}`,
		`{"selector_model":"small","candidates":{}}`,
		`{"candidates":{"fast":"Routine tasks"}}`,
	} {
		if _, err := load(invalid); err == nil {
			t.Errorf("expected error for %s", invalid)
		}
	}
}

func TestLoadConfigPoolAndPrefixOptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	write := func(raw string) (Config, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	cfg, err := write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}]}`)
	if err != nil || cfg.MaxIdleConnsPerHost != 32 || cfg.CanonicalizeTools || cfg.PrefixCacheDiagnostics {
		t.Fatalf("defaults=%+v err=%v", cfg, err)
	}
	cfg, err = write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"max_idle_conns_per_host":64,"canonicalize_tools":true,"prefix_cache_diagnostics":true}`)
	if err != nil || cfg.MaxIdleConnsPerHost != 64 || !cfg.CanonicalizeTools || !cfg.PrefixCacheDiagnostics {
		t.Fatalf("custom=%+v err=%v", cfg, err)
	}
	if _, err := write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"max_idle_conns_per_host":0}`); err == nil {
		t.Fatal("expected error for max_idle_conns_per_host=0")
	}
}

func TestLoadConfigAutoCompactionModel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	load := func(auto string) (Config, error) {
		t.Helper()
		raw := `{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"auto_routing":` + auto + `}`
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	cfg, err := load(`{"selector_model":"sel","fallback_model":"strong","compaction_model":"fast","candidates":{"fast":"Quick","strong":"Deep"}}`)
	if err != nil || cfg.AutoRouting.CompactionModel != "fast" {
		t.Fatalf("cfg=%+v err=%v", cfg.AutoRouting, err)
	}
	if _, err := load(`{"selector_model":"sel","compaction_model":"missing","candidates":{"fast":"Quick"}}`); err == nil {
		t.Fatal("expected error for compaction_model outside candidates")
	}
}
