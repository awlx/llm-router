package router

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/awlx/llm-router/internal/config"
)

const messagePrompt = `{"model":"m","max_tokens":30,"messages":[{"role":"user","content":"hello"}]}`

func messagesFixture(t *testing.T, handler http.HandlerFunc, configure func(*config.Config)) *Router {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			io.WriteString(w, `{"data":[{"id":"m"}]}`)
			return
		}
		if r.URL.RequestURI() != "/v1/chat/completions" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("Anthropic-Version") != "" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected upstream path or headers")
		}
		handler(w, r)
	}))
	t.Cleanup(s.Close)
	cfg := config.Default()
	cfg.Endpoints = []config.EndpointConfig{{Name: "local", URL: s.URL}}
	if configure != nil {
		configure(&cfg)
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.Discover()
	return r
}

func messagesPost(r *Router, path, body, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("X-Api-Key", key)
	}
	req.Header.Set("Cookie", "private=fixture")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestMessagesToolsAndImages(t *testing.T) {
	r := messagesFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer backend" {
			t.Error("missing endpoint credential")
		}
		var chat struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
				Calls   []chatCall      `json:"tool_calls"`
				ToolID  string          `json:"tool_call_id"`
			} `json:"messages"`
			Choice    string            `json:"tool_choice"`
			Tools     []json.RawMessage `json:"tools"`
			Effort    string            `json:"reasoning_effort"`
			MaxTokens int               `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&chat); err != nil {
			t.Error(err)
			return
		}
		m := chat.Messages
		if len(m) != 4 || m[0].Role != "system" || string(m[0].Content) != `"system"` || !strings.Contains(string(m[1].Content), "data:image/png;base64,YQ==") || len(m[2].Calls) != 1 || m[2].Calls[0].Function.Arguments != `{"x":1}` || m[3].Role != "tool" || m[3].ToolID != "t" || string(m[3].Content) != `"done"` || chat.Choice != "required" || len(chat.Tools) != 1 || chat.Effort != "high" || chat.MaxTokens != 120 {
			t.Errorf("bad translation: %+v", chat)
		}
		io.WriteString(w, `{"choices":[{"message":{"reasoning_content":"plan","content":"ok","tool_calls":[{"id":"a","function":{"name":"lookup","arguments":"{\"x\":2}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":22,"completion_tokens":9}}`)
	}, func(c *config.Config) { c.ClientAPIKey = "client"; c.Endpoints[0].APIKey = "backend" })
	body := `{"model":"m","max_tokens":120,"system":[{"type":"text","text":"system"}],"messages":[
	{"role":"user","content":[{"type":"text","text":"image"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YQ=="}}]},
	{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"lookup","input":{"x":1}}]},
	{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"done"}]}]}],
	"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"},"thinking":{"type":"enabled","budget_tokens":50}}`
	rec := messagesPost(r, "/v1/messages?beta=true", body, "client")
	var result struct {
		Content []messageBlock `json:"content"`
		Stop    string         `json:"stop_reason"`
		Usage   map[string]int `json:"usage"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || len(result.Content) != 3 || result.Content[0].Thinking != "plan" || result.Content[1].Text != "ok" || string(result.Content[2].Input) != `{"x":2}` || result.Stop != "tool_use" || result.Usage["input_tokens"] != 22 || result.Usage["output_tokens"] != 9 {
		t.Fatal(rec.Body.String())
	}
}

func TestMessagesPermissionsAndCount(t *testing.T) {
	var calls atomic.Int32
	guest, key := mustGuestEntry(t, "reader", []string{"m"}, 1, 3, 1024, false)
	r := messagesFixture(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }, func(c *config.Config) {
		c.GuestsFile = filepath.Join(t.TempDir(), "guests.json")
		writeGuestsFile(t, c.GuestsFile, guest)
	})
	if got := messagesPost(r, "/v1/messages", messagePrompt, "bad"); got.Code != 401 || !strings.Contains(got.Body.String(), `"authentication_error"`) {
		t.Fatal(got.Body.String())
	}
	req := guestRequest("POST", "/v1/messages", messagePrompt, key, "", "")
	req.Header.Set("x-api-key", "other")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatal("accepted competing credentials")
	}
	if got := messagesPost(r, countPath, strings.Replace(messagePrompt, `"max_tokens":30,`, "", 1), key); got.Code != 200 || got.Header().Get("X-Token-Count-Estimated") != "true" || strings.TrimSpace(got.Body.String()) != `{"input_tokens":5}` {
		t.Fatal(got.Code, got.Body.String())
	}
	if got := messagesPost(r, countPath, strings.Replace(messagePrompt, `"m"`, `"hidden"`, 1), key); got.Code != 403 || !strings.Contains(got.Body.String(), "permission_error") {
		t.Fatal(got.Body.String())
	}
	if got := messagesPost(r, "/v1/messages", strings.Repeat("x", 1025), key); got.Code != 413 {
		t.Fatal(got.Code)
	}
	if got := messagesPost(r, "/v1/messages", messagePrompt, key); got.Code != 429 || got.Header().Get("Retry-After") == "" {
		t.Fatal(got.Code)
	}
	if calls.Load() != 0 {
		t.Fatal("estimate or denied request reached upstream")
	}
}

func TestMessagesAutoAndErrors(t *testing.T) {
	r := messagesFixture(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(data), `"model":"m"`) || r.Header.Get("Authorization") != "" {
			t.Error("expected selected model without credentials")
		}
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(429)
		io.WriteString(w, `{"error":{"message":"busy"}}`)
	}, func(c *config.Config) {
		c.AutoRouting = &config.AutoRouting{SelectorModel: "m", Candidates: map[string]string{"m": "test"}}
	})
	got := messagesPost(r, "/v1/messages", strings.Replace(messagePrompt, `"m"`, `"auto"`, 1), "dummy")
	if got.Code != 429 || got.Header().Get("Retry-After") != "7" || got.Header().Get(selectedHeader) != "m" || !strings.Contains(got.Body.String(), "rate_limit_error") {
		t.Fatal(got.Code, got.Header(), got.Body.String())
	}
	for _, body := range []string{`{}`, strings.Replace(messagePrompt, `"hello"`, `[{"type":"unsupported"}]`, 1), strings.Replace(messagePrompt, `"model"`, `"model":"other","model"`, 1)} {
		if rec := messagesPost(r, "/v1/messages", body, ""); rec.Code != 400 {
			t.Fatal(rec.Code)
		}
	}
}

func TestMessagesInvalidReplies(t *testing.T) {
	for _, tc := range []struct {
		stream bool
		reply  string
		code   int
		marker string
	}{
		{false, `{"choices":[]}`, 502, `"type":"api_error"`},
		{false, `{"choices":[{"message":{"tool_calls":[{"id":"x","function":{"name":"f","arguments":"{"}}]}}]}`, 502, `"type":"api_error"`},
		{true, "data: {\"choices\":[{\"delta\":{\"content\":\"start\"}}]}\n\n", 200, "event: error"},
		{true, "data: not-json\n\n", 502, `"type":"api_error"`},
	} {
		rec := httptest.NewRecorder()
		w := messageWriter{dst: rec, header: make(http.Header), stream: tc.stream}
		for _, b := range []byte(tc.reply) {
			if _, err := w.Write([]byte{b}); err != nil {
				t.Fatal(err)
			}
		}
		w.finish()
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.marker) || strings.Contains(rec.Body.String(), "event: message_stop") {
			t.Fatal(rec.Code, rec.Body.String())
		}
	}
}

func TestMessagesStream(t *testing.T) {
	release := make(chan struct{})
	r := messagesFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"plan\"}}]}\r\n\r\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		for _, event := range []string{
			`{"choices":[{"delta":{"content":"hello"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"foo","arguments":"{\"x\":"}},{"index":1,"id":"b","function":{"name":"bar","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"2}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7}}`,
			`[DONE]`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}, nil)
	api := httptest.NewServer(r)
	defer api.Close()
	client := api.Client()
	client.Timeout = 5 * time.Second
	res, err := client.Post(api.URL+"/v1/messages", "application/json", strings.NewReader(strings.Replace(messagePrompt, `"max_tokens"`, `"stream":true,"max_tokens"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal(res.Header)
	}
	scanner := bufio.NewScanner(res.Body)
	var events, inputs []string
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		var e struct {
			Type  string `json:"type"`
			Delta struct {
				Thinking string `json:"thinking"`
				Partial  string `json:"partial_json"`
				Stop     string `json:"stop_reason"`
			} `json:"delta"`
			Usage map[string]int `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &e); err != nil {
			t.Fatal(err)
		}
		events = append(events, e.Type)
		if e.Delta.Thinking == "plan" {
			close(release)
		}
		if e.Delta.Partial != "" {
			inputs = append(inputs, e.Delta.Partial)
		}
		if e.Type == "message_delta" && (e.Usage["output_tokens"] != 7 || e.Delta.Stop != "tool_use") {
			t.Fatal(data)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(events, ",") != "message_start,"+strings.Repeat("content_block_start,content_block_delta,content_block_stop,", 4)+"message_delta,message_stop" || strings.Join(inputs, ";") != `{"x":2};{}` {
		t.Fatal(events, inputs)
	}
}
