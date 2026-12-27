package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/awlx/llm-router/internal/config"
	pb "github.com/awlx/llm-router/internal/federation"
)

// namedEchoServer serves one model, echoes request bodies and names itself in a header.
func namedEchoServer(t *testing.T, name, id string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(writer, `{"object":"list","data":[{"id":"`+id+`","object":"model","owned_by":"`+name+`"}]}`)
		case "/v1/chat/completions", "/v1/responses", "/v1/embeddings":
			body, _ := io.ReadAll(request.Body)
			writer.Header().Set("Content-Type", "application/json")
			writer.Header().Set("X-Test-Server", name)
			_, _ = writer.Write(body)
		default:
			http.NotFound(writer, request)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func forwardedModel(t *testing.T, body []byte) string {
	t.Helper()
	var fields struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatalf("forwarded body %s: %v", body, err)
	}
	return fields.Model
}

func TestModelPrefixSeparatesDuplicateIDs(t *testing.T) {
	local := namedEchoServer(t, "local", "same-model")
	remote := namedEchoServer(t, "remote", "same-model")
	router := testRouter(t,
		config.EndpointConfig{Name: "local", URL: local.URL},
		config.EndpointConfig{Name: "remote", URL: remote.URL, ModelPrefix: "annika/"},
	)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var list struct {
		Data []struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data) != 2 || list.Data[0].ID != "annika/same-model" || list.Data[0].OwnedBy != "remote" || list.Data[0].Object != "model" ||
		list.Data[1].ID != "same-model" || list.Data[1].OwnedBy != "local" {
		t.Fatalf("models=%s", response.Body)
	}
	if conflicts := router.currentSnapshot().conflicts; len(conflicts) != 0 {
		t.Fatalf("conflicts=%v", conflicts)
	}

	body := `{"model":"annika/same-model","messages":[{"role":"user","content":"<hello> & bye"}],"stream":false}`
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	if response.Code != http.StatusOK || response.Header().Get("X-Test-Server") != "remote" || forwardedModel(t, response.Body.Bytes()) != "same-model" {
		t.Fatalf("prefixed route: status=%d server=%q body=%s", response.Code, response.Header().Get("X-Test-Server"), response.Body)
	}
	if !strings.Contains(response.Body.String(), `"<hello> & bye"`) {
		t.Fatalf("message content changed: %s", response.Body)
	}

	body = `{"model":"same-model","messages":[{"role":"user","content":"hello"}]}`
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	if response.Code != http.StatusOK || response.Header().Get("X-Test-Server") != "local" || response.Body.String() != body {
		t.Fatalf("unprefixed route must forward the body unchanged: status=%d server=%q body=%s", response.Code, response.Header().Get("X-Test-Server"), response.Body)
	}

	for _, unknown := range []string{"annika/", "annika/annika/same-model"} {
		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unknown+`"}`)))
		if response.Code != http.StatusNotFound {
			t.Fatalf("%q: status=%d body=%s", unknown, response.Code, response.Body)
		}
	}
}

func TestModelPrefixSingleModelAndMetadata(t *testing.T) {
	remote := namedEchoServer(t, "remote", "vision")
	cfg := config.Default()
	cfg.Endpoints = []config.EndpointConfig{{Name: "remote", URL: remote.URL, ModelPrefix: "annika/"}}
	cfg.ModelMetadata = map[string]map[string]json.RawMessage{
		"annika/vision": {"architecture": json.RawMessage(`{"input_modalities":["text","image"]}`)},
	}
	router, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	router.Discover()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/models/annika/vision", nil))
	var document struct {
		ID           string `json:"id"`
		OwnedBy      string `json:"owned_by"`
		Architecture struct {
			InputModalities []string `json:"input_modalities"`
		} `json:"architecture"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &document) != nil ||
		document.ID != "annika/vision" || document.OwnedBy != "remote" || strings.Join(document.Architecture.InputModalities, ",") != "text,image" {
		t.Fatalf("status=%d body=%s", response.Code, response.Body)
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/models/vision", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("unprefixed ID of a prefixed endpoint: status=%d", response.Code)
	}
}

func TestModelPrefixRejectsAmbiguousModelField(t *testing.T) {
	remote := namedEchoServer(t, "remote", "m")
	router := testRouter(t, config.EndpointConfig{Name: "remote", URL: remote.URL, ModelPrefix: "annika/"})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"Model":"other","model":"annika/m"}`)))
	if response.Code != http.StatusBadRequest || decodeAPIError(t, response).Code != "invalid_request" {
		t.Fatalf("status=%d body=%s", response.Code, response.Body)
	}
}

func TestModelPrefixEmbeddings(t *testing.T) {
	remote := namedEchoServer(t, "remote", "embed")
	router := testRouter(t, config.EndpointConfig{Name: "remote", URL: remote.URL, ModelPrefix: "annika-"})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"annika-embed","input":"hello"}`)))
	if response.Code != http.StatusOK || forwardedModel(t, response.Body.Bytes()) != "embed" {
		t.Fatalf("status=%d body=%s", response.Code, response.Body)
	}
}

func TestModelPrefixAutoRouting(t *testing.T) {
	var selectorModel atomic.Value
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"selector"}]}`)
		case "/v1/chat/completions":
			body, _ := io.ReadAll(r.Body)
			selectorModel.Store(forwardedModel(t, body))
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"1"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gate.Close)
	fast, _ := flakyEchoServer(t, "fast")
	strong := namedEchoServer(t, "strong", "strong")
	cfg := config.Default()
	cfg.Endpoints = []config.EndpointConfig{
		{Name: "gate", URL: gate.URL, ModelPrefix: "gate/"},
		{Name: "fast", URL: fast.URL, ModelPrefix: "remote/"},
		{Name: "strong", URL: strong.URL},
	}
	cfg.AutoRouting = &config.AutoRouting{
		SelectorModel: "gate/selector", SelectorTimeoutMS: 500, FallbackModel: "remote/fast",
		Candidates: map[string]string{"remote/fast": "Routine tasks", "strong": "Complex work"},
	}
	router, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	router.Discover()
	response := autoRequest(router, "946bd366-f970-47d5-9c85-d221addf4a40", "Bearer test", autoTestChat)
	if response.Code != http.StatusOK || response.Header().Get(selectedHeader) != "remote/fast" || forwardedModel(t, response.Body.Bytes()) != "fast" {
		t.Fatalf("status=%d headers=%v body=%s", response.Code, response.Header(), response.Body)
	}
	if got, _ := selectorModel.Load().(string); got != "selector" {
		t.Fatalf("selector received model %q, want %q", got, "selector")
	}
}

func TestModelPrefixContributorJob(t *testing.T) {
	remote := namedEchoServer(t, "remote", "m")
	cfg := config.Default()
	cfg.Endpoints = []config.EndpointConfig{{Name: "remote", URL: remote.URL, ModelPrefix: "annika/"}}
	cfg.Contributor = &config.Contributor{OfferModels: []string{"annika/m"}, MaxInFlight: 1}
	router, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	router.Discover()
	var code uint32
	var data []byte
	job := &pb.Job{Model: "annika/m", Path: "/v1/chat/completions", Body: []byte(`{"model":"annika/m","messages":[]}`)}
	err = router.execute(context.Background(), func(reply *pb.Reply) error {
		if reply.Status != 0 {
			code = reply.Status
		}
		data = append(data, reply.Data...)
		return nil
	}, job)
	if err != nil || code != http.StatusOK || forwardedModel(t, data) != "m" {
		t.Fatalf("code=%d err=%v body=%s", code, err, data)
	}
}
