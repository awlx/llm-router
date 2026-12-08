package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/awlx/llm-router/internal/config"
)

func TestClientDisconnectCancelsUpstreamBeforeHeaders(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/models" {
			_, _ = io.WriteString(writer, `{"data":[{"id":"slow-model"}]}`)
			return
		}
		_, _ = io.Copy(io.Discard, request.Body)
		close(started)
		select {
		case <-request.Context().Done():
			close(canceled)
		case <-release:
		}
	}))
	defer upstream.Close()

	var output bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousWriter) })

	router := testRouter(t, config.EndpointConfig{Name: "node-a", URL: upstream.URL})
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer close(done)
		router.ServeHTTP(writer, request)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(`{"model":"slow-model","messages":[{"role":"user","content":"long prefill"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	clientDone := make(chan error, 1)
	go func() {
		resp, reqErr := server.Client().Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		clientDone <- reqErr
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not receive request")
	}
	cancel()

	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream request was not canceled after client disconnect")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("router handler did not finish")
	}
	<-clientDone

	metrics := scrapeRouterMetrics(t, router)
	if !strings.Contains(metrics, `llm_router_requests_in_flight{endpoint="node-a",model="slow-model"} 0`) {
		t.Fatalf("inflight leaked:\n%s", metrics)
	}
	if !strings.Contains(metrics, `llm_router_requests_total{code="0",endpoint="node-a",model="slow-model",outcome="canceled",route="/v1/chat/completions"} 1`) {
		t.Fatalf("expected canceled metric with code=0, got:\n%s", metrics)
	}
	if strings.Contains(output.String(), "proxy node-a:") {
		t.Fatalf("unexpected upstream error log on client cancel: %q", output.String())
	}
}

func TestConnectionPoolSizing(t *testing.T) {
	upstream := modelServer(t, "m")
	defer upstream.Close()
	cfg := config.Default()
	cfg.MaxIdleConnsPerHost = 48
	cfg.Endpoints = []config.EndpointConfig{{Name: "node-a", URL: upstream.URL}}
	cfg.AutoRouting = &config.AutoRouting{
		SelectorModel: "m",
		Candidates:    map[string]string{"m": "general"},
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for name, transport := range map[string]*http.Transport{
		"endpoint":  r.endpoints[0].proxy.Transport.(*http.Transport),
		"discovery": r.client.Transport.(*http.Transport),
		"selector":  r.auto.client.Transport.(*http.Transport),
	} {
		if transport.MaxIdleConnsPerHost != 48 || transport.MaxIdleConns < 192 {
			t.Errorf("%s transport pool: MaxIdleConnsPerHost=%d MaxIdleConns=%d", name, transport.MaxIdleConnsPerHost, transport.MaxIdleConns)
		}
	}
}

func TestCanonicalizeToolsDisabledByDefault(t *testing.T) {
	upstream := modelServer(t, "m")
	defer upstream.Close()
	r := testRouter(t, config.EndpointConfig{Name: "node-a", URL: upstream.URL})
	body := `{"model":"m","tools":[{"type":"function","function":{"name":"z","parameters":{"b":1,"a":2}}},{"type":"function","function":{"name":"a"}}],"messages":[{"role":"user","content":"hi"}]}`
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	if resp.Code != http.StatusOK || resp.Body.String() != body {
		t.Fatalf("body modified when canonicalize_tools is off: status=%d body=%s", resp.Code, resp.Body.String())
	}
	if strings.Contains(scrapeRouterMetrics(t, r), "llm_router_tools_canonicalized_total") {
		t.Fatal("tools canonicalization metric registered while disabled")
	}
}

func TestCanonicalizeToolsChatCompletionsPreservesNumbersAndHTML(t *testing.T) {
	upstream := modelServer(t, "m")
	defer upstream.Close()
	cfg := config.Default()
	cfg.CanonicalizeTools = true
	cfg.Endpoints = []config.EndpointConfig{{Name: "node-a", URL: upstream.URL}}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.Discover()

	body1 := `{"model":"m","messages":[{"role":"user","content":"a < b & c"}],"tools":[{"type":"function","function":{"name":"zeta","description":"x < y && z -> 1","parameters":{"z":1.0,"big":9007199254740993,"a":0}}},{"type":"function","function":{"name":"alpha","parameters":{"b":true,"a":false}}}]}`
	body2 := `{"model":"m","messages":[{"role":"user","content":"a < b & c"}],"tools":[{"function":{"parameters":{"a":false,"b":true},"name":"alpha"},"type":"function"},{"function":{"parameters":{"a":0,"big":9007199254740993,"z":1.0},"description":"x < y && z -> 1","name":"zeta"},"type":"function"}]}`

	resp1 := httptest.NewRecorder()
	r.ServeHTTP(resp1, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body1)))
	resp2 := httptest.NewRecorder()
	r.ServeHTTP(resp2, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body2)))
	if resp1.Code != http.StatusOK || resp2.Code != http.StatusOK {
		t.Fatalf("statuses=%d,%d", resp1.Code, resp2.Code)
	}
	if resp1.Body.String() != resp2.Body.String() {
		t.Fatalf("canonical bodies differ:\n1: %s\n2: %s", resp1.Body.String(), resp2.Body.String())
	}
	got := resp1.Body.String()
	if strings.Contains(got, `\u003c`) || strings.Contains(got, `\u003e`) || strings.Contains(got, `\u0026`) {
		t.Fatalf("HTML characters were escaped: %s", got)
	}
	if !strings.Contains(got, `"big":9007199254740993`) || !strings.Contains(got, `"z":1.0`) {
		t.Fatalf("numeric literals were altered: %s", got)
	}
	if strings.Index(got, `"alpha"`) > strings.Index(got, `"zeta"`) {
		t.Fatalf("tools not sorted by name: %s", got)
	}

	// Sending the already-canonical output back must record changed="false".
	resp3 := httptest.NewRecorder()
	r.ServeHTTP(resp3, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(got)))
	if resp3.Code != http.StatusOK {
		t.Fatalf("status=%d", resp3.Code)
	}

	metrics := scrapeRouterMetrics(t, r)
	if !strings.Contains(metrics, `llm_router_tools_canonicalized_total{changed="true",endpoint="node-a",model="m"} 2`) ||
		!strings.Contains(metrics, `llm_router_tools_canonicalized_total{changed="false",endpoint="node-a",model="m"} 1`) {
		t.Fatalf("unexpected canonicalization metrics:\n%s", metrics)
	}
}

func TestCanonicalizeToolsResponsesAndFailOpen(t *testing.T) {
	upstream := modelServer(t, "m")
	defer upstream.Close()
	cfg := config.Default()
	cfg.CanonicalizeTools = true
	cfg.Endpoints = []config.EndpointConfig{{Name: "node-a", URL: upstream.URL}}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.Discover()

	r1 := `{"model":"m","input":"hi","tools":[{"type":"function","name":"b_tool","parameters":{"y":2,"x":1}},{"type":"function","name":"a_tool"}]}`
	r2 := `{"model":"m","input":"hi","tools":[{"name":"a_tool","type":"function"},{"parameters":{"x":1,"y":2},"name":"b_tool","type":"function"}]}`
	w1 := httptest.NewRecorder()
	r.ServeHTTP(w1, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(r1)))
	w2 := httptest.NewRecorder()
	r.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(r2)))
	if w1.Code != http.StatusOK || w2.Code != http.StatusOK || w1.Body.String() != w2.Body.String() {
		t.Fatalf("responses canonicalization failed:\n1: %d %s\n2: %d %s", w1.Code, w1.Body.String(), w2.Code, w2.Body.String())
	}

	// Non-array tools field fails open without altering request.
	badTools := `{"model":"m","input":"hi","tools":"not-an-array"}`
	w3 := httptest.NewRecorder()
	r.ServeHTTP(w3, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(badTools)))
	if w3.Code != http.StatusOK || w3.Body.String() != badTools {
		t.Fatalf("fail-open failed: status=%d body=%s", w3.Code, w3.Body.String())
	}
}

func TestPrefixCacheDiagnosticsDetectsDriftAndCanonicalizationWin(t *testing.T) {
	upstream := modelServer(t, "m")
	defer upstream.Close()

	runSequence := func(canonicalize bool) (string, string) {
		t.Helper()
		cfg := config.Default()
		cfg.CanonicalizeTools = canonicalize
		cfg.PrefixCacheDiagnostics = true
		cfg.Endpoints = []config.EndpointConfig{{Name: "node-a", URL: upstream.URL}}
		r, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		r.Discover()

		var logs bytes.Buffer
		previous := log.Writer()
		log.SetOutput(&logs)
		t.Cleanup(func() { log.SetOutput(previous) })

		send := func(body string) {
			t.Helper()
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
			if w.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		}

		// Turn 1: new
		send(`{"model":"m","tools":[{"type":"function","function":{"name":"b"}},{"type":"function","function":{"name":"a"}}],"messages":[{"role":"system","content":"sys-v1"},{"role":"user","content":"secret-user-prompt-1"}]}`)
		// Turn 2: tools reordered (hit if canonicalize=true, miss_tools_changed if canonicalize=false)
		send(`{"model":"m","tools":[{"type":"function","function":{"name":"a"}},{"type":"function","function":{"name":"b"}}],"messages":[{"role":"system","content":"sys-v1"},{"role":"user","content":"secret-user-prompt-1"},{"role":"assistant","content":"ok"},{"role":"user","content":"next"}]}`)
		// Turn 3: system prompt changed -> miss_system_changed
		send(`{"model":"m","tools":[{"type":"function","function":{"name":"a"}},{"type":"function","function":{"name":"b"}}],"messages":[{"role":"system","content":"sys-v2"},{"role":"user","content":"secret-user-prompt-1"},{"role":"assistant","content":"ok"},{"role":"user","content":"next"},{"role":"assistant","content":"ok2"},{"role":"user","content":"third"}]}`)
		// Turn 4: history rewritten (assistant reply edited) -> miss_history_rewritten
		send(`{"model":"m","tools":[{"type":"function","function":{"name":"a"}},{"type":"function","function":{"name":"b"}}],"messages":[{"role":"system","content":"sys-v2"},{"role":"user","content":"secret-user-prompt-1"},{"role":"assistant","content":"EDITED"},{"role":"user","content":"next"}]}`)

		return scrapeRouterMetrics(t, r), logs.String()
	}

	metricsRaw, logsRaw := runSequence(false)
	for _, want := range []string{
		`llm_router_prefix_cache_events_total{endpoint="node-a",model="m",status="new"} 1`,
		`llm_router_prefix_cache_events_total{endpoint="node-a",model="m",status="miss_tools_changed"} 1`,
		`llm_router_prefix_cache_events_total{endpoint="node-a",model="m",status="miss_system_changed"} 1`,
		`llm_router_prefix_cache_events_total{endpoint="node-a",model="m",status="miss_history_rewritten"} 1`,
	} {
		if !strings.Contains(metricsRaw, want) {
			t.Fatalf("missing metric %s in:\n%s", want, metricsRaw)
		}
	}
	if strings.Contains(metricsRaw, "secret-user-prompt-1") || strings.Contains(logsRaw, "secret-user-prompt-1") {
		t.Fatal("prompt content leaked into telemetry or logs")
	}
	if !strings.Contains(logsRaw, `prefix="miss_tools_changed"`) {
		t.Fatalf("expected prefix drift in access log:\n%s", logsRaw)
	}

	metricsCanon, logsCanon := runSequence(true)
	for _, want := range []string{
		`llm_router_prefix_cache_events_total{endpoint="node-a",model="m",status="new"} 1`,
		`llm_router_prefix_cache_events_total{endpoint="node-a",model="m",status="hit"} 1`,
		`llm_router_prefix_cache_events_total{endpoint="node-a",model="m",status="miss_system_changed"} 1`,
		`llm_router_prefix_cache_events_total{endpoint="node-a",model="m",status="miss_history_rewritten"} 1`,
	} {
		if !strings.Contains(metricsCanon, want) {
			t.Fatalf("missing metric %s with canonicalization in:\n%s", want, metricsCanon)
		}
	}
	if strings.Contains(metricsCanon, `status="miss_tools_changed"`) {
		t.Fatalf("canonicalization should have prevented tools drift:\n%s", metricsCanon)
	}
	if !strings.Contains(logsCanon, `tools_canonicalized=true`) {
		t.Fatalf("expected tools_canonicalized=true in access log:\n%s", logsCanon)
	}
}

func TestPrefixTrackerLRUEvictionAndResponses(t *testing.T) {
	tracker := newPrefixTracker(2)
	for i := 0; i < 3; i++ {
		body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"conv-%d"}]}`, i)
		if got := tracker.observe("/v1/chat/completions", "auth", "", "ep", "m", []byte(body)); got != prefixStatusNew {
			t.Fatalf("conv-%d got %q, want new", i, got)
		}
	}
	// conv-0 was evicted when conv-2 was inserted.
	if got := tracker.observe("/v1/chat/completions", "auth", "", "ep", "m", []byte(`{"model":"m","messages":[{"role":"user","content":"conv-0"}]}`)); got != prefixStatusNew {
		t.Fatalf("evicted conv-0 got %q, want new", got)
	}

	// Responses API with instructions and conversation header.
	respTracker := newPrefixTracker(16)
	if got := respTracker.observe("/v1/responses", "auth", "conv-header-12345678", "ep", "m", []byte(`{"model":"m","instructions":"be brief","input":"hello"}`)); got != prefixStatusNew {
		t.Fatalf("turn 1 got %q", got)
	}
	if got := respTracker.observe("/v1/responses", "auth", "conv-header-12345678", "ep", "m", []byte(`{"model":"m","instructions":"be brief","previous_response_id":"resp_1"}`)); got != prefixStatusHit {
		t.Fatalf("stateful continuation got %q, want hit", got)
	}
	if got := respTracker.observe("/v1/responses", "auth", "conv-header-12345678", "ep", "m", []byte(`{"model":"m","instructions":"changed","previous_response_id":"resp_2"}`)); got != prefixStatusSystemChanged {
		t.Fatalf("instructions change got %q, want miss_system_changed", got)
	}
}

func TestCanonicalizeToolsWithAutoRouting(t *testing.T) {
	var forwarded string
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "worker", "object": "model", "supported_parameters": []string{"tools"}},
				},
			})
		case "/v1/chat/completions":
			data, _ := io.ReadAll(request.Body)
			forwarded = string(data)
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write(data)
		}
	}))
	defer upstream.Close()

	cfg := config.Default()
	cfg.CanonicalizeTools = true
	cfg.PrefixCacheDiagnostics = true
	cfg.Endpoints = []config.EndpointConfig{{Name: "node-a", URL: upstream.URL}}
	cfg.AutoRouting = &config.AutoRouting{
		SelectorModel: "worker",
		Candidates:    map[string]string{"worker": "handles tools"},
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.Discover()

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"auto","tools":[{"type":"function","function":{"name":"z"}},{"type":"function","function":{"name":"a"}}],"messages":[{"role":"user","content":"call tool"}]}`))
	req.Header.Set("X-LLM-Conversation-ID", "conv-auto-canonical-1234")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Index(forwarded, `"a"`) > strings.Index(forwarded, `"z"`) {
		t.Fatalf("auto routed tools not canonicalized: %s", forwarded)
	}
	metrics := scrapeRouterMetrics(t, r)
	if !strings.Contains(metrics, `llm_router_tools_canonicalized_total{changed="true",endpoint="node-a",model="worker"} 1`) ||
		!strings.Contains(metrics, `llm_router_prefix_cache_events_total{endpoint="node-a",model="worker",status="new"} 1`) {
		t.Fatalf("unexpected auto metrics:\n%s", metrics)
	}
}
