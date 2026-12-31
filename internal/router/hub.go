package router

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/awlx/llm-router/internal/config"
	pb "github.com/awlx/llm-router/internal/federation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type hub struct {
	pb.UnimplementedFederationServer
	router *Router
	mu     sync.Mutex
	keys   map[string]*guestEntry
	nodes  map[string]*node
	queues map[string][]chan struct{}
	next   uint64
}

func (r *Router) StartFederation(ctx context.Context, stop context.CancelFunc) (func(), error) {
	if r.hub != nil {
		ln, err := net.Listen("tcp", r.config.Hub.Listen)
		if err != nil {
			return nil, err
		}
		s := grpc.NewServer(grpc.MaxRecvMsgSize(128<<10), grpc.MaxConcurrentStreams(config.MaxSlots+1+config.SponsorSlots))
		pb.RegisterFederationServer(s, r.hub)
		go func() {
			if err := s.Serve(ln); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
				log.Printf("federation listener failed: %v", err)
				stop()
			}
		}()
		return s.Stop, nil
	}
	if r.config.Contributor != nil {
		conn, err := r.connect(ctx)
		if err != nil {
			return nil, err
		}
		return func() { _ = conn.Close() }, nil
	}
	return func() {}, nil
}

type node struct {
	sponsor              *guestEntry
	key                  *guestEntry
	session              string
	importToken          string
	wantImports          bool
	stop                 chan struct{}
	models               map[string]int     // model ID -> effective limit, including paused models
	workers              map[*worker]string // reserved model, empty while idle
	slots, local, active int
	last                 time.Time
	latency              time.Duration
	lastPick             uint64
}

type worker struct {
	jobs chan *dispatch
	stop chan struct{}
}

type dispatch struct {
	ctx     context.Context
	job     *pb.Job
	replies chan *pb.Reply
}

func (h *hub) reload() error {
	users, err := config.LoadAccounts(h.router.config.Hub.UsersFile, config.Users)
	if err != nil {
		return err
	}
	cfg, err := config.LoadAccounts(h.router.config.Hub.ContributorsFile, config.Contributors)
	if err != nil {
		return err
	}
	_, keys, err := compileGuests(cfg)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.router.users == nil {
		h.router.users, err = newGuestManager(users, 0, nil)
	} else {
		err = h.router.users.load(users)
	}
	if err != nil {
		return err
	}
	h.keys = keys
	for name, n := range h.nodes {
		if !reflect.DeepEqual(keys[name], n.key) {
			h.remove(n)
		}
	}
	return nil
}

// Publish a single logical endpoint per model, regardless of pool size.
// Lock order is hub.mu before router.mu.
func (h *hub) publish() {
	r := h.router
	pool := &endpoint{config: config.EndpointConfig{Name: "federation"}}
	s := registrySnapshot{models: map[string]*endpoint{}, documents: map[string]json.RawMessage{}, updatedAt: time.Now()}
	for _, n := range h.nodes {
		if len(n.workers) == 0 {
			continue
		}
		for id := range n.models {
			raw, _ := json.Marshal(map[string]string{"id": id, "object": "model", "owned_by": "federation"})
			s.documents[id] = r.withMetadata(id, raw)
			s.models[id] = pool
		}
	}
	r.mu.Lock()
	r.snapshot = s
	r.mu.Unlock()
	h.wakeQueues()
}

func (h *hub) remove(n *node) {
	if h.nodes[n.key.name] == n {
		delete(h.nodes, n.key.name)
		close(n.stop)
		h.publish()
	}
}

func bearer(ctx context.Context) string {
	values := metadata.ValueFromIncomingContext(ctx, "authorization")
	if len(values) != 1 || !strings.HasPrefix(values[0], "Bearer ") {
		return ""
	}
	return strings.TrimPrefix(values[0], "Bearer ")
}

func (h *hub) register(token string) (*node, error) {
	if !strings.HasPrefix(token, config.Contributors.Prefix()) || len(token) > 128 {
		return nil, status.Error(codes.Unauthenticated, "invalid contributor credential")
	}
	var nonce [64]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, key := range h.keys {
		if key.disabled || !config.VerifyGuestKeyHash(token, key.salt, key.digest) {
			continue
		}
		if h.nodes[key.name] != nil {
			return nil, status.Error(codes.AlreadyExists, "contributor already connected")
		}
		n := &node{key: key, session: hex.EncodeToString(nonce[:32]), importToken: hex.EncodeToString(nonce[32:]), workers: map[*worker]string{}, stop: make(chan struct{})}
		h.nodes[key.name] = n
		return n, nil
	}
	return nil, status.Error(codes.Unauthenticated, "invalid contributor credential")
}

// A single reader per stream permits cancellation while Recv is blocked.
func receive[T any](ctx context.Context, recv func() (*T, error)) <-chan *T {
	out := make(chan *T)
	go func() {
		defer close(out)
		for {
			msg, err := recv()
			if err != nil {
				return
			}
			select {
			case out <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

func (n *node) acceptedModels(offer *pb.Offer, slots int) map[string]int {
	models := make(map[string]int)
	if limit := n.key.maxInFlightPerModel; limit > 0 {
		slots = min(slots, limit)
	}
	for _, id := range offer.Models {
		if id == "" || len(id) > 256 || id == "*" || id == config.AutoModel || !n.key.allowsModel(id) {
			continue
		}
		limit := slots
		if v, ok := offer.ModelSlots[id]; ok {
			limit = int(min(v, uint32(slots)))
		}
		// Legacy contributors drain the entire pool during local requests.
		if offer.Draining {
			limit = 0
		}
		models[id] = limit
	}
	return models
}

func (h *hub) CheckIn(stream pb.Federation_CheckInServer) error {
	n, err := h.register(bearer(stream.Context()))
	if err != nil {
		return err
	}
	defer func() { h.mu.Lock(); defer h.mu.Unlock(); h.remove(n) }()
	timeout := time.Duration(h.router.config.Hub.HeartbeatTimeoutSeconds) * time.Second
	offers := receive(stream.Context(), stream.Recv)
	for {
		select {
		case <-n.stop:
			return status.Error(codes.PermissionDenied, "contributor revoked")
		case <-time.After(timeout):
			return status.Error(codes.DeadlineExceeded, "heartbeat expired")
		case offer := <-offers:
			if offer == nil {
				return nil
			}
			if offer.Slots == 0 || offer.Slots > config.MaxSlots {
				return status.Error(codes.InvalidArgument, "invalid capacity")
			}
			slots := min(int(offer.Slots), max(1, n.key.maxInFlight))
			models := n.acceptedModels(offer, slots)
			var sponsor *guestEntry
			if s := offer.Sponsor; s != nil && n.key.allowSponsor {
				salt, digest, err := config.ParseGuestKeyHash(s.KeyHash)
				if err != nil || config.ValidateGuestName(s.Name) != nil {
					return status.Error(codes.InvalidArgument, "invalid sponsor")
				}
				sponsor = &guestEntry{name: n.key.name + "/" + s.Name, salt: salt, digest: digest, allowAll: true, maxInFlight: config.SponsorSlots}
			}
			h.mu.Lock()
			n.sponsor = sponsor
			n.wantImports = offer.WantImports && n.key.allowSponsor
			slotsChanged := n.slots != slots
			n.slots, n.local, n.last = slots, int(offer.LocalLoad), time.Now()
			if !reflect.DeepEqual(models, n.models) {
				n.models = models
				h.publish()
			} else if slotsChanged {
				h.wakeQueues()
			}
			ack := &pb.Lease{Session: n.session, Slots: uint32(slots), HeartbeatSeconds: uint32(timeout / time.Second / 3)}
			h.fillImports(n, ack)
			h.mu.Unlock()
			sent := make(chan error, 1)
			go func() { sent <- stream.Send(ack) }()
			select {
			case err := <-sent:
				if err != nil {
					return err
				}
			case <-n.stop:
				return status.Error(codes.PermissionDenied, "contributor revoked")
			case <-time.After(timeout):
				return status.Error(codes.DeadlineExceeded, "heartbeat stalled")
			}

		}
	}
}

func (h *hub) sponsored(token string) *guestEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, n := range h.nodes {
		s := n.sponsor
		if s != nil && len(n.models) > 0 && len(n.workers) > 0 && time.Since(n.last) < time.Duration(h.router.config.Hub.HeartbeatTimeoutSeconds)*time.Second && config.VerifyGuestKeyHash(token, s.salt, s.digest) {
			return s
		}
	}
	return nil
}

func (h *hub) attach(token string, w *worker) *node {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, n := range h.nodes {
		if n.session == token && len(n.workers) < n.slots {
			n.workers[w] = ""
			h.publish()
			return n
		}
	}
	return nil
}

func (h *hub) Worker(stream pb.Federation_WorkerServer) error {
	w := &worker{jobs: make(chan *dispatch, 1), stop: make(chan struct{})}
	n := h.attach(bearer(stream.Context()), w)
	if n == nil {
		return status.Error(codes.PermissionDenied, "invalid session or slot limit")
	}
	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if n.workers[w] != "" {
			n.active--
		}
		delete(n.workers, w)
		close(w.stop)
		h.publish()
	}()
	replies := receive(stream.Context(), stream.Recv)
	for {
		select {
		case <-n.stop:
			return nil
		case <-replies:
			return status.Error(codes.Aborted, "worker closed or unsolicited reply")
		case d := <-w.jobs:
			if err := h.exchange(stream, n, w, d, replies); err != nil {
				return err
			}
		}
	}
}

// Cancel only the affected worker RPC. Its replacement joins the same lease.
func (h *hub) exchange(stream pb.Federation_WorkerServer, n *node, w *worker, d *dispatch, replies <-chan *pb.Reply) error {
	sent := make(chan error, 1)
	start := time.Now()
	go func() { sent <- stream.Send(d.job) }()
	select {
	case err := <-sent:
		if err != nil {
			return err
		}
	case <-n.stop:
		return context.Canceled
	case <-d.ctx.Done():
		return d.ctx.Err()
	}
	first := true
	for {
		select {
		case <-n.stop:
			return context.Canceled
		case <-d.ctx.Done():
			return d.ctx.Err()
		case msg := <-replies:
			if msg == nil || msg.Id != d.job.Id || msg.Failed {
				return status.Error(codes.Aborted, "incomplete response")
			}
			if first {
				if msg.Status < 200 || msg.Status > 599 || (msg.Status >= 300 && msg.Status < 400) {
					return status.Error(codes.InvalidArgument, "invalid response status")
				}
				h.mu.Lock()
				n.latency = time.Since(start)
				h.mu.Unlock()
				first = false
			}
			if msg.Done {
				h.mu.Lock()
				n.active--
				n.workers[w] = ""
				h.wakeQueues()
				h.mu.Unlock()
			}
			select {
			case d.replies <- msg:
			case <-d.ctx.Done():
				return d.ctx.Err()
			case <-n.stop:
				return context.Canceled
			case <-stream.Context().Done():
				return context.Canceled
			}
			if msg.Done {
				return nil
			}
		}
	}
}

func (h *hub) prefer(n, other *node, affinity, model string) bool {
	// Rendezvous hashing keeps a conversation on the same available node without retaining history.
	if affinity != "" {
		a := sha256.Sum256([]byte(affinity + "\x00" + n.key.name))
		b := sha256.Sum256([]byte(affinity + "\x00" + other.key.name))
		return string(a[:]) > string(b[:])
	}
	a, b := n.modelActive(model)*other.models[model], other.modelActive(model)*n.models[model]
	if a != b {
		return a < b
	}
	a, b = (n.active+n.local)*other.slots, (other.active+other.local)*n.slots
	if a != b {
		return a < b
	}
	if n.latency != other.latency {
		return n.latency < other.latency
	}
	return n.lastPick < other.lastPick
}

// Count reservations from the live workers, so disconnects and model
// withdrawals cannot leave stale counters or reset an active reservation.
func (n *node) modelActive(id string) int {
	count := 0
	for _, model := range n.workers {
		if model == id {
			count++
		}
	}
	return count
}

// reserveLocked assigns a worker exactly once. The caller holds h.mu.
func (h *hub) reserveLocked(d *dispatch, affinity string, source *node) (*worker, string) {
	var best *node
	var selected *worker
	for _, n := range h.nodes {
		if n == source {
			continue
		}
		if n.active >= n.slots || n.models[d.job.Model] <= n.modelActive(d.job.Model) || time.Since(n.last) > time.Duration(h.router.config.Hub.HeartbeatTimeoutSeconds)*time.Second {
			continue
		}
		for w, model := range n.workers {
			if model != "" {
				continue
			}
			if best == nil || h.prefer(n, best, affinity, d.job.Model) {
				best, selected = n, w
			}
			break
		}
	}
	if best == nil {
		return nil, ""
	}
	h.next++
	d.job.Id = h.next
	best.lastPick = h.next
	best.active++
	best.workers[selected] = d.job.Model
	selected.jobs <- d
	return selected, best.key.name
}

func (h *hub) forward(writer http.ResponseWriter, req *http.Request, model string, body []byte, scope string, o *requestObservation, source *node) {
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	d := &dispatch{ctx: ctx, job: &pb.Job{Path: req.URL.Path, Model: model, Body: body}, replies: make(chan *pb.Reply)}
	affinity := ""
	if id := req.Header.Get(conversationHeader); conversationID.MatchString(id) {
		affinity = scope + "\x00" + model + "\x00" + id
	}
	w, name := h.reserve(d, affinity, source)
	o.model = model
	if w == nil {
		if ctx.Err() != nil {
			return
		}
		o.outcome = "concurrency_limited"
		writer.Header().Set("Retry-After", "1")
		writeError(writer, 429, "no available contributor slot", "rate_limit_error", "concurrency_limit_exceeded")
		return
	}
	o.endpoint, o.outcome = name, "completed"
	gauge := h.router.metrics.inflight.WithLabelValues(name, model)
	gauge.Inc()
	defer gauge.Dec()
	timer := time.NewTimer(time.Duration(h.router.config.ResponseHeaderTimeoutSeconds) * time.Second)
	defer timer.Stop()
	started := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			o.outcome = "upstream_error"
			writeError(writer, 504, "contributor timed out", "server_error", "upstream_timeout")
			return
		case <-w.stop:
			o.outcome = "upstream_error"
			if started {
				panic(http.ErrAbortHandler)
			}
			writeError(writer, 502, "contributor disconnected", "server_error", "upstream_unavailable")
			return
		case msg := <-d.replies:
			if !started {
				timer.Stop()
				started = true
				writer.Header().Set("Content-Type", "application/json")
				writer.Header().Set("X-Content-Type-Options", "nosniff")
				if msg.EventStream {
					writer.Header().Set("Content-Type", "text/event-stream")
				}
				writer.WriteHeader(int(msg.Status))
			}
			if len(msg.Data) > 0 {
				if _, err := writer.Write(msg.Data); err != nil {
					return
				}
			}
			if f, ok := writer.(http.Flusher); ok {
				f.Flush()
			}
			if msg.Done {
				return
			}
		}
	}
}
