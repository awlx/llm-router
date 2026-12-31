package router

import "github.com/prometheus/client_golang/prometheus"

var (
	hubQueued     = prometheus.NewDesc("llm_router_federation_queued", "Requests waiting for an eligible worker.", []string{"model"}, nil)
	hubNodes      = prometheus.NewDesc("llm_router_federation_nodes", "Connected contributors.", nil, nil)
	hubSlots      = prometheus.NewDesc("llm_router_federation_slots", "Connected worker slots.", []string{"contributor"}, nil)
	hubBusy       = prometheus.NewDesc("llm_router_federation_in_flight", "Reserved worker slots.", []string{"contributor"}, nil)
	hubModelSlots = prometheus.NewDesc("llm_router_federation_model_slots", "Per-model scheduling ceiling, zero while paused.", []string{"contributor", "model"}, nil)
	hubModelBusy  = prometheus.NewDesc("llm_router_federation_model_in_flight", "Active reservations per offered model.", []string{"contributor", "model"}, nil)
	hubHeartbeat  = prometheus.NewDesc("llm_router_federation_heartbeat_timestamp_seconds", "Last contributor check-in.", []string{"contributor"}, nil)
)

func (h *hub) Describe(ch chan<- *prometheus.Desc) {
	ch <- hubQueued
	ch <- hubNodes
	ch <- hubSlots
	ch <- hubBusy
	ch <- hubModelSlots
	ch <- hubModelBusy
	ch <- hubHeartbeat
}

func (h *hub) Collect(ch chan<- prometheus.Metric) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch <- prometheus.MustNewConstMetric(hubNodes, prometheus.GaugeValue, float64(len(h.nodes)))
	for model, q := range h.queues {
		ch <- prometheus.MustNewConstMetric(hubQueued, prometheus.GaugeValue, float64(len(q)), model)
	}
	for name, n := range h.nodes {
		ch <- prometheus.MustNewConstMetric(hubSlots, prometheus.GaugeValue, float64(len(n.workers)), name)
		ch <- prometheus.MustNewConstMetric(hubBusy, prometheus.GaugeValue, float64(n.active), name)
		for model, limit := range n.models {
			ch <- prometheus.MustNewConstMetric(hubModelSlots, prometheus.GaugeValue, float64(min(limit, len(n.workers))), name, model)
			ch <- prometheus.MustNewConstMetric(hubModelBusy, prometheus.GaugeValue, float64(n.modelActive(model)), name, model)
		}
		if !n.last.IsZero() {
			ch <- prometheus.MustNewConstMetric(hubHeartbeat, prometheus.GaugeValue, float64(n.last.Unix()), name)
		}
	}
}
