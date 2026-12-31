package router

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/awlx/llm-router/internal/config"
	pb "github.com/awlx/llm-router/internal/federation"
)

func TestOfferSpareCapacity(t *testing.T) {
	cfg := config.Default()
	cfg.Contributor = &config.Contributor{OfferModels: []string{"a", "b", "c", "d"}, MaxInFlight: 8, MaxInFlightPerModel: 2, LocalPriority: true}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	models := map[string]*endpoint{}
	for id, capacity := range map[string]int{"a": 4, "b": 6, "c": 2, "d": 4} {
		models[id] = &endpoint{config: config.EndpointConfig{Name: id, Parallelism: capacity}}
	}
	models["alias"] = models["a"]
	r.snapshot.models = models
	r.trackLocal("alias", models["a"], 3)
	r.trackLocal("b", models["b"], 2)
	r.trackLocal("c", models["c"], 10)
	msg := r.offer()
	if msg.Draining || len(msg.Models) != 4 || msg.ModelSlots["a"] != 1 || msg.ModelSlots["b"] != 2 || msg.ModelSlots["d"] != 2 {
		t.Fatal(msg)
	}
	if v, ok := msg.ModelSlots["c"]; !ok || v != 0 {
		t.Fatal("saturated model must explicitly advertise zero")
	}
	if !r.acquireModel("a", models["a"]) || r.acquireModel("a", models["a"]) || r.acquireModel("c", models["c"]) {
		t.Fatal("local demand was not respected")
	}
	for i := range 3 {
		if r.acquireModel("b", models["b"]) != (i < 2) {
			t.Fatalf("unexpected admission at request %d", i+1)
		}
	}
	r.releaseModel("a", models["a"])
	r.trackLocal("alias", models["a"], -3)
	if r.offer().ModelSlots["a"] != 2 || !strings.Contains(scrapeRouterMetrics(t, r), `llm_router_contributor_model_slots{endpoint="a",model="a"} 2`) {
		t.Fatal("capacity not restored")
	}
	cfg.Contributor.ModelLimits = map[string]int{"d": 1}
	if !r.acquireModel("d", models["d"]) || r.acquireModel("d", models["d"]) {
		t.Fatal("override ignored")
	}
}

func TestHubModelReservations(t *testing.T) {
	n := &node{key: &guestEntry{name: "example", allowAll: true, maxInFlightPerModel: 2}, slots: 8, last: time.Now(), workers: map[*worker]string{}}
	for range 8 {
		n.workers[&worker{jobs: make(chan *dispatch, 1)}] = ""
	}
	h := &hub{router: &Router{config: config.Config{Hub: &config.Hub{HeartbeatTimeoutSeconds: 45}}}, nodes: map[string]*node{"example": n}}
	offer := &pb.Offer{Models: []string{"a", "b", "c", "d", "e"}, Slots: 8, ModelSlots: map[string]uint32{"a": 4, "e": 1}}
	n.models = n.acceptedModels(offer, 8)
	reserve := func(id string) *worker {
		w, _ := h.reserve(&dispatch{ctx: context.Background(), job: &pb.Job{Model: id}}, "", nil)
		if w != nil {
			<-w.jobs
		}
		return w
	}
	for _, id := range []string{"a", "b", "c", "d"} {
		for i := range 3 {
			if (reserve(id) != nil) != (i < 2) {
				t.Fatalf("unexpected reservation %d for %s", i+1, id)
			}
		}
	}
	if n.active != 8 || reserve("e") != nil {
		t.Fatal("global ceiling ignored")
	}
	if n.models["e"] != 1 {
		t.Fatal("lower contributor limit ignored")
	}
	legacy := &pb.Offer{Models: []string{"a"}, Draining: true}
	if limit, ok := n.acceptedModels(legacy, 8)["a"]; !ok || limit != 0 {
		t.Fatal("legacy draining must not hide models")
	}
	legacy.Draining = false
	n.key.maxInFlightPerModel = 0
	if n.acceptedModels(legacy, 8)["a"] != 8 {
		t.Fatal("legacy shared pool changed")
	}
}
