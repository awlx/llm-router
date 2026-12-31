package router

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/awlx/llm-router/internal/config"
	pb "github.com/awlx/llm-router/internal/federation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

func account(t *testing.T, kind config.AccountKind, name string, models ...string) (config.GuestConfig, string) {
	t.Helper()
	key := kind.Prefix() + "fixture-" + name
	hash, err := config.HashGuestKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return config.GuestConfig{Name: name, AllowedModels: models, KeyPrefix: key[:len(kind.Prefix())+6], KeyHash: hash, MaxInFlight: 1}, key
}

func waitPool(t *testing.T, ok func() bool) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(until) {
			t.Fatal("federation state did not converge")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHubQueue(t *testing.T) {
	cfg := &config.Hub{HeartbeatTimeoutSeconds: 45, QueueTimeoutSeconds: 120, MaxQueuePerModel: 2}
	w := &worker{jobs: make(chan *dispatch, 1)}
	n := &node{key: &guestEntry{name: "example"}, slots: 1, last: time.Now(), models: map[string]int{"m": 0, "other": 1}, workers: map[*worker]string{w: ""}}
	h := &hub{router: &Router{config: config.Config{Hub: cfg}}, nodes: map[string]*node{"example": n}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	enqueue := func(ctx context.Context, id string, depth int) <-chan *worker {
		result := make(chan *worker, 1)
		go func() {
			got, _ := h.reserve(&dispatch{ctx: ctx, job: &pb.Job{Model: "m", Body: []byte(id)}}, "", nil)
			result <- got
		}()
		waitPool(t, func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.queues["m"]) == depth })
		return result
	}
	canceled, stop := context.WithCancel(ctx)
	defer stop()
	head := enqueue(canceled, "cancel", 1)
	first := enqueue(ctx, "first", 2)
	if got, _ := h.reserve(&dispatch{ctx: ctx, job: &pb.Job{Model: "m"}}, "", nil); got != nil {
		t.Fatal("accepted overflow")
	}
	stop()
	select {
	case got := <-head:
		if got != nil {
			t.Fatal("dispatched canceled request")
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not free queue space")
	}
	second := enqueue(ctx, "second", 2)
	if got, _ := h.reserve(&dispatch{ctx: ctx, job: &pb.Job{Model: "other"}}, "", nil); got != w {
		t.Fatal("blocked unrelated model")
	}
	<-w.jobs
	for i, result := range []<-chan *worker{first, second} {
		h.mu.Lock()
		n.active = 0
		n.workers[w] = ""
		n.models["m"] = 1
		h.wakeQueues()
		h.mu.Unlock()
		select {
		case got := <-result:
			if got != w || string((<-w.jobs).job.Body) != []string{"first", "second"}[i] {
				t.Fatal("wrong dispatch order")
			}
		case <-time.After(time.Second):
			t.Fatal("queue did not advance")
		}
	}
}

func TestHubQueueTimeout(t *testing.T) {
	h := &hub{router: &Router{config: config.Config{Hub: &config.Hub{QueueTimeoutSeconds: 1, MaxQueuePerModel: 1}}}}
	rec := httptest.NewRecorder()
	start := time.Now()
	h.forward(rec, httptest.NewRequest("POST", "/", nil), "m", nil, "", &requestObservation{}, nil)
	if time.Since(start) < time.Second || rec.Code != 429 || rec.Header().Get("Retry-After") == "" || len(h.queues) != 0 {
		t.Fatal("expected timeout with retry hint and queue cleanup")
	}
}

func TestFederation(t *testing.T) {
	dir := t.TempDir()
	user, key := account(t, config.Users, "alice", "m")
	user.MaxInFlight = 3
	a, ka := account(t, config.Contributors, "a", "m")
	a.AllowSponsor = true
	b, kb := account(t, config.Contributors, "b", "*")
	b.MaxInFlight = 2
	sponsor, sk := account(t, config.Sponsors, "operator", "*")
	cfg := config.Default()
	cfg.ClientAPIKey = "admin"
	cfg.Hub = &config.Hub{HeartbeatTimeoutSeconds: 3, UsersFile: filepath.Join(dir, "users.json"), ContributorsFile: filepath.Join(dir, "contributors.json")}
	save := func(kind config.AccountKind, entries ...config.GuestConfig) {
		t.Helper()
		if err := config.SaveAccounts(filepath.Join(dir, string(kind)+".json"), kind, entries); err != nil {
			t.Fatal(err)
		}
	}
	save(config.Users, user)
	save(config.Contributors, a, b)
	save(config.Sponsors, sponsor)
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	l := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	pb.RegisterFederationServer(server, h.hub)
	go server.Serve(l)
	defer server.Stop()
	conn, err := grpc.NewClient("passthrough:///local", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return l.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := pb.NewFederationClient(conn)
	api := httptest.NewServer(h)
	defer api.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, token := range []string{"", ka, sk, "admin", "sk-lr-dummy"} {
		if serveWithKey(h, "GET", "/v1/models", token).Code != 401 {
			t.Fatal("accepted non-user")
		}
	}
	bad, err := client.CheckIn(withToken(ctx, key))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bad.Recv(); err == nil {
		t.Fatal("user registered a node")
	}
	canceled := make(chan struct{}, 4)
	var localOnly atomic.Bool
	join := func(token string, models []string, sponsorFile string) (*Router, context.CancelFunc) {
		t.Helper()
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			expectedClient := ""
			if token == ka && localOnly.Load() && r.Method == "POST" {
				expectedClient = "127.0.0.1"
			}
			if r.Header.Get("Authorization") != "Bearer backend" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Forwarded-For") != expectedClient {
				t.Error("incorrect upstream headers")
			}
			if r.URL.Path == "/v1/models" {
				if token == ka {
					io.WriteString(w, `{"data":[{"id":"m"},{"id":"private"}]}`)
				} else {
					io.WriteString(w, `{"data":[{"id":"m"},{"id":"other"},{"id":"private"}]}`)
				}
				return
			}
			data, _ := io.ReadAll(r.Body)
			if strings.Contains(string(data), `"stream":true`) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: first\n\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				canceled <- struct{}{}
				return
			}
			w.WriteHeader(http.StatusCreated)
			w.Write(data)
		}))
		t.Cleanup(backend.Close)
		c := config.Default()
		c.Contributor = &config.Contributor{OfferModels: models, MaxInFlight: 2, SponsorFile: sponsorFile, LocalPriority: true}
		c.Contributor.ImportModels = []string{"*"}
		c.Contributor.ImportPrefix = "hub/"
		c.Endpoints = []config.EndpointConfig{{Name: "local", URL: backend.URL, APIKey: "backend"}}
		r, err := New(c)
		if err != nil {
			t.Fatal(err)
		}
		r.Discover()
		child, stop := context.WithCancel(ctx)
		go r.session(child, client, token)
		return r, stop
	}
	local, stopA := join(ka, []string{"*"}, filepath.Join(dir, "sponsors.json"))
	defer stopA()
	waitPool(t, func() bool { return h.currentSnapshot().models["m"] != nil })
	if len(h.currentSnapshot().models) != 1 {
		t.Fatal("hub allowlist ignored")
	}
	const path = "/v1/chat/completions"
	local.trackLocal("m", local.endpoints[0], 1)
	waitPool(t, func() bool {
		h.hub.mu.Lock()
		defer h.hub.mu.Unlock()
		n := h.hub.nodes["a"]
		if n == nil {
			return false
		}
		limit, ok := n.models["m"]
		return ok && limit == 0
	})
	if got := serveWithKey(h, "GET", "/v1/models", key); got.Code != 200 || !strings.Contains(got.Body.String(), `"id":"m"`) {
		t.Fatalf("busy contributor disappeared: %s", got.Body)
	}
	if got := serveWithKey(h, "POST", path, key); got.Code != 429 || got.Header().Get("Retry-After") == "" {
		t.Fatal("busy model should reject inference, not disappear")
	}
	local.trackLocal("m", local.endpoints[0], -1)
	waitPool(t, func() bool {
		h.hub.mu.Lock()
		defer h.hub.mu.Unlock()
		return h.hub.nodes["a"] != nil && h.hub.nodes["a"].models["m"] == 1
	})
	if got := serveWithKey(h, "POST", path, key); got.Code != 201 || got.Body.String() != `{"model":"m"}` {
		t.Fatalf("forward: %d %s", got.Code, got.Body)
	}
	req, _ := http.NewRequestWithContext(ctx, "POST", api.URL+path, strings.NewReader(`{"model":"m","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Cookie", "private=fixture")
	res, err := api.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if line, err := bufio.NewReader(res.Body).ReadString('\n'); err != nil || line != "data: first\n" {
		t.Fatalf("SSE: %q %v", line, err)
	}
	waitPool(t, func() bool {
		return strings.Contains(scrapeRouterMetrics(t, local), `llm_router_contributor_response_bytes_total{endpoint="local",model="m",route="/v1/chat/completions"} 26`+"\n")
	})
	metrics := scrapeRouterMetrics(t, local)
	for _, sample := range []string{
		`llm_router_contributor_connected 1`,
		`llm_router_contributor_slots 1`,
		`llm_router_contributor_in_flight{endpoint="local",model="m"} 1`,
		`llm_router_contributor_requests_total{code="201",endpoint="local",model="m",outcome="completed",route="/v1/chat/completions"} 1`,
		`llm_router_contributor_request_duration_seconds_count{endpoint="local",model="m",route="/v1/chat/completions"} 1`,
		`llm_router_contributor_time_to_first_byte_seconds_count{endpoint="local",model="m",route="/v1/chat/completions"} 2`,
		`llm_router_contributor_request_bytes_total{endpoint="local",model="m",route="/v1/chat/completions"} 40`,
	} {
		if !strings.Contains(metrics, sample+"\n") {
			t.Errorf("missing contributor metric %s", sample)
		}
	}
	if strings.Contains(metrics, "llm_router_requests_total{") {
		t.Fatal("hub jobs counted as local requests")
	}
	if got := serveWithKey(h, "POST", path, key); got.Code != 429 || got.Header().Get("Retry-After") == "" {
		t.Fatalf("busy: %d", got.Code)
	}
	other, stopB := join(kb, []string{"m", "other"}, "")
	defer stopB()
	waitPool(t, func() bool { return h.currentSnapshot().models["other"] != nil })
	if len(h.currentSnapshot().models) != 2 || serveWithKey(h, "POST", path, key).Code != 201 {
		t.Fatal("pool did not use second contributor")
	}
	if serveWithKey(h, "GET", "/v1/models/other", key).Code != 403 || serveWithKey(h, "GET", "/v1/models/other", sk).Code != 200 {
		t.Fatal("user/sponsor scopes")
	}
	if serveWithKey(h, "GET", "/metrics", sk).Code != 403 {
		t.Fatal("sponsor gained admin access")
	}
	res.Body.Close()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream not canceled")
	}
	waitPool(t, func() bool { return serveWithKey(h, "GET", "/v1/models", sk).Code == 200 })
	waitPool(t, func() bool { return serveWithKey(local, "GET", "/v1/models/hub/other", "").Code == 200 })
	if other.catalog() != nil {
		t.Fatal("imports granted without sponsorship permission")
	}
	if strings.Contains(serveWithKey(local, "GET", "/v1/models", "").Body.String(), `"hub/m"`) {
		t.Fatal("local preference ignored")
	}
	for _, id := range local.offer().Models {
		if strings.HasPrefix(id, "hub/") {
			t.Fatal("re-exported import")
		}
	}
	imported := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		local.ServeHTTP(rec, guestRequest("POST", path, body, "local-only", "127.0.0.1:5555", ""))
		return rec
	}
	payload := `{"model":"hub/other","text":"` + strings.Repeat("x", 180000) + `"}`
	if got := imported(payload); got.Code != 201 || got.Body.String() != strings.Replace(payload, "hub/other", "other", 1) {
		t.Fatalf("import status=%d bytes=%d", got.Code, got.Body.Len())
	}
	if got := imported(`{"model":"other"}`); got.Code != 404 {
		t.Fatal("unprefixed fallback to hub")
	}
	importAPI := httptest.NewServer(local)
	defer importAPI.Close()
	streamReq, _ := http.NewRequestWithContext(ctx, "POST", importAPI.URL+path, strings.NewReader(`{"model":"hub/other","stream":true}`))
	result, err := importAPI.Client().Do(streamReq)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Body.Close()
	if line, err := bufio.NewReader(result.Body).ReadString('\n'); err != nil || line != "data: first\n" {
		t.Fatalf("imported stream: %q %v", line, err)
	}
	if got := imported(`{"model":"hub/other"}`); got.Code != 201 {
		t.Fatalf("second import: %d", got.Code)
	}
	directReq, _ := http.NewRequestWithContext(ctx, "POST", api.URL+path, strings.NewReader(`{"model":"other","stream":true}`))
	directReq.Header.Set("Authorization", "Bearer "+sk)
	direct, err := api.Client().Do(directReq)
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Body.Close()
	if line, err := bufio.NewReader(direct.Body).ReadString('\n'); err != nil || line != "data: first\n" {
		t.Fatalf("second sponsored request: %q %v", line, err)
	}
	if got := serveWithKey(h, "POST", path, sk); got.Code != 429 || decodeAPIError(t, got).Code != "concurrency_limit_exceeded" {
		t.Fatalf("third direct: %d", got.Code)
	}
	if got := serveWithKey(h, "POST", path, key); got.Code != 201 {
		t.Fatalf("unrelated account blocked: %d", got.Code)
	}
	if got := imported(`{"model":"hub/other"}`); got.Code != 429 {
		t.Fatalf("import concurrency: %d", got.Code)
	}
	direct.Body.Close()
	result.Body.Close()
	for range 2 {
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("remote stream not canceled")
		}
	}
	waitPool(t, func() bool { return h.currentSnapshot().models["other"] != nil })
	stopA()
	waitPool(t, func() bool { return serveWithKey(h, "GET", "/v1/models", sk).Code == 401 })
	waitPool(t, func() bool { return local.catalog() == nil })
	metrics = scrapeRouterMetrics(t, local)
	for _, sample := range []string{
		`llm_router_contributor_connected 0`,
		`llm_router_contributor_slots 0`,
		`llm_router_contributor_in_flight{endpoint="local",model="m"} 0`,
		`llm_router_contributor_requests_total{code="200",endpoint="local",model="m",outcome="canceled",route="/v1/chat/completions"} 1`,
		`llm_router_requests_total{code="201",endpoint="hub",model="hub/other",outcome="completed",route="/v1/chat/completions"} 2`,
	} {
		if !strings.Contains(metrics, sample+"\n") {
			t.Errorf("missing metric after disconnect: %s", sample)
		}
	}
	if strings.Contains(metrics, `llm_router_contributor_requests_total{code="201",endpoint="hub"`) {
		t.Fatal("import counted as incoming hub job")
	}
	localOnly.Store(true)
	if got := imported(`{"model":"m"}`); got.Code != 201 {
		t.Fatal("local inference failed after hub disconnect")
	}
	if serveWithKey(h, "POST", path, key).Code != 201 {
		t.Fatal("disconnect affected another contributor")
	}
	b.Disabled = true
	user.Disabled = true
	save(config.Users, user)
	save(config.Contributors, a, b)
	if err := h.ReloadGuests(); err != nil {
		t.Fatal(err)
	}
	if len(h.currentSnapshot().models) != 0 || serveWithKey(h, "GET", "/v1/models", key).Code != 401 {
		t.Fatal("revocation did not take effect")
	}
}

func TestContributorRejectsUnapprovedJob(t *testing.T) {
	r := &Router{config: config.Default()}
	r.config.Contributor = &config.Contributor{OfferModels: []string{"m"}}
	r.metrics = newRouterMetrics(r)
	for _, job := range []*pb.Job{
		{Model: "private", Path: "/v1/responses", Body: []byte(`{"model":"private"}`)},
		{Model: "m", Path: "/metrics", Body: []byte(`{"model":"m"}`)},
		{Model: "m", Path: "/v1/responses", Body: []byte(`{"model":"private","model":"m"}`)},
		{Model: "m", Path: "/v1/responses", Body: []byte(`{"model":"private"}`)},
	} {
		var code uint32
		err := r.execute(context.Background(), func(reply *pb.Reply) error { code = reply.Status; return nil }, job)
		if err != nil || code != 403 {
			t.Fatalf("unexpected job result: %d %v", code, err)
		}

	}
	metrics := scrapeRouterMetrics(t, r)
	if strings.Contains(metrics, "private") || !strings.Contains(metrics, `llm_router_contributor_requests_total{code="403",endpoint="",model="",outcome="rejected",route="/v1/responses"} 3`) {
		t.Fatal("unbounded or missing rejected job metrics")
	}
}

func TestSponsorRequiresLiveApprovedOffer(t *testing.T) {
	s, token := account(t, config.Sponsors, "operator", "*")
	salt, digest, err := config.ParseGuestKeyHash(s.KeyHash)
	if err != nil {
		t.Fatal(err)
	}
	r := &Router{config: config.Config{Hub: &config.Hub{HeartbeatTimeoutSeconds: 45}}}
	n := &node{key: &guestEntry{name: "node"}, workers: map[*worker]string{new(worker): ""}, last: time.Now(), models: map[string]int{"m": 1}}
	h := &hub{router: r, nodes: map[string]*node{"node": n}}
	if h.sponsored(token) != nil {
		t.Fatal("accepted sponsor without opt-in")
	}
	n.sponsor = &guestEntry{name: "node/operator", salt: salt, digest: digest}
	if h.sponsored(token) == nil {
		t.Fatal("missing active sponsor")
	}
	n.models = nil
	if h.sponsored(token) != nil {
		t.Fatal("accepted sponsor without models")
	}
	n.models = map[string]int{"m": 1}
	n.last = time.Now().Add(-time.Minute)
	if h.sponsored(token) != nil {
		t.Fatal("accepted stale sponsor")
	}
}
