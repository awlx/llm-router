package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/awlx/llm-router/internal/config"
)

func (r *Router) models(writer http.ResponseWriter, caller principal) {
	r.mu.RLock()
	ids := make([]string, 0, len(r.snapshot.documents))
	for id := range r.snapshot.documents {
		if caller.allowsModel(id) {
			ids = append(ids, id)
		}
	}
	catalog := r.catalog()
	if catalog != nil {
		for alias, id := range catalog.models {
			if caller.allowsImport(alias) && r.visibleImport(r.snapshot, alias, id) {
				ids = append(ids, alias)
			}
		}
	}
	sort.Strings(ids)
	documents := make([]json.RawMessage, 0, len(ids))
	for _, id := range ids {
		doc := r.snapshot.documents[id]
		if doc == nil {
			doc = importDocument(id)
		}
		documents = append(documents, doc)
	}
	if r.auto != nil && autoNameFree(r.snapshot) && caller.allowsModel(config.AutoModel) {
		documents = append(documents, autoDocument)
	}
	r.mu.RUnlock()
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(modelDocument{Object: "list", Data: documents})
}

func (r *Router) model(writer http.ResponseWriter, id string, caller principal) {
	if !caller.allowsModel(id) {
		writeError(writer, http.StatusForbidden, fmt.Sprintf("model %q is not allowed for this API key", id), "invalid_request_error", "model_not_allowed")
		return
	}
	r.mu.RLock()
	document, ok := r.snapshot.documents[id]
	if catalog := r.catalog(); !ok && catalog != nil && r.visibleImport(r.snapshot, id, catalog.models[id]) {
		if !caller.allowsImport(id) {
			r.mu.RUnlock()
			writeError(writer, 403, "model not allowed", "invalid_request_error", "model_not_allowed")
			return
		}
		document, ok = importDocument(id), true
	}
	if !ok && id == config.AutoModel && r.auto != nil && autoNameFree(r.snapshot) {
		document, ok = autoDocument, true
	}
	r.mu.RUnlock()
	if !ok {
		writeError(writer, http.StatusNotFound, fmt.Sprintf("model %q does not exist", id), "invalid_request_error", "model_not_found")
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	_, _ = writer.Write(append(append(json.RawMessage(nil), document...), '\n'))
}

// ready reports 503 until discovery finds at least one routable model.
func (r *Router) ready(writer http.ResponseWriter) {
	r.mu.RLock()
	models := len(r.snapshot.models)
	r.mu.RUnlock()
	status, code := "ready", http.StatusOK
	if models == 0 {
		status, code = "not_ready", http.StatusServiceUnavailable
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(code)
	_ = json.NewEncoder(writer).Encode(map[string]any{"status": status, "models": models})
}

func (r *Router) health(writer http.ResponseWriter) {
	r.mu.RLock()
	payload := map[string]any{
		"status": "ok", "models": len(r.snapshot.models), "conflicts": r.snapshot.conflicts,
		"endpoint_errors": r.snapshot.errors, "unavailable_models": r.snapshot.unavailable, "updated_at": r.snapshot.updatedAt,
	}
	r.mu.RUnlock()
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(payload)
}

var proxyRoutes = map[string]bool{
	"/v1/chat/completions": true,
	"/v1/completions":      true,
	"/v1/responses":        true,
	"/v1/embeddings":       true,
}

// ServeHTTP routes a request to a local handler or to the endpoint that serves the model.
func (r *Router) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if r.cors(writer, request) {
		return
	}
	messages := request.Method == http.MethodPost && isMessagesPath(request.URL.Path)
	if messages {
		keys, auth := request.Header.Values("X-Api-Key"), request.Header.Values("Authorization")
		if len(keys) > 1 || len(auth) > 1 || (len(keys) == 1 && (keys[0] == "" || len(auth) != 0)) {
			messageError(writer, 401, "supply one API key")
			return
		}
		if len(keys) == 1 {
			request.Header.Set("Authorization", "Bearer "+keys[0])
		}
		request.Header.Del("X-Api-Key")
	}
	caller, status := r.authenticate(request)
	switch status {
	case authUnauthorized:
		writer.Header().Set("WWW-Authenticate", `Bearer realm="llm-router"`)
		if messages {
			messageError(writer, 401, "missing or invalid API key")
			return
		}
		writeError(writer, http.StatusUnauthorized, "missing or invalid API key", "invalid_request_error", "invalid_api_key")
		return
	case authForbidden:
		writeError(writer, http.StatusForbidden, "key cannot access this route", "invalid_request_error", "forbidden")
		return
	}
	switch {
	case request.URL.Path == "/metrics":
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			writer.Header().Set("Allow", "GET, HEAD")
			writeError(writer, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error", "method_not_allowed")
			return
		}
		r.metrics.handler.ServeHTTP(writer, request)
	case request.Method == http.MethodGet && request.URL.Path == "/health":
		r.health(writer)
	case request.Method == http.MethodGet && request.URL.Path == "/ready":
		r.ready(writer)
	case request.Method == http.MethodGet && request.URL.Path == "/v1/models":
		if !r.allowGuestNonProxyRate(writer, caller) {
			return
		}
		r.models(writer, caller)
	case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/v1/models/") && len(request.URL.Path) > len("/v1/models/"):
		if !r.allowGuestNonProxyRate(writer, caller) {
			return
		}
		r.model(writer, strings.TrimPrefix(request.URL.Path, "/v1/models/"), caller)
	case messages || request.Method == http.MethodPost && proxyRoutes[request.URL.Path]:
		r.proxy(writer, request, caller)
	default:
		writeError(writer, http.StatusNotFound, "route not found", "invalid_request_error", "not_found")
	}
}

func (r *Router) allowGuestNonProxyRate(writer http.ResponseWriter, caller principal) bool {
	if caller.limits == nil {
		return true
	}
	allowed, retryAfter := caller.limits.allowRate(caller.guest.name, caller.guest.requestsPerMinute)
	if allowed {
		return true
	}
	r.metrics.guestRequests.WithLabelValues(caller.guest.name, "", strconv.Itoa(http.StatusTooManyRequests), "rate_limited").Inc()
	writer.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	writeError(writer, http.StatusTooManyRequests, "rate limit exceeded", "rate_limit_error", "rate_limit_exceeded")
	return false
}
