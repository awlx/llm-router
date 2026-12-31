package router

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

type modelLoad struct {
	mu                                sync.Mutex
	local, remote                     map[string]int
	localByEndpoint, remoteByEndpoint map[*endpoint]int
	active                            int
	changed                           chan struct{}
}

// Track the selected model (including auto), not the virtual request ID.
func (r *Router) trackLocal(id string, up *endpoint, delta int) {
	l := &r.load
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.local == nil {
		l.local = make(map[string]int)
		l.localByEndpoint = make(map[*endpoint]int)
	}
	l.localByEndpoint[up] += delta
	l.local[id] += delta
	if l.local[id] == 0 {
		delete(l.local, id)
	}
	if r.config.Contributor.LocalPriority {
		l.notify()
	}
}

func (l *modelLoad) notify() {
	select {
	case l.changed <- struct{}{}:
	default:
	}
}

// Caller holds load.mu. A zero limit pauses new jobs, not active streams.
func (r *Router) modelLimit(id string, up *endpoint) int {
	c := r.config.Contributor
	limit := c.ModelLimits[id]
	if limit == 0 {
		limit = c.MaxInFlightPerModel
	}
	if limit == 0 {
		limit = c.MaxInFlight
	}
	if up.config.Parallelism > 0 {
		// The hub subtracts this ID's reservations. Account for other IDs
		// sharing this backend here, without subtracting this ID twice.
		free := up.config.Parallelism - r.load.remoteByEndpoint[up] + r.load.remote[id]
		if c.LocalPriority {
			free -= r.load.localByEndpoint[up]
		}
		return max(0, min(limit, free))
	}
	if c.LocalPriority && r.load.local[id] > 0 {
		return 0
	}
	return limit
}

func (r *Router) acquireModel(id string, up *endpoint) bool {
	l := &r.load
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active >= r.config.Contributor.MaxInFlight || l.remote[id] >= r.modelLimit(id, up) {
		return false
	}
	if up.config.Parallelism > 0 && l.remoteByEndpoint[up] >= up.config.Parallelism {
		return false
	}
	if l.remote == nil {
		l.remote = make(map[string]int)
		l.remoteByEndpoint = make(map[*endpoint]int)
	}
	l.remoteByEndpoint[up]++
	l.remote[id]++
	l.active++
	if up.config.Parallelism > 0 {
		l.notify()
	}
	return true
}

func (r *Router) releaseModel(id string, up *endpoint) {
	l := &r.load
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	l.remoteByEndpoint[up]--
	if up.config.Parallelism > 0 {
		l.notify()
	}
	l.remote[id]--
	if l.remote[id] == 0 {
		delete(l.remote, id)
	}
}

var contributorModelSlots = prometheus.NewDesc("llm_router_contributor_model_slots", "Local scheduling ceiling for an offered model, zero while paused.", []string{"endpoint", "model"}, nil)

type modelSlotCollector struct{ owner *Router }

func (c modelSlotCollector) Describe(ch chan<- *prometheus.Desc) { ch <- contributorModelSlots }
func (c modelSlotCollector) Collect(ch chan<- prometheus.Metric) {
	r := c.owner
	for id, up := range r.currentSnapshot().models {
		if !offered(r.config.Contributor, id) {
			continue
		}
		r.load.mu.Lock()
		limit := r.modelLimit(id, up)
		r.load.mu.Unlock()
		ch <- prometheus.MustNewConstMetric(contributorModelSlots, prometheus.GaugeValue, float64(limit), up.config.Name, id)
	}
}
