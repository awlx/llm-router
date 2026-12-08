package router

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/awlx/llm-router/internal/config"
)

func mustGuestEntry(t *testing.T, name string, allowed []string, maxInFlight, rpm int, maxBytes int64, disabled bool) (config.GuestConfig, string) {
	t.Helper()
	rawKey, err := config.GenerateGuestKey()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := config.HashGuestKey(rawKey)
	if err != nil {
		t.Fatal(err)
	}
	return config.GuestConfig{
		Name:              name,
		KeyHash:           hash,
		KeyPrefix:         config.GuestKeyDisplayPrefix(rawKey),
		Disabled:          disabled,
		AllowedModels:     allowed,
		MaxInFlight:       maxInFlight,
		RequestsPerMinute: rpm,
		MaxRequestBytes:   maxBytes,
	}, rawKey
}

func writeGuestsFile(t *testing.T, path string, guests ...config.GuestConfig) {
	t.Helper()
	if err := config.SaveGuests(path, config.GuestsConfig{
		Version: config.GuestsFileVersion,
		Guests:  guests,
	}); err != nil {
		t.Fatal(err)
	}
}

func guestRequest(method, path, body, token, remoteAddr, xff string) *http.Request {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if remoteAddr != "" {
		request.RemoteAddr = remoteAddr
	}
	if xff != "" {
		request.Header.Set("X-Forwarded-For", xff)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	return request
}

func TestGuestAuthModelsIsolationAndAdminDenial(t *testing.T) {
	var seenAuth string
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/models":
			_, _ = writer.Write([]byte(`{"object":"list","data":[{"id":"fast-model"},{"id":"private-model"}]}`))
		case "/v1/chat/completions":
			seenAuth = request.Header.Get("Authorization")
			body, _ := io.ReadAll(request.Body)
			_, _ = writer.Write(body)
		}
	}))
	defer backend.Close()

	aliceCfg, aliceKey := mustGuestEntry(t, "alice", []string{"fast-model"}, 0, 0, 0, false)
	disabledCfg, disabledKey := mustGuestEntry(t, "bob", []string{"*"}, 0, 0, 0, true)
	guestsPath := filepath.Join(t.TempDir(), "guests.json")
	writeGuestsFile(t, guestsPath, aliceCfg, disabledCfg)

	cfg := config.Default()
	cfg.GuestsFile = guestsPath
	cfg.AuthTrustedCIDRs = []string{"192.0.2.0/24"}
	cfg.Endpoints = []config.EndpointConfig{{Name: "node-a", URL: backend.URL}}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.Discover()

	// Unauthenticated external caller gets 401.
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodGet, "/v1/models", "", "", "198.51.100.9:1234", ""))
	if resp.Code != http.StatusUnauthorized || decodeAPIError(t, resp).Code != "invalid_api_key" {
		t.Fatalf("external unauth status=%d", resp.Code)
	}

	// Guest sees only allowed models in /v1/models.
	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodGet, "/v1/models", "", aliceKey, "198.51.100.9:1234", ""))
	if resp.Code != http.StatusOK {
		t.Fatalf("guest /v1/models status=%d", resp.Code)
	}
	var list modelDocument
	if err := json.Unmarshal(resp.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data) != 1 || !strings.Contains(string(list.Data[0]), `"fast-model"`) {
		t.Fatalf("expected only fast-model, got %s", resp.Body.String())
	}

	// Guest gets 403 on disallowed existing AND nonexistent models (no existence leak).
	for _, modelID := range []string{"private-model", "does-not-exist"} {
		resp = httptest.NewRecorder()
		r.ServeHTTP(resp, guestRequest(http.MethodGet, "/v1/models/"+modelID, "", aliceKey, "198.51.100.9:1234", ""))
		if resp.Code != http.StatusForbidden || decodeAPIError(t, resp).Code != "model_not_allowed" {
			t.Fatalf("GET /v1/models/%s status=%d", modelID, resp.Code)
		}
		resp = httptest.NewRecorder()
		r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"`+modelID+`"}`, aliceKey, "198.51.100.9:1234", ""))
		if resp.Code != http.StatusForbidden || decodeAPIError(t, resp).Code != "model_not_allowed" {
			t.Fatalf("POST model=%s status=%d", modelID, resp.Code)
		}
	}

	// Guest cannot reach /health, /ready, /metrics.
	for _, path := range []string{"/health", "/ready", "/metrics"} {
		resp = httptest.NewRecorder()
		r.ServeHTTP(resp, guestRequest(http.MethodGet, path, "", aliceKey, "198.51.100.9:1234", ""))
		if resp.Code != http.StatusForbidden || decodeAPIError(t, resp).Code != "forbidden" {
			t.Fatalf("guest %s status=%d", path, resp.Code)
		}
	}

	// Guest request to allowed model succeeds, strips guest Authorization, and logs guest name.
	var logs bytes.Buffer
	prevLog := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevLog) })

	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"fast-model"}`, aliceKey, "198.51.100.9:1234", ""))
	if resp.Code != http.StatusOK {
		t.Fatalf("guest allowed model status=%d body=%s", resp.Code, resp.Body.String())
	}
	if seenAuth != "" {
		t.Fatalf("guest key leaked upstream: %q", seenAuth)
	}
	if !strings.Contains(logs.String(), `guest="alice"`) {
		t.Fatalf("expected guest name in access log: %q", logs.String())
	}

	// Disabled guest key fails even from a trusted CIDR (does not silently elevate).
	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodGet, "/v1/models", "", disabledKey, "127.0.0.1:4321", "192.0.2.50"))
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("disabled guest from trusted CIDR status=%d, want 401", resp.Code)
	}

	// Valid guest key sent from a trusted CIDR still enforces guest restrictions (great for testing from LAN).
	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"private-model"}`, aliceKey, "127.0.0.1:4321", "192.0.2.50"))
	if resp.Code != http.StatusForbidden {
		t.Fatalf("valid guest from trusted CIDR status=%d, want 403", resp.Code)
	}
}

func TestAuthTrustedCIDRsAndSpoofProtection(t *testing.T) {
	backend := modelServer(t, "private-model")
	defer backend.Close()
	guestsPath := filepath.Join(t.TempDir(), "guests.json")
	writeGuestsFile(t, guestsPath)

	cfg := config.Default()
	cfg.GuestsFile = guestsPath
	cfg.TrustedProxies = []string{"127.0.0.0/8"}
	cfg.AuthTrustedCIDRs = []string{"192.0.2.0/24"}
	cfg.Endpoints = []config.EndpointConfig{{Name: "node-a", URL: backend.URL}}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.Discover()

	// Trusted CIDR behind trusted proxy with dummy bearer token gets full access (e.g. OpenAI SDK on LAN).
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"private-model"}`, "local-no-key-required", "127.0.0.1:1234", "192.0.2.42"))
	if resp.Code != http.StatusOK {
		t.Fatalf("trusted CIDR with dummy token status=%d", resp.Code)
	}

	// Trusted CIDR can access /health and /metrics.
	for _, path := range []string{"/health", "/metrics"} {
		resp = httptest.NewRecorder()
		r.ServeHTTP(resp, guestRequest(http.MethodGet, path, "", "", "127.0.0.1:1234", "192.0.2.42"))
		if resp.Code != http.StatusOK {
			t.Fatalf("trusted CIDR %s status=%d", path, resp.Code)
		}
	}

	// Spoofing cases must ALL be rejected with 401.
	for _, tc := range []struct {
		name, remote, xff string
	}{
		{"direct untrusted peer spoofing XFF", "198.51.100.5:9999", "192.0.2.42"},
		{"trusted proxy with spoofed left XFF", "127.0.0.1:1234", "192.0.2.42, 198.51.100.5"},
		{"trusted proxy with invalid XFF", "127.0.0.1:1234", "not-an-ip"},
		{"trusted proxy with no XFF when proxy itself not in auth_trusted_cidrs", "127.0.0.1:1234", ""},
	} {
		resp = httptest.NewRecorder()
		r.ServeHTTP(resp, guestRequest(http.MethodGet, "/v1/models", "", "", tc.remote, tc.xff))
		if resp.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status=%d, want 401", tc.name, resp.Code)
		}
	}
}

func TestGuestConcurrencyAndSharedPoolLimits(t *testing.T) {
	started := make(chan struct{}, 2)
	releaseBackend := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/models" {
			_, _ = writer.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		started <- struct{}{}
		<-releaseBackend
		_, _ = writer.Write([]byte(`{"ok":true}`))
	}))
	defer backend.Close()

	aliceCfg, aliceKey := mustGuestEntry(t, "alice", []string{"m"}, 1, 0, 0, false)
	bobCfg, bobKey := mustGuestEntry(t, "bob", []string{"m"}, 2, 0, 0, false)
	guestsPath := filepath.Join(t.TempDir(), "guests.json")
	writeGuestsFile(t, guestsPath, aliceCfg, bobCfg)

	cfg := config.Default()
	cfg.GuestsFile = guestsPath
	cfg.GuestsMaxInFlight = 1
	cfg.AuthTrustedCIDRs = []string{"192.0.2.0/24"}
	cfg.Endpoints = []config.EndpointConfig{{Name: "node-a", URL: backend.URL}}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.Discover()

	done := make(chan int, 1)
	go func() {
		resp := httptest.NewRecorder()
		r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"m"}`, aliceKey, "198.51.100.1:1", ""))
		done <- resp.Code
	}()
	<-started

	// Alice hits her per-guest limit (1).
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"m"}`, aliceKey, "198.51.100.1:2", ""))
	if resp.Code != http.StatusTooManyRequests || decodeAPIError(t, resp).Code != "concurrency_limit_exceeded" {
		t.Fatalf("alice second request status=%d", resp.Code)
	}

	// Bob hits the shared guests_max_in_flight=1 limit.
	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"m"}`, bobKey, "198.51.100.2:1", ""))
	if resp.Code != http.StatusTooManyRequests || decodeAPIError(t, resp).Code != "concurrency_limit_exceeded" {
		t.Fatalf("bob shared pool status=%d", resp.Code)
	}

	// Metrics reflect in-flight guest slot.
	metrics := scrapeRouterMetrics(t, r)
	if !strings.Contains(metrics, `llm_router_guest_requests_in_flight{guest="alice"} 1`) ||
		!strings.Contains(metrics, `llm_router_guests 2`) {
		t.Fatalf("unexpected guest metrics:\n%s", metrics)
	}

	// Trusted internal caller is NOT blocked by guest concurrency pool.
	internalDone := make(chan int, 1)
	go func() {
		resp := httptest.NewRecorder()
		r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"m"}`, "", "127.0.0.1:1", "192.0.2.10"))
		internalDone <- resp.Code
	}()
	<-started

	close(releaseBackend)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("alice first request code=%d", code)
	}
	if code := <-internalDone; code != http.StatusOK {
		t.Fatalf("internal request code=%d", code)
	}

	// After release, Bob can now run.
	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"m"}`, bobKey, "198.51.100.2:2", ""))
	if resp.Code != http.StatusOK {
		t.Fatalf("bob after release status=%d", resp.Code)
	}
}

func TestGuestReloadPreservesActiveInFlightCount(t *testing.T) {
	started := make(chan struct{}, 2)
	releaseBackend := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/models" {
			_, _ = writer.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		started <- struct{}{}
		<-releaseBackend
		_, _ = writer.Write([]byte(`{"ok":true}`))
	}))
	defer backend.Close()

	aliceCfg, aliceKey := mustGuestEntry(t, "alice", []string{"m"}, 2, 0, 0, false)
	guestsPath := filepath.Join(t.TempDir(), "guests.json")
	writeGuestsFile(t, guestsPath, aliceCfg)

	cfg := config.Default()
	cfg.GuestsFile = guestsPath
	cfg.Endpoints = []config.EndpointConfig{{Name: "node-a", URL: backend.URL}}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.Discover()

	done := make(chan int, 1)
	go func() {
		resp := httptest.NewRecorder()
		r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"m"}`, aliceKey, "198.51.100.1:1", ""))
		done <- resp.Code
	}()
	<-started

	// Lower Alice's max_in_flight from 2 to 1 and reload while her first request is still running.
	aliceCfg.MaxInFlight = 1
	writeGuestsFile(t, guestsPath, aliceCfg)
	if err := r.ReloadGuests(); err != nil {
		t.Fatal(err)
	}

	// Second concurrent request must be rejected because the in-flight count (1) survived reload.
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"m"}`, aliceKey, "198.51.100.1:2", ""))
	if resp.Code != http.StatusTooManyRequests || decodeAPIError(t, resp).Code != "concurrency_limit_exceeded" {
		t.Fatalf("second request after reload status=%d, want 429", resp.Code)
	}

	close(releaseBackend)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("first request code=%d", code)
	}
}

func TestGuestRateLimitAndMaxRequestBytes(t *testing.T) {
	backend := modelServer(t, "m")
	defer backend.Close()

	aliceCfg, aliceKey := mustGuestEntry(t, "alice", []string{"m"}, 0, 2, 1024, false)
	guestsPath := filepath.Join(t.TempDir(), "guests.json")
	writeGuestsFile(t, guestsPath, aliceCfg)

	cfg := config.Default()
	cfg.GuestsFile = guestsPath
	cfg.Endpoints = []config.EndpointConfig{{Name: "node-a", URL: backend.URL}}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.Discover()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	r.guests.now = func() time.Time { return now }

	// 1st request: /v1/models (ok)
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodGet, "/v1/models", "", aliceKey, "198.51.100.1:1", ""))
	if resp.Code != http.StatusOK {
		t.Fatalf("1st status=%d", resp.Code)
	}
	// 2nd request: oversized body fails with 413 (still consumes RPM).
	largeBody := `{"model":"m","padding":"` + strings.Repeat("a", 2048) + `"}`
	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", largeBody, aliceKey, "198.51.100.1:1", ""))
	if resp.Code != http.StatusRequestEntityTooLarge || decodeAPIError(t, resp).Code != "request_too_large" {
		t.Fatalf("oversized status=%d", resp.Code)
	}
	// 3rd request within 60s hits RPM=2 -> 429 with Retry-After.
	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"m"}`, aliceKey, "198.51.100.1:1", ""))
	if resp.Code != http.StatusTooManyRequests || decodeAPIError(t, resp).Code != "rate_limit_exceeded" || resp.Header().Get("Retry-After") == "" {
		t.Fatalf("rate limited status=%d retry=%q", resp.Code, resp.Header().Get("Retry-After"))
	}
	// Advance 61 seconds -> allowed again.
	now = now.Add(61 * time.Second)
	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"m"}`, aliceKey, "198.51.100.1:1", ""))
	if resp.Code != http.StatusOK {
		t.Fatalf("after window status=%d", resp.Code)
	}
}

func TestGuestAutoRoutingRespectsAllowedModelsAndReload(t *testing.T) {
	fast := modelServer(t, "fast")
	defer fast.Close()
	strong := modelServer(t, "strong")
	defer strong.Close()
	selector := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/models" {
			_, _ = writer.Write([]byte(`{"data":[{"id":"selector"}]}`))
			return
		}
		// Always tries to pick candidate 2 if given 2 choices.
		_, _ = writer.Write([]byte(`{"choices":[{"message":{"content":"2"}}]}`))
	}))
	defer selector.Close()

	aliceCfg, aliceKey := mustGuestEntry(t, "alice", []string{"fast", "auto"}, 0, 0, 0, false)
	bobCfg, bobKey := mustGuestEntry(t, "bob", []string{"fast"}, 0, 0, 0, false)
	guestsPath := filepath.Join(t.TempDir(), "guests.json")
	writeGuestsFile(t, guestsPath, aliceCfg, bobCfg)

	cfg := config.Default()
	cfg.GuestsFile = guestsPath
	cfg.Endpoints = []config.EndpointConfig{
		{Name: "fast", URL: fast.URL},
		{Name: "strong", URL: strong.URL},
		{Name: "selector", URL: selector.URL},
	}
	cfg.AutoRouting = &config.AutoRouting{
		SelectorModel: "selector",
		FallbackModel: "strong",
		Candidates: map[string]string{
			"fast":   "Routine tasks",
			"strong": "Complex tasks",
		},
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.Discover()

	// Bob does not have "auto" allowed -> 403.
	body := `{"model":"auto","messages":[{"role":"user","content":"hello"}]}`
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", body, bobKey, "198.51.100.1:1", ""))
	if resp.Code != http.StatusForbidden || decodeAPIError(t, resp).Code != "model_not_allowed" {
		t.Fatalf("bob auto status=%d", resp.Code)
	}

	// Alice has ["fast", "auto"] -> auto selects "fast" (never "strong").
	req := guestRequest(http.MethodPost, "/v1/chat/completions", body, aliceKey, "198.51.100.1:1", "")
	req.Header.Set("X-LLM-Conversation-ID", "conv-guest-alice-123456")
	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK || resp.Header().Get("X-LLM-Selected-Model") != "fast" {
		t.Fatalf("alice auto status=%d selected=%q body=%s", resp.Code, resp.Header().Get("X-LLM-Selected-Model"), resp.Body.String())
	}

	// Reload guests removing "fast" from Alice -> even pinned conversation is blocked.
	aliceCfg.AllowedModels = []string{"auto"}
	writeGuestsFile(t, guestsPath, aliceCfg, bobCfg)
	if err := r.ReloadGuests(); err != nil {
		t.Fatal(err)
	}
	req2 := guestRequest(http.MethodPost, "/v1/chat/completions", body, aliceKey, "198.51.100.1:1", "")
	req2.Header.Set("X-LLM-Conversation-ID", "conv-guest-alice-123456")
	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, req2)
	if resp.Code != http.StatusForbidden || decodeAPIError(t, resp).Code != "model_not_allowed" {
		t.Fatalf("alice pinned after reload status=%d", resp.Code)
	}

	// Invalid reload keeps previous working state (Bob still works).
	if err := writeInvalidFile(guestsPath); err != nil {
		t.Fatal(err)
	}
	if err := r.ReloadGuests(); err == nil {
		t.Fatal("expected error reloading invalid guests.json")
	}
	resp = httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest(http.MethodPost, "/v1/chat/completions", `{"model":"fast"}`, bobKey, "198.51.100.1:1", ""))
	if resp.Code != http.StatusOK {
		t.Fatalf("bob should still work after failed reload, got status=%d", resp.Code)
	}
}

func writeInvalidFile(path string) error {
	return os.WriteFile(path, []byte(`{"version":999,"guests":[]}`), 0o600)
}
