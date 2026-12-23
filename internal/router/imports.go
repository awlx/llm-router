package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/awlx/llm-router/internal/config"
	pb "github.com/awlx/llm-router/internal/federation"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Never add imports to the local registry: workers, offers and auto use only that registry.
type importCatalog struct {
	ctx     context.Context
	client  pb.FederationClient
	token   string
	expires time.Time
	models  map[string]string
}

func (r *Router) updateImports(ctx context.Context, client pb.FederationClient, lease *pb.Lease) {
	c := r.config.Contributor
	if len(c.ImportModels) == 0 || lease.ImportToken == "" || (c.SponsorFile != "" && r.sponsor.Load() == nil) {
		r.imports.Store(nil)
		return
	}
	catalog := &importCatalog{ctx: ctx, client: client, token: lease.ImportToken, expires: time.Now().Add(3 * time.Duration(lease.HeartbeatSeconds) * time.Second), models: map[string]string{}}
	for _, id := range lease.ImportModels {
		if id == "" || len(id) > 256 || id == "*" || id == config.AutoModel || strings.HasPrefix(id, c.ImportPrefix) {
			continue
		}
		if slices.Contains(c.ImportModels, "*") || slices.Contains(c.ImportModels, id) {
			catalog.models[c.ImportPrefix+id] = id
		}
	}
	r.imports.Store(catalog)
}

func (r *Router) catalog() *importCatalog {
	c := r.imports.Load()
	if c == nil || c.ctx.Err() != nil || !time.Now().Before(c.expires) || (r.config.Contributor.SponsorFile != "" && r.sponsor.Load() == nil) {
		return nil
	}
	return c
}

func (p principal) allowsImport(id string) bool {
	return p.kind != principalGuest || p.guest.allowed[id]
}

func (r *Router) visibleImport(s registrySnapshot, alias, remote string) bool {
	if remote == "" || s.documents[alias] != nil || len(s.conflicts[alias]) != 0 {
		return false
	}
	prefer := r.config.Contributor.PreferLocal
	return prefer != nil && !*prefer || s.models[remote] == nil
}

func importDocument(alias string) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{"id": alias, "object": "model", "owned_by": "hub"})
	return raw
}

func (r *Router) forwardImport(w http.ResponseWriter, req *http.Request, caller principal, alias string, body []byte, o *requestObservation) bool {
	catalog := r.catalog()
	if catalog == nil {
		return false
	}
	id := catalog.models[alias]
	if !r.visibleImport(r.currentSnapshot(), alias, id) {
		return false
	}
	if !caller.allowsImport(alias) {
		o.outcome = "model_not_allowed"
		writeError(w, 403, "model not allowed", "invalid_request_error", "model_not_allowed")
		return true
	}
	if !validJobModel(body, alias) {
		writeError(w, 400, "invalid import model", "invalid_request_error", "invalid_request")
		return true
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		writeError(w, 400, "invalid request", "invalid_request_error", "invalid_request")
		return true
	}
	fields["model"], _ = json.Marshal(id)
	payload, err := json.Marshal(fields)
	if err != nil {
		writeError(w, 400, "invalid request", "invalid_request_error", "invalid_request")
		return true
	}
	o.endpoint, o.model, o.outcome = "hub", alias, "completed"
	gauge := r.metrics.inflight.WithLabelValues("hub", alias)
	gauge.Inc()
	defer gauge.Dec()
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	stop := context.AfterFunc(catalog.ctx, cancel)
	defer stop()
	timer := time.AfterFunc(time.Duration(r.config.ResponseHeaderTimeoutSeconds)*time.Second, cancel)
	defer timer.Stop()
	stream, err := catalog.client.Import(withToken(ctx, catalog.token))
	if err == nil {
		frame := &pb.Job{Model: id, Path: req.URL.Path}
		if conv := req.Header.Get(conversationHeader); conversationID.MatchString(conv) {
			frame.ConversationId = conv
		}
		for len(payload) > 0 {
			size := min(len(payload), 64<<10)
			frame.Body, payload = payload[:size], payload[size:]
			frame.Last = len(payload) == 0
			if err = stream.Send(frame); err != nil {
				break
			}
			frame = &pb.Job{}
		}
		if err == nil {
			err = stream.CloseSend()
		}
		if err == io.EOF {
			_, err = stream.Recv()
		}
	}
	started := false
	for err == nil {
		var msg *pb.Reply
		msg, err = stream.Recv()
		if err != nil {
			break
		}
		if !started {
			if msg.Status < 200 || msg.Status > 599 {
				break
			}
			timer.Stop()
			started = true
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if msg.EventStream {
				w.Header().Set("Content-Type", "text/event-stream")
			}
			if msg.Status == 429 {
				w.Header().Set("Retry-After", "1")
			}
			w.WriteHeader(int(msg.Status))
		}
		if len(msg.Data) > 0 {
			if _, err = w.Write(msg.Data); err != nil {
				return true
			}
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if msg.Done {
			return true
		}
	}
	if req.Context().Err() != nil {
		return true
	}
	if started {
		panic(http.ErrAbortHandler)
	}
	o.outcome = "upstream_error"
	switch status.Code(err) {
	case codes.ResourceExhausted:
		o.outcome = "concurrency_limited"
		w.Header().Set("Retry-After", "1")
		writeError(w, 429, "hub slot busy", "rate_limit_error", "concurrency_limit_exceeded")
	case codes.OutOfRange:
		writeError(w, 413, "request too large", "invalid_request_error", "request_too_large")
	default:
		writeError(w, 503, "hub unavailable", "server_error", "model_unavailable")
	}
	return true
}
