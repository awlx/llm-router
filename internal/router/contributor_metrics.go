package router

import (
	"context"
	"strconv"
	"time"

	pb "github.com/awlx/llm-router/internal/federation"
	"github.com/prometheus/client_golang/prometheus"
)

type contributorMetrics struct {
	connected, slots                      prometheus.Gauge
	inflight                              *prometheus.GaugeVec
	requests, requestBytes, responseBytes *prometheus.CounterVec
	duration, firstByte                   *prometheus.HistogramVec
}

func newContributorMetrics(reg prometheus.Registerer) *contributorMetrics {
	m := &contributorMetrics{
		connected:     prometheus.NewGauge(prometheus.GaugeOpts{Name: "llm_router_contributor_connected", Help: "Whether the contributor has an active hub lease."}),
		slots:         prometheus.NewGauge(prometheus.GaugeOpts{Name: "llm_router_contributor_slots", Help: "Concurrent worker slots negotiated with the hub."}),
		inflight:      prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "llm_router_contributor_in_flight", Help: "Incoming hub jobs currently in progress."}, []string{"endpoint", "model"}),
		requests:      prometheus.NewCounterVec(prometheus.CounterOpts{Name: "llm_router_contributor_requests_total", Help: "Finished incoming hub jobs including rejections and cancellations."}, []string{"endpoint", "model", "route", "code", "outcome"}),
		duration:      prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "llm_router_contributor_request_duration_seconds", Help: "Incoming hub job duration through the last reply.", Buckets: durationBuckets}, []string{"endpoint", "model", "route"}),
		firstByte:     prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "llm_router_contributor_time_to_first_byte_seconds", Help: "Time to first successful non-error response body byte sent to the hub.", Buckets: firstByteBuckets}, []string{"endpoint", "model", "route"}),
		requestBytes:  prometheus.NewCounterVec(prometheus.CounterOpts{Name: "llm_router_contributor_request_bytes_total", Help: "Request body bytes received from the hub."}, []string{"endpoint", "model", "route"}),
		responseBytes: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "llm_router_contributor_response_bytes_total", Help: "Response body bytes successfully sent to the hub."}, []string{"endpoint", "model", "route"}),
	}
	reg.MustRegister(m.connected, m.slots, m.inflight, m.requests, m.duration, m.firstByte, m.requestBytes, m.responseBytes)
	return m
}

// Observe at the worker boundary, not in the local HTTP proxy. Only locally
// discovered model IDs and known inference routes can become metric labels.
func (r *Router) execute(ctx context.Context, send func(*pb.Reply) error, job *pb.Job) (err error) {
	start := time.Now()
	m := r.metrics.contributor
	up := r.currentSnapshot().models[job.Model]
	var endpointName, model, route string
	if up != nil && offered(r.config.Contributor, job.Model) {
		endpointName, model = up.config.Name, job.Model
	}
	if proxyRoutes[job.Path] {
		route = job.Path
	}
	busy := m.inflight.WithLabelValues(endpointName, model)
	busy.Inc()
	defer busy.Dec()
	m.requestBytes.WithLabelValues(endpointName, model, route).Add(float64(len(job.Body)))
	responseBytes := m.responseBytes.WithLabelValues(endpointName, model, route)
	code := 0
	first := true
	defer func() {
		outcome := "completed"
		switch {
		case ctx.Err() != nil:
			outcome = "canceled"
		case err != nil || code == 0:
			outcome = "aborted"
		case code >= 500:
			outcome = "upstream_error"
		case code >= 400:
			outcome = "rejected"
		}
		m.requests.WithLabelValues(endpointName, model, route, strconv.Itoa(code), outcome).Inc()
		m.duration.WithLabelValues(endpointName, model, route).Observe(time.Since(start).Seconds())
	}()
	return r.executeJob(ctx, func(reply *pb.Reply) error {
		if err := send(reply); err != nil {
			return err
		}
		if reply.Status != 0 {
			code = int(reply.Status)
		}
		if len(reply.Data) > 0 {
			if first && code >= 200 && code < 400 {
				m.firstByte.WithLabelValues(endpointName, model, route).Observe(time.Since(start).Seconds())
				first = false
			}
			responseBytes.Add(float64(len(reply.Data)))
		}
		return nil
	}, job, up)
}
