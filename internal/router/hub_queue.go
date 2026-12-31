package router

import (
	"context"
	"slices"
	"time"
)

// A released worker can serve several models. Wake only the oldest waiter
// for each one. All queue changes and dispatch decisions share h.mu.
func (h *hub) wakeQueues() {
	for _, queue := range h.queues {
		wakeHead(queue)
	}
}

func wakeHead(queue []chan struct{}) {
	select {
	case queue[0] <- struct{}{}:
	default:
	}
}

func (h *hub) reserve(d *dispatch, affinity string, source *node) (*worker, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if d.ctx.Err() != nil || (source != nil && !h.canImport(source)) {
		return nil, ""
	}
	model := d.job.Model
	queue := h.queues[model]
	if len(queue) == 0 {
		if w, name := h.reserveLocked(d, affinity, source); w != nil {
			return w, name
		}
	}
	cfg := h.router.config.Hub
	if len(queue) >= cfg.MaxQueuePerModel || cfg.QueueTimeoutSeconds == 0 {
		return nil, ""
	}
	if h.queues == nil {
		h.queues = make(map[string][]chan struct{})
	}
	ready := make(chan struct{}, 1)
	h.queues[model] = append(queue, ready)
	defer func() {
		q := h.queues[model]
		i := slices.Index(q, ready)
		q = slices.Delete(q, i, i+1)
		if len(q) == 0 {
			delete(h.queues, model)
			return
		}
		h.queues[model] = q
		if i == 0 {
			wakeHead(q)
		}
	}()

	wait, cancel := context.WithTimeout(d.ctx, time.Duration(cfg.QueueTimeoutSeconds)*time.Second)
	defer cancel()
	for {
		h.mu.Unlock()
		select {
		case <-wait.Done():
		case <-ready:
		}
		h.mu.Lock()
		if wait.Err() != nil || (source != nil && !h.canImport(source)) {
			return nil, ""
		}
		if w, name := h.reserveLocked(d, affinity, source); w != nil {
			return w, name
		}
	}
}
