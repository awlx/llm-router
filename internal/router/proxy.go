package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/awlx/llm-router/internal/config"
)

type requestIdentity struct {
	Model string `json:"model"`
}

var errBodyTooLarge = errors.New("request body is too large")

func readModel(request *http.Request, maxBytes int64) (string, []byte, error) {
	if request.Body == nil {
		return "", nil, errors.New("request body is required")
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, maxBytes+1))
	request.Body.Close()
	if err != nil {
		return "", nil, err
	}
	if int64(len(body)) > maxBytes {
		return "", nil, errBodyTooLarge
	}
	request.Body = io.NopCloser(bytes.NewReader(body))
	request.ContentLength = int64(len(body))
	request.TransferEncoding = nil
	request.Header.Del("Transfer-Encoding")
	var identity requestIdentity
	if err := json.Unmarshal(body, &identity); err != nil || identity.Model == "" {
		return "", nil, errors.New("valid JSON model field is required")
	}
	return identity.Model, body, nil
}

// setModelField returns body with its model field set to model. It rejects a body with
// more than one model field in different letter case, which decoders resolve differently.
func setModelField(body []byte, model string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	found := false
	for key := range fields {
		if strings.EqualFold(key, "model") {
			if found {
				return nil, errors.New("ambiguous model field")
			}
			found = true
			delete(fields, key)
		}
	}
	fields["model"], _ = json.Marshal(model)
	return marshalJSONNoEscapeHTML(fields)
}

func callerAuthScope(request *http.Request, caller principal) string {
	if caller.kind == principalUser {
		return "user:" + caller.guest.name
	}
	if caller.kind == principalGuest && caller.guest != nil {
		return "guest:" + caller.guest.name
	}
	return request.Header.Get("Authorization")
}

func (r *Router) observePrefix(path, authScope, convID, endpointName, model string, body []byte, observation *requestObservation) {
	if r.prefix == nil || (path != "/v1/chat/completions" && path != "/v1/responses") {
		return
	}
	if status := r.prefix.observe(path, authScope, convID, endpointName, model, body); status != "" {
		observation.prefixStatus = status
		r.metrics.prefixCacheEvents.WithLabelValues(endpointName, model, status).Inc()
	}
}

func (r *Router) proxy(writer http.ResponseWriter, request *http.Request, caller principal) {
	writer, observation := r.observe(writer, request)
	observation.guest = caller.guestName()
	defer observation.finish(request)
	var adapter *messageWriter
	if isMessagesPath(request.URL.Path) {
		adapter = &messageWriter{dst: writer, header: make(http.Header)}
		writer = adapter
		defer adapter.finish()
	}
	maxBytes := r.config.MaxRequestBytes
	if caller.limits != nil {
		if allowed, retryAfter := caller.limits.allowRate(caller.guest.name, caller.guest.requestsPerMinute); !allowed {
			observation.outcome = "rate_limited"
			writer.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeError(writer, http.StatusTooManyRequests, "rate limit exceeded", "rate_limit_error", "rate_limit_exceeded")
			return
		}
		release, ok := caller.limits.acquireSlot(caller.guest.slotKey(), caller.guest.maxInFlight)
		if !ok {
			observation.outcome = "concurrency_limited"
			writer.Header().Set("Retry-After", "1")
			writeError(writer, http.StatusTooManyRequests, "concurrency limit exceeded", "rate_limit_error", "concurrency_limit_exceeded")
			return
		}
		defer release()
		if caller.guest.maxRequestBytes > 0 && caller.guest.maxRequestBytes < maxBytes {
			maxBytes = caller.guest.maxRequestBytes
		}
	}
	model, body, err := readModel(request, maxBytes)
	if errors.Is(err, errBodyTooLarge) {
		writeError(writer, http.StatusRequestEntityTooLarge, err.Error(), "invalid_request_error", "request_too_large")
		return
	}
	if err != nil {
		writeError(writer, http.StatusBadRequest, err.Error(), "invalid_request_error", "invalid_request")
		return
	}
	observation.requestedModel = model
	if !caller.allowsModel(model) {
		observation.outcome = "model_not_allowed"
		writeError(writer, http.StatusForbidden, fmt.Sprintf("model %q is not allowed for this API key", model), "invalid_request_error", "model_not_allowed")
		return
	}
	if adapter != nil {
		count := request.URL.Path == countPath
		if catalog := r.catalog(); catalog != nil && r.visibleImport(r.currentSnapshot(), model, catalog.models[model]) && !caller.allowsImport(model) {
			observation.outcome = "model_not_allowed"
			writeError(writer, 403, "model not allowed", "invalid_request_error", "model_not_allowed")
			return
		}
		chat, stream, estimate, err := translateMessages(body, model, count)
		if err != nil {
			writeError(writer, 400, err.Error(), "invalid_request_error", "invalid_request")
			return
		}
		if count {
			s := r.currentSnapshot()
			catalog := r.catalog()
			if s.documents[model] == nil && !(model == config.AutoModel && r.auto != nil && autoNameFree(s)) && !(catalog != nil && r.visibleImport(s, model, catalog.models[model])) {
				writeError(writer, 404, "model not found", "invalid_request_error", "model_not_found")
				return
			}
			observation.model, observation.outcome = model, "completed"
			adapter.count(estimate)
			return
		}
		if int64(len(chat)) > maxBytes {
			writeError(writer, 413, "translated request is too large", "invalid_request_error", "request_too_large")
			return
		}
		adapter.model, adapter.stream, adapter.estimate = model, stream, estimate
		body = chat
		request = request.Clone(request.Context())
		request.URL.Path = "/v1/chat/completions"
		request.URL.RawPath, request.URL.RawQuery = "", ""
		request.Body = io.NopCloser(bytes.NewReader(body))
		request.ContentLength = int64(len(body))
		request.Trailer = nil
		headers := http.Header{"Content-Type": {"application/json"}}
		for _, key := range []string{"Authorization", conversationHeader} {
			for _, v := range request.Header.Values(key) {
				headers.Add(key, v)
			}
		}
		request.Header = headers
	}
	authScope := callerAuthScope(request, caller)
	if r.forwardImport(writer, request, caller, model, body, observation) {
		return
	}
	convID := request.Header.Get(conversationHeader)
	if r.auto != nil && model == config.AutoModel &&
		(request.URL.Path == "/v1/chat/completions" || request.URL.Path == "/v1/responses") {
		selected, upstream, rewritten := r.routeAuto(writer, request, body, observation, caller)
		if upstream != nil {
			r.observePrefix(request.URL.Path, authScope, convID, upstream.config.Name, selected, rewritten, observation)
			r.forward(writer, request, upstream, selected, observation, caller)
		}
		return
	}
	r.mu.RLock()
	conflict := append([]string(nil), r.snapshot.conflicts[model]...)
	upstream := r.snapshot.models[model]
	unavailable := r.snapshot.unavailable[model]
	r.mu.RUnlock()
	if len(conflict) > 0 {
		observation.model, observation.outcome = model, "conflict"
		writeError(writer, http.StatusConflict, fmt.Sprintf("model %q is served by more than one endpoint", model), "invalid_request_error", "model_conflict")
		return
	}
	if unavailable != "" {
		observation.endpoint, observation.model, observation.outcome = unavailable, model, "endpoint_unavailable"
		writer.Header().Set("Retry-After", strconv.Itoa(r.config.DiscoveryIntervalSeconds))
		writeError(writer, http.StatusServiceUnavailable, fmt.Sprintf("model %q is temporarily unavailable", model), "server_error", "model_unavailable")
		return
	}
	if upstream == nil {
		observation.outcome = "unknown_model"
		writeError(writer, http.StatusNotFound, fmt.Sprintf("model %q does not exist", model), "invalid_request_error", "model_not_found")
		return
	}
	if r.config.CanonicalizeTools {
		updated, hasTools, changed := canonicalizeToolsBody(body, request.URL.Path)
		if hasTools {
			r.metrics.toolsCanonicalized.WithLabelValues(upstream.config.Name, model, strconv.FormatBool(changed)).Inc()
			if changed {
				body = updated
				request.Body = io.NopCloser(bytes.NewReader(body))
				request.ContentLength = int64(len(body))
				observation.toolsCanonicalized = true
			}
		}
	}
	if r.hub != nil {
		r.hub.forward(writer, request, model, body, authScope, observation, caller.source)
		return
	}
	if upstream.config.ModelPrefix != "" {
		updated, err := setModelField(body, upstream.upstreamModel(model))
		if err != nil {
			observation.model, observation.outcome = model, "invalid_request"
			writeError(writer, http.StatusBadRequest, "valid JSON object with one model field is required", "invalid_request_error", "invalid_request")
			return
		}
		body = updated
		request.Body = io.NopCloser(bytes.NewReader(body))
		request.ContentLength = int64(len(body))
	}
	r.observePrefix(request.URL.Path, authScope, convID, upstream.config.Name, model, body, observation)
	r.forward(writer, request, upstream, model, observation, caller)
}

func (r *Router) forward(writer http.ResponseWriter, request *http.Request, upstream *endpoint, model string, observation *requestObservation, caller principal) {
	if r.config.Contributor != nil {
		r.trackLocal(model, upstream, 1)
		defer r.trackLocal(model, upstream, -1)
	}
	observation.endpoint, observation.model, observation.outcome = upstream.config.Name, model, "completed"
	inflight := r.metrics.inflight.WithLabelValues(upstream.config.Name, model)
	inflight.Inc()
	defer inflight.Dec()
	if r.config.ClientAPIKey != "" || caller.kind == principalGuest || isMessagesPath(observation.route) {
		// Do not send the router or guest API key to the server. An endpoint api_key is set again by the proxy.
		request.Header.Del("Authorization")
	}
	upstream.proxy.ServeHTTP(writer, request)
}
