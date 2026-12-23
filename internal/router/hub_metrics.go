package router

import "github.com/prometheus/client_golang/prometheus"

var (
	hubNodes     = prometheus.NewDesc("llm_router_federation_nodes", "Connected contributors.", nil, nil)
	hubSlots     = prometheus.NewDesc("llm_router_federation_slots", "Connected worker slots.", []string{"contributor"}, nil)
	hubBusy      = prometheus.NewDesc("llm_router_federation_in_flight", "Reserved worker slots.", []string{"contributor"}, nil)
	hubHeartbeat = prometheus.NewDesc("llm_router_federation_heartbeat_timestamp_seconds", "Last contributor check-in.", []string{"contributor"}, nil)
)

func (h *hub) Describe(ch chan<- *prometheus.Desc) {
	ch <- hubNodes
	ch <- hubSlots
	ch <- hubBusy
	ch <- hubHeartbeat
}

func (h *hub) Collect(ch chan<- prometheus.Metric) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch <- prometheus.MustNewConstMetric(hubNodes, prometheus.GaugeValue, float64(len(h.nodes)))
	for name, n := range h.nodes {
		ch <- prometheus.MustNewConstMetric(hubSlots, prometheus.GaugeValue, float64(len(n.workers)), name)
		ch <- prometheus.MustNewConstMetric(hubBusy, prometheus.GaugeValue, float64(n.active), name)
		if !n.last.IsZero() {
			ch <- prometheus.MustNewConstMetric(hubHeartbeat, prometheus.GaugeValue, float64(n.last.Unix()), name)
		}
	}
}
