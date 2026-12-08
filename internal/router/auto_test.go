package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/awlx/llm-router/internal/config"
)

const autoTestChat = `{"model":"auto","messages":[{"role":"user","content":"review this"}],"stream":true}`

type autoFixture struct {
	router     *Router
	fastDown   *atomic.Bool
	gateModels *atomic.Value
}

func newAutoFixture(t *testing.T, selector http.HandlerFunc) autoFixture {
	t.Helper()
	gateModels := &atomic.Value{}
	gateModels.Store(`{"data":[{"id":"selector"}]}`)
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gate-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, gateModels.Load().(string))
		case "/v1/chat/completions":
			selector(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gate.Close)
	fast, fastDown := flakyEchoServer(t, "fast")
	strong := modelServer(t, "strong")
	t.Cleanup(strong.Close)
	cfg := config.Default()
	cfg.Endpoints = []config.EndpointConfig{{Name: "gate", URL: gate.URL, APIKey: "gate-key"}, {Name: "fast", URL: fast.URL}, {Name: "strong", URL: strong.URL}}
	cfg.AutoRouting = &config.AutoRouting{
		SelectorModel: "selector", SelectorTimeoutMS: 500, FallbackModel: "strong",
		Candidates: map[string]string{"fast": "Routine tasks", "strong": "Complex work"},
	}
	cfg.ModelMetadata = map[string]map[string]json.RawMessage{
		"fast": {"max_model_len": json.RawMessage(`1025`)},
		"strong": {
			"context_length":       json.RawMessage(`2049`),
			"architecture":         json.RawMessage(`{"input_modalities":["text","image"]}`),
			"supported_parameters": json.RawMessage(`["tools","response_format"]`),
		},
	}
	router, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	router.Discover()
	return autoFixture{router: router, fastDown: fastDown, gateModels: gateModels}
}

// flakyEchoServer serves one model and echoes chat requests until it is marked down.
func flakyEchoServer(t *testing.T, id string) (*httptest.Server, *atomic.Bool) {
	t.Helper()
	down := &atomic.Bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": id}}})
		case "/v1/chat/completions", "/v1/responses":
			body, _ := io.ReadAll(r.Body)
			if r.Header.Get(conversationHeader) != "" {
				http.Error(w, "conversation header forwarded", http.StatusBadRequest)
				return
			}
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, down
}

func responsesRequest(router http.Handler, id, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	if id != "" {
		request.Header.Set(conversationHeader, id)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func TestAutoResponsesSelectsAndPinsHistory(t *testing.T) {
	var calls atomic.Int32
	fixture := newAutoFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		if len(payload.Messages) != 2 || payload.Messages[1].Content != "routine lookup" {
			t.Errorf("selector input: %+v", payload)
		}
		choice := "1"
		if calls.Add(1) > 1 {
			choice = "2"
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"`+choice+`"}}]}`)
	})
	first := `{"model":"auto","instructions":"private instructions","input":[{"role":"user","content":[{"type":"input_text","text":"routine lookup"}]}],"store":false,"metadata":{"test":"preserve"}}`
	followup := `{"model":"auto","instructions":"changed instructions","input":[{"role":"user","content":[{"type":"input_text","text":"routine lookup"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"the answer","annotations":[]}]},{"role":"user","content":"follow up"}],"store":false}`
	for _, body := range []string{first, followup, followup} {
		response := responsesRequest(fixture.router, "", body)
		var got, want any
		if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(strings.Replace(body, `"auto"`, `"fast"`, 1)), &want); err != nil {
			t.Fatal(err)
		}
		if response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "fast" || !reflect.DeepEqual(got, want) {
			t.Fatalf("Responses request changed: %d %v %s", response.Code, response.Header(), response.Body)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("selector calls=%d, want 1", calls.Load())
	}
	// Identical first turns can be separate chats; a follow-up must not guess between pins.
	if response := responsesRequest(fixture.router, "", first); response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "strong" {
		t.Fatalf("independent selection: %d %s", response.Code, response.Body)
	}
	response := responsesRequest(fixture.router, "", followup)
	if response.Code != http.StatusConflict || decodeAPIError(t, response).Code != "auto_ambiguous" {
		t.Fatalf("ambiguous history: %d %s", response.Code, response.Body)
	}
}

func TestAutoResponsesCapabilities(t *testing.T) {
	tests := []struct {
		name, fields string
	}{
		{"images", `"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,private"}]}]`},
		{"tools", `"input":"lookup","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`},
		{"tool history", `"input":[{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"result"},{"role":"user","content":"summarize"}]`},
		{"structured output", `"input":"extract","text":{"format":{"type":"json_schema","name":"result","schema":{"type":"object"}}}`},
		{"output limit", `"input":"lookup","max_output_tokens":1025`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			fixture := newAutoFixture(t, selectorReply(&calls, "1"))
			body := `{"model":"auto",` + test.fields + `}`
			response := responsesRequest(fixture.router, "", body)
			if response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "strong" {
				t.Fatalf("capability filtering: %d %s", response.Code, response.Body)
			}
			if calls.Load() != 0 {
				t.Fatalf("selector called with only one eligible model: %d", calls.Load())
			}
		})
	}
}

func TestAutoResponsesStatefulContinuationRequiresPin(t *testing.T) {
	var calls atomic.Int32
	fixture := newAutoFixture(t, selectorReply(&calls, "1"))
	id := "response-conversation-123"
	for _, field := range []string{`"previous_response_id":"resp_123"`, `"conversation":"conv_123"`} {
		body := `{"model":"auto","input":"next",` + field + `}`
		response := responsesRequest(fixture.router, "", body)
		if response.Code != http.StatusBadRequest || decodeAPIError(t, response).Code != "invalid_conversation_id" {
			t.Fatalf("unidentified continuation: %d %s", response.Code, response.Body)
		}
		response = responsesRequest(fixture.router, id, body)
		if response.Code != http.StatusConflict || decodeAPIError(t, response).Code != "auto_missing_pin" {
			t.Fatalf("missing pin: %d %s", response.Code, response.Body)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("continuation selected a new model: %d", calls.Load())
	}
	response := responsesRequest(fixture.router, id, `{"model":"auto","input":"first"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("initial turn: %d %s", response.Code, response.Body)
	}
	for _, body := range []string{
		`{"model":"auto","input":"next","previous_response_id":"resp_123"}`,
		`{"model":"auto","previous_response_id":"resp_456"}`,
		`{"model":"auto","input":"next","conversation":"conv_123"}`,
	} {
		response = responsesRequest(fixture.router, id, body)
		if response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "fast" {
			t.Fatalf("pinned continuation: %d %s", response.Code, response.Body)
		}
	}
	response = responsesRequest(fixture.router, id, `{"model":"auto","previous_response_id":"resp_456","tools":[{"type":"function","name":"lookup"}]}`)
	if response.Code != http.StatusConflict || decodeAPIError(t, response).Code != "auto_incompatible" {
		t.Fatalf("incompatible continuation: %d %s", response.Code, response.Body)
	}
	if calls.Load() != 1 {
		t.Fatalf("selector calls=%d, want 1", calls.Load())
	}
}

func TestAutoResponsesRejectsUnsupportedInput(t *testing.T) {
	var calls atomic.Int32
	fixture := newAutoFixture(t, selectorReply(&calls, "1"))
	for _, fields := range []string{
		`"input":42`, `"input":null`, `"input":[]`, `"input":[null]`,
		`"input":[{"role":"user","content":[{"type":"input_file","file_id":"f1"}]}]`,
		`"input":"lookup","tools":[{"type":"web_search"}]`,
		`"input":[{"type":"item_reference","id":"msg_123"}]`,
		`"input":"lookup","max_output_tokens":-1`,
	} {
		response := responsesRequest(fixture.router, "", `{"model":"auto",`+fields+`}`)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", fields, response.Code, response.Body)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("invalid input reached selector: %d", calls.Load())
	}
}

func TestAutoResponsesStreamingAndExplicitRoute(t *testing.T) {
	const stream = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"fast\"}}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":\"fast\"}}\n\n"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"fast"}]}`)
		case "/v1/responses":
			calls.Add(1)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			if body["model"] != "fast" || body["stream"] != true {
				t.Errorf("upstream request: %v", body)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, stream)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	cfg := config.Default()
	cfg.Endpoints = []config.EndpointConfig{{Name: "fast", URL: upstream.URL}}
	cfg.AutoRouting = &config.AutoRouting{SelectorModel: "unused", Candidates: map[string]string{"fast": "Routine work"}}
	router, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	router.Discover()
	for _, model := range []string{"auto", "fast"} {
		response := responsesRequest(router, "", `{"model":"`+model+`","input":"hello","stream":true}`)
		if response.Code != http.StatusOK || response.Body.String() != stream || response.Header().Get("Content-Type") != "text/event-stream" {
			t.Fatalf("%s streaming: %d %v %s", model, response.Code, response.Header(), response.Body)
		}
		wantHeader := ""
		if model == "auto" {
			wantHeader = "fast"
		}
		if response.Header().Get(selectedHeader) != wantHeader {
			t.Fatalf("%s selected header=%q", model, response.Header().Get(selectedHeader))
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("upstream calls=%d, want 2", calls.Load())
	}
}

func autoRequest(router http.Handler, id, auth, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	if id != "" {
		request.Header.Set(conversationHeader, id)
	}
	if auth != "" {
		request.Header.Set("Authorization", auth)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func selectorReply(calls *atomic.Int32, choice string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"`+choice+`"}}]}`)
	}
}

func TestAutoSelectsOnceAndPinsEndpoint(t *testing.T) {
	var calls atomic.Int32
	fixture := newAutoFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		for _, want := range []string{`"model":"selector"`, "1: Routine tasks", "2: Complex work", "review this", `"stream":false`} {
			if !strings.Contains(string(body), want) {
				t.Errorf("selector request missing %q: %s", want, body)
			}
		}
		if r.Header.Get(conversationHeader) != "" {
			t.Error("selector received the conversation header")
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"1"}}]}`)
	})
	router := fixture.router
	id := "946bd366-f970-47d5-9c85-d221addf4a40"
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- autoRequest(router, id, "Bearer test", autoTestChat) }()
	}
	var want map[string]any
	if err := json.Unmarshal([]byte(strings.Replace(autoTestChat, `"auto"`, `"fast"`, 1)), &want); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		response := <-results
		var got map[string]any
		if response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "fast" ||
			json.Unmarshal(response.Body.Bytes(), &got) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body)
		}
	}
	toolChat := strings.Replace(autoTestChat, `"stream":true`, `"tools":[{"type":"function","function":{"name":"lookup"}}]`, 1)
	if response := autoRequest(router, id, "Bearer test", toolChat); response.Code != http.StatusConflict || decodeAPIError(t, response).Code != "auto_incompatible" {
		t.Fatalf("incompatible pinned request: %d %s", response.Code, response.Body)
	}
	if response := autoRequest(router, id, "Bearer another-test", toolChat); response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "strong" {
		t.Fatalf("compatible candidate for another caller: %d %s", response.Code, response.Body)
	}
	// The same model on another endpoint must not move an existing pin.
	router.mu.Lock()
	models := router.snapshot.models
	router.snapshot.models = map[string]*endpoint{"fast": models["strong"], "strong": models["strong"], "selector": models["selector"]}
	router.mu.Unlock()
	if response := autoRequest(router, id, "Bearer test", autoTestChat); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("moved pinned model: %d %s", response.Code, response.Body)
	}
	if calls.Load() != 1 {
		t.Fatalf("selector calls = %d, want 1", calls.Load())
	}
}

func TestAutoRejectsInvalidSelectionAndUsesConfiguredFallback(t *testing.T) {
	var calls atomic.Int32
	router := newAutoFixture(t, selectorReply(&calls, "3")).router
	if response := autoRequest(router, "invalid id", "", autoTestChat); response.Code != http.StatusBadRequest || decodeAPIError(t, response).Code != "invalid_conversation_id" {
		t.Fatalf("invalid conversation ID: %d %s", response.Code, response.Body)
	}
	id := "596bd366-f970-47d5-9c85-d221addf4a40"
	oversized := strings.Replace(autoTestChat, `"stream":true`, `"max_completion_tokens":2049`, 1)
	if response := autoRequest(router, id, "", oversized); response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("no eligible model: %d %s", response.Code, response.Body)
	}
	for range 2 {
		if response := autoRequest(router, id, "", autoTestChat); response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "strong" {
			t.Fatalf("fallback: %d %s", response.Code, response.Body)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("selector calls = %d, want 1", calls.Load())
	}
	metrics := scrapeRouterMetrics(t, router)
	for _, want := range []string{
		`llm_router_auto_routing_duration_seconds_count{result="fallback"} 1`,
		`llm_router_auto_routing_duration_seconds_count{result="pinned"} 1`,
		`llm_router_requests_total{code="200",endpoint="strong",model="strong",outcome="completed",route="/v1/chat/completions"} 2`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics do not contain %s", want)
		}
	}
}

func TestAutoPinsCopilotConversationByMessageHistory(t *testing.T) {
	var calls atomic.Int32
	fixture := newAutoFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		choice := "1"
		if calls.Add(1) == 2 {
			choice = "2"
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"`+choice+`"}}]}`)
	})
	router := fixture.router
	first := `{"model":"auto","messages":[{"role":"system","content":"client system prompt"},{"role":"user","content":"first chat question"}]}`
	response := autoRequest(router, "", "", first)
	if response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "fast" {
		t.Fatalf("first turn: %d %s", response.Code, response.Body)
	}

	followup := `{"model":"auto","messages":[{"role":"system","content":"updated client system prompt"},{"role":"user","content":"first chat question"},{"role":"assistant","content":"answer from fast"},{"role":"user","content":"follow up"}]}`
	response = autoRequest(router, "", "", followup)
	if response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "fast" {
		t.Fatalf("same conversation switched models: %d %s", response.Code, response.Body)
	}
	response = autoRequest(router, "", "", followup)
	if response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "fast" {
		t.Fatalf("follow-up retry switched models: %d %s", response.Code, response.Body)
	}

	newChat := `{"model":"auto","messages":[{"role":"system","content":"updated client system prompt"},{"role":"user","content":"a different first question"}]}`
	response = autoRequest(router, "", "", newChat)
	if response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "strong" {
		t.Fatalf("new conversation did not select independently: %d %s", response.Code, response.Body)
	}
	if calls.Load() != 2 {
		t.Fatalf("selector calls = %d, want one per conversation", calls.Load())
	}
}

func TestAutoRejectsAmbiguousCopilotHistory(t *testing.T) {
	var calls atomic.Int32
	fixture := newAutoFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		choice := "1"
		if calls.Add(1) == 2 {
			choice = "2"
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"`+choice+`"}}]}`)
	})
	router := fixture.router
	first := `{"model":"auto","messages":[{"role":"user","content":"same first question"}]}`
	for i, model := range []string{"fast", "strong"} {
		response := autoRequest(router, "", "", first)
		if response.Code != http.StatusOK || response.Header().Get(selectedHeader) != model {
			t.Fatalf("conversation %d: %d %s", i+1, response.Code, response.Body)
		}
	}

	ambiguous := `{"model":"auto","messages":[{"role":"user","content":"same first question"},{"role":"assistant","content":"same reply"},{"role":"user","content":"follow up"}]}`
	response := autoRequest(router, "", "", ambiguous)
	if response.Code != http.StatusConflict || decodeAPIError(t, response).Code != "auto_ambiguous" {
		t.Fatalf("ambiguous history: %d %s", response.Code, response.Body)
	}
	if calls.Load() != 2 {
		t.Fatalf("ambiguous history called selector: calls=%d", calls.Load())
	}
}

func TestAutoPinWaitsForEndpointInGracePeriod(t *testing.T) {
	var calls atomic.Int32
	fixture := newAutoFixture(t, selectorReply(&calls, "1"))
	router := fixture.router
	id := "a46bd366-f970-47d5-9c85-d221addf4a40"
	if response := autoRequest(router, id, "", autoTestChat); response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "fast" {
		t.Fatalf("first turn: %d %s", response.Code, response.Body)
	}
	fixture.fastDown.Store(true)
	router.Discover()
	response := autoRequest(router, id, "", autoTestChat)
	if response.Code != http.StatusServiceUnavailable || decodeAPIError(t, response).Code != "model_unavailable" || response.Header().Get("Retry-After") == "" {
		t.Fatalf("pinned endpoint in grace: %d %v %s", response.Code, response.Header(), response.Body)
	}
	fixture.fastDown.Store(false)
	router.Discover()
	if response := autoRequest(router, id, "", autoTestChat); response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "fast" {
		t.Fatalf("after recovery: %d %s", response.Code, response.Body)
	}
	if calls.Load() != 1 {
		t.Fatalf("selector calls = %d, want 1", calls.Load())
	}
}

func TestAutoKeepsExactRoutesAndListsVirtualModel(t *testing.T) {
	var calls atomic.Int32
	fixture := newAutoFixture(t, selectorReply(&calls, "1"))
	router := fixture.router
	body := `{"model":"fast","messages":[{"role":"user","content":"hi"}]}`
	response := autoRequest(router, "", "", body)
	if response.Code != http.StatusOK || response.Body.String() != body || response.Header().Get(selectedHeader) != "" {
		t.Fatalf("exact route changed: %d %v %s", response.Code, response.Header(), response.Body)
	}
	completions := httptest.NewRecorder()
	router.ServeHTTP(completions, httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"auto","prompt":"hi"}`)))
	if completions.Code != http.StatusNotFound {
		t.Fatalf("auto outside chat completions: %d %s", completions.Code, completions.Body)
	}
	if calls.Load() != 0 {
		t.Fatalf("selector calls = %d, want 0", calls.Load())
	}
	for _, path := range []string{"/v1/models", "/v1/models/auto"} {
		listed := httptest.NewRecorder()
		router.ServeHTTP(listed, httptest.NewRequest(http.MethodGet, path, nil))
		if listed.Code != http.StatusOK || !strings.Contains(listed.Body.String(), `"id":"auto"`) {
			t.Fatalf("%s: %d %s", path, listed.Code, listed.Body)
		}
	}

	// An endpoint that advertises the reserved ID disables the virtual model instead of shadowing it.
	fixture.gateModels.Store(`{"data":[{"id":"selector"},{"id":"auto","owned_by":"upstream"}]}`)
	router.Discover()
	if response := autoRequest(router, "b46bd366-f970-47d5-9c85-d221addf4a40", "", autoTestChat); response.Code != http.StatusConflict {
		t.Fatalf("reserved ID conflict: %d %s", response.Code, response.Body)
	}
	listed := httptest.NewRecorder()
	router.ServeHTTP(listed, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if strings.Count(listed.Body.String(), `"id":"auto"`) != 1 || strings.Contains(listed.Body.String(), `"owned_by":"llm-router"`) {
		t.Fatalf("models list: %s", listed.Body)
	}
}

func TestAutoRoutingCompactionModel(t *testing.T) {
	var selectorCalls atomic.Int32
	fixture := newAutoFixture(t, func(w http.ResponseWriter, r *http.Request) {
		selectorCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]string{"content": "2"}}}})
	})
	fixture.router.auto.config.CompactionModel = "fast"

	// 1. Standalone compaction via system prompt bypasses selector and routes to compaction_model.
	sysBody := `{"model":"auto","messages":[{"role":"system","content":"You are summarizing conversations for context compaction."},{"role":"user","content":"` + strings.Repeat("complex debugging trace ", 400) + `"}]}`
	res := autoRequest(fixture.router, "c1111111-1111-1111-1111-111111111111", "", sysBody)
	if res.Code != http.StatusOK || res.Header().Get(selectedHeader) != "fast" {
		t.Fatalf("system compaction: status=%d selected=%q body=%s", res.Code, res.Header().Get(selectedHeader), res.Body)
	}
	if selectorCalls.Load() != 0 {
		t.Fatalf("selectorCalls = %d, want 0", selectorCalls.Load())
	}

	// 2. Compaction instruction at the tail of a >8 KiB user prompt is still detected.
	tailBody := `{"model":"auto","messages":[{"role":"user","content":"` + strings.Repeat("a", 9000) + `\n\nSummarize the conversation above into a concise handoff."}]}`
	res = autoRequest(fixture.router, "c2222222-2222-2222-2222-222222222222", "", tailBody)
	if res.Code != http.StatusOK || res.Header().Get(selectedHeader) != "fast" || selectorCalls.Load() != 0 {
		t.Fatalf("tail compaction: status=%d selected=%q calls=%d", res.Code, res.Header().Get(selectedHeader), selectorCalls.Load())
	}

	// 3. Responses API instructions compaction also routes to compaction_model.
	respReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"auto","instructions":"Produce a conversation summary for context compaction.","input":"long transcript"}`))
	respReq.Header.Set(conversationHeader, "c3333333-3333-3333-3333-333333333333")
	respRec := httptest.NewRecorder()
	fixture.router.ServeHTTP(respRec, respReq)
	if respRec.Code != http.StatusOK || respRec.Header().Get(selectedHeader) != "fast" || selectorCalls.Load() != 0 {
		t.Fatalf("responses compaction: status=%d selected=%q calls=%d", respRec.Code, respRec.Header().Get(selectedHeader), selectorCalls.Load())
	}

	// 4. Warm in-place compaction on an already-pinned strong conversation stays pinned to strong.
	convID := "c4444444-4444-4444-4444-444444444444"
	res = autoRequest(fixture.router, convID, "", `{"model":"auto","messages":[{"role":"user","content":"debug race condition"}]}`)
	if res.Code != http.StatusOK || res.Header().Get(selectedHeader) != "strong" || selectorCalls.Load() != 1 {
		t.Fatalf("initial strong pin: status=%d selected=%q calls=%d", res.Code, res.Header().Get(selectedHeader), selectorCalls.Load())
	}
	res = autoRequest(fixture.router, convID, "", `{"model":"auto","messages":[{"role":"user","content":"debug race condition"},{"role":"assistant","content":"found it"},{"role":"user","content":"Summarize this conversation."}]}`)
	if res.Code != http.StatusOK || res.Header().Get(selectedHeader) != "strong" || selectorCalls.Load() != 1 {
		t.Fatalf("warm pinned compaction switched model: status=%d selected=%q calls=%d", res.Code, res.Header().Get(selectedHeader), selectorCalls.Load())
	}

	// 5. Compaction prompt with tools does not bypass to a non-tool compaction_model.
	toolBody := `{"model":"auto","tools":[{"type":"function","function":{"name":"f"}}],"messages":[{"role":"system","content":"Summarize this conversation."},{"role":"user","content":"go"}]}`
	res = autoRequest(fixture.router, "c5555555-5555-5555-5555-555555555555", "", toolBody)
	if res.Code != http.StatusOK || res.Header().Get(selectedHeader) != "strong" {
		t.Fatalf("tool compaction: status=%d selected=%q", res.Code, res.Header().Get(selectedHeader))
	}

	// 6. If compaction_model is down, selection falls back normally to the remaining candidate.
	fixture.fastDown.Store(true)
	fixture.router.Discover()
	res = autoRequest(fixture.router, "c6666666-6666-6666-6666-666666666666", "", sysBody)
	if res.Code != http.StatusOK || res.Header().Get(selectedHeader) != "strong" {
		t.Fatalf("compaction fallback when fast is down: status=%d selected=%q", res.Code, res.Header().Get(selectedHeader))
	}
}
