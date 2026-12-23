package router

import (
	"bytes"
	"context"
	"net/http"
	"time"

	"github.com/awlx/llm-router/internal/config"
	pb "github.com/awlx/llm-router/internal/federation"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The lease authorizes imports only while the caller also supplies capacity.
// The caller holds h.mu.
func (h *hub) canImport(n *node) bool {
	return h.nodes[n.key.name] == n && n.wantImports && len(n.models) > 0 && len(n.workers) > 0 &&
		time.Since(n.last) < time.Duration(h.router.config.Hub.HeartbeatTimeoutSeconds)*time.Second
}

func (h *hub) fillImports(source *node, ack *pb.Lease) {
	if !h.canImport(source) {
		return
	}
	ack.ImportToken = source.importToken
	seen := map[string]bool{}
	for _, n := range h.nodes {
		if n == source || len(n.workers) == 0 {
			continue
		}
		for id := range n.models {
			if !seen[id] {
				seen[id] = true
				ack.ImportModels = append(ack.ImportModels, id)
			}
		}
	}
}

func (h *hub) importer(token string) (*node, *guestEntry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, n := range h.nodes {
		if token != "" && token == n.importToken && h.canImport(n) {
			if n.sponsor != nil {
				return n, n.sponsor
			}
			return n, &guestEntry{name: n.key.name + "/import", allowAll: true, maxInFlight: config.SponsorSlots}
		}
	}
	return nil, nil
}

// Import reuses HTTP inference validation, accounting and worker cancellation.
// A caller cannot supply client headers, an upstream URL or a dispatch target.
func (h *hub) Import(stream pb.Federation_ImportServer) (err error) {
	source, user := h.importer(bearer(stream.Context()))
	if source == nil {
		return status.Error(codes.PermissionDenied, "inactive import lease")
	}
	release, ok := h.router.users.acquireSlot(user.slotKey(), user.maxInFlight)
	if !ok {
		return status.Error(codes.ResourceExhausted, "sponsored slot busy")
	}
	defer release()
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	go func() {
		select {
		case <-source.stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	var body bytes.Buffer
	var first *pb.Job
	frames := receive(ctx, stream.Recv)
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
upload:
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return status.Error(codes.DeadlineExceeded, "import upload timeout")
		case frame := <-frames:
			if frame == nil {
				return status.Error(codes.InvalidArgument, "incomplete import")
			}
			if first == nil {
				if !proxyRoutes[frame.Path] || frame.Model == "" {
					return status.Error(codes.InvalidArgument, "invalid import")
				}
				first = frame
			} else if frame.Path != "" || frame.Model != "" || frame.ConversationId != "" {
				return status.Error(codes.InvalidArgument, "unexpected metadata after first import frame")
			}
			if int64(body.Len()+len(frame.Body)) > h.router.config.MaxRequestBytes {
				return status.Error(codes.OutOfRange, "request too large")
			}
			body.Write(frame.Body)
			if frame.Last {
				break upload
			}
		}
	}
	if !validJobModel(body.Bytes(), first.Model) {
		return status.Error(codes.InvalidArgument, "invalid import model")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, first.Path, &body)
	if err != nil {
		return status.Error(codes.InvalidArgument, "invalid path")
	}
	if conversationID.MatchString(first.ConversationId) {
		req.Header.Set(conversationHeader, first.ConversationId)
	}
	w := &importWriter{stream: stream, header: make(http.Header), cancel: cancel}
	defer func() {
		if p := recover(); p != nil {
			if p != http.ErrAbortHandler {
				panic(p)
			}
			err = status.Error(codes.Aborted, "incomplete upstream response")
		}
	}()
	h.router.proxy(w, req, principal{kind: principalUser, guest: user, source: source})
	if w.err != nil {
		return w.err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return stream.Send(&pb.Reply{Done: true})
}

type importWriter struct {
	stream pb.Federation_ImportServer
	header http.Header
	cancel context.CancelFunc
	err    error
}

func (w *importWriter) Header() http.Header { return w.header }
func (w *importWriter) WriteHeader(code int) {
	w.err = w.stream.Send(&pb.Reply{Status: uint32(code), EventStream: w.header.Get("Content-Type") == "text/event-stream"})
	if w.err != nil {
		w.cancel()
	}
}
func (w *importWriter) Write(data []byte) (int, error) {
	if w.err == nil {
		w.err = w.stream.Send(&pb.Reply{Data: bytes.Clone(data)})
	}
	if w.err != nil {
		w.cancel()
		return 0, w.err
	}
	return len(data), nil
}
