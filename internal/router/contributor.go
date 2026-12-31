package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math/rand/v2"
	"mime"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/awlx/llm-router/internal/config"
	pb "github.com/awlx/llm-router/internal/federation"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func (r *Router) offer() *pb.Offer {
	c := r.config.Contributor
	snapshot := r.currentSnapshot()
	r.load.mu.Lock()
	defer r.load.mu.Unlock()
	msg := &pb.Offer{Slots: uint32(c.MaxInFlight), ModelSlots: make(map[string]uint32)}
	for _, count := range r.load.local {
		msg.LocalLoad += uint32(count)
	}
	for id, up := range snapshot.models {
		if offered(c, id) {
			msg.Models = append(msg.Models, id)
			if limit := r.modelLimit(id, up); limit < c.MaxInFlight {
				msg.ModelSlots[id] = uint32(limit)
			}
		}
	}
	msg.Sponsor = r.sponsor.Load()
	msg.WantImports = len(c.ImportModels) > 0 && (c.SponsorFile == "" || msg.Sponsor != nil)
	return msg
}

func offered(c *config.Contributor, id string) bool {
	return id != "" && id != config.AutoModel && id != "*" && (slices.Contains(c.OfferModels, "*") || slices.Contains(c.OfferModels, id))
}

func (r *Router) reloadSponsor() error {
	c := r.config.Contributor
	if c == nil || c.SponsorFile == "" {
		return nil
	}
	cfg, err := config.LoadAccounts(c.SponsorFile, config.Sponsors)
	if err != nil {
		return err
	}
	if len(cfg.Guests) == 0 || cfg.Guests[0].Disabled {
		r.sponsor.Store(nil)
	} else {
		r.sponsor.Store(&pb.Sponsor{Name: cfg.Guests[0].Name, KeyHash: cfg.Guests[0].KeyHash})
	}
	return nil
}

func withToken(ctx context.Context, key string) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+key))
}

func (r *Router) connect(ctx context.Context) (*grpc.ClientConn, error) {
	c := r.config.Contributor
	tlsConfig, err := pb.PinnedTLS(c.Hub, c.CAFile, c.PinFile)
	if err != nil {
		return nil, err
	}
	// gRPC derives the verified TLS name from the target. An explicit ServerName
	// also overrides :authority and drops non-default ports at the proxy.
	tlsConfig.ServerName = ""
	conn, err := grpc.NewClient("dns:///"+c.Hub,
		grpc.WithTransportCredentials(credentials.NewTLS(tlsConfig)),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(int(r.config.MaxRequestBytes)+65536)))
	if err != nil {
		return nil, err
	}
	go r.contribute(ctx, pb.NewFederationClient(conn), os.Getenv(c.APIKeyEnv))
	return conn, nil
}

func (r *Router) contribute(ctx context.Context, client pb.FederationClient, key string) {
	delay := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := r.session(ctx, client, key)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			delay = time.Second
		}
		log.Printf("federation: disconnected (%s); retrying", status.Code(err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay + rand.N(delay/2)):
		}
		delay = min(delay*2, 30*time.Second)
	}
}

func (r *Router) session(parent context.Context, client pb.FederationClient, key string) error {
	defer r.imports.Store(nil)
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	control, err := client.CheckIn(withToken(ctx, key))
	if err != nil {
		return err
	}
	var lease *pb.Lease
	timeout := 30 * time.Second
	for {
		timer := time.AfterFunc(timeout, cancel)
		if err := control.Send(r.offer()); err != nil {
			timer.Stop()
			if err == io.EOF {
				_, err = control.Recv()
			}
			return err
		}
		ack, err := control.Recv()
		timer.Stop()
		if err != nil {
			return err
		}
		if ack.Session == "" || ack.Slots == 0 || int(ack.Slots) > r.config.Contributor.MaxInFlight || ack.HeartbeatSeconds < 1 || ack.HeartbeatSeconds > 200 {
			return errors.New("invalid hub lease")
		}
		first := lease == nil
		if first {
			lease = ack
			metrics := r.metrics.contributor
			metrics.slots.Set(float64(ack.Slots))
			metrics.connected.Set(1)
			defer metrics.connected.Set(0)
			defer metrics.slots.Set(0)
			log.Printf("federation: registered %d slots", ack.Slots)
			for range ack.Slots {
				workers.Add(1)
				go func() {
					defer workers.Done()
					for ctx.Err() == nil {
						err := r.work(withToken(ctx, ack.Session), client)
						if ctx.Err() != nil {
							return
						}
						log.Printf("federation: replacing worker (%s)", status.Code(err))
						select {
						case <-ctx.Done():
							return
						case <-time.After(time.Second):
						}
					}
				}()
			}
		} else if ack.Session != lease.Session || ack.Slots != lease.Slots {
			return errors.New("hub lease changed")
		}
		interval := time.Duration(ack.HeartbeatSeconds) * time.Second
		r.updateImports(ctx, client, ack)
		timeout = 2 * interval
		if first && len(r.config.Contributor.ImportModels) > 0 {
			interval = time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-control.Context().Done():
			return control.Context().Err()
		case <-r.load.changed:
			// Coalesce bursts without waiting for the next heartbeat.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		case <-time.After(interval):
		}
	}
}

func (r *Router) work(parent context.Context, client pb.FederationClient) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stream, err := client.Worker(ctx)
	if err != nil {
		return err
	}
	// Keep receiving during inference: an RPC reset cancels the local HTTP request.
	jobs := make(chan *pb.Job)
	go func() {
		defer cancel()
		for {
			job, err := stream.Recv()
			if err != nil {
				return
			}
			select {
			case jobs <- job:
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case job := <-jobs:
			if err := r.execute(ctx, stream.Send, job); err != nil {
				return err
			}
		}
	}
}

// Check the body independently of the hub and reject ambiguous model fields.
func validJobModel(body []byte, id string) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	found := false
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return false
		}
		k, ok := t.(string)
		if !ok {
			return false
		}
		if strings.EqualFold(k, "model") {
			var model string
			if found || k != "model" || dec.Decode(&model) != nil || model != id {
				return false
			}
			found = true
		} else {
			var skip json.RawMessage
			if dec.Decode(&skip) != nil {
				return false
			}
		}
	}
	end, err := dec.Token()
	return found && err == nil && end == json.Delim('}') && dec.Decode(new(json.RawMessage)) == io.EOF
}

func (r *Router) executeJob(ctx context.Context, send func(*pb.Reply) error, job *pb.Job, up *endpoint) error {
	c := r.config.Contributor
	deny := func(code uint32) error {
		return send(&pb.Reply{Id: job.Id, Status: code, Done: true, Data: []byte(`{"error":{"message":"contributor unavailable","type":"server_error","code":"contributor_unavailable"}}`)})
	}
	if int64(len(job.Body)) > r.config.MaxRequestBytes {
		return deny(413)
	}
	if !proxyRoutes[job.Path] || !offered(c, job.Model) || !validJobModel(job.Body, job.Model) {
		return deny(403)
	}
	if up == nil {
		return deny(503)
	}
	if !r.acquireModel(job.Model, up) {
		return deny(429)
	}
	defer r.releaseModel(job.Model, up)
	body := job.Body
	if up.config.ModelPrefix != "" {
		var err error
		if body, err = setModelField(job.Body, up.upstreamModel(job.Model)); err != nil {
			return deny(403)
		}
	}
	// Never forward a URL, credentials, or arbitrary headers supplied by the hub.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, up.config.URL+job.Path, bytes.NewReader(body))
	if err != nil {
		return deny(502)
	}
	req.Header.Set("Content-Type", "application/json")
	if up.config.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+up.config.APIKey)
	}
	res, err := up.proxy.Transport.RoundTrip(req)
	if err != nil {
		return deny(502)
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		return deny(502)
	}
	content, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err := send(&pb.Reply{Id: job.Id, Status: uint32(res.StatusCode), EventStream: content == "text/event-stream"}); err != nil {
		return err
	}
	for {
		buf := make([]byte, 32<<10)
		n, err := res.Body.Read(buf)
		if err != nil && err != io.EOF {
			return err
		}
		if errSend := send(&pb.Reply{Id: job.Id, Data: buf[:n], Done: err == io.EOF}); errSend != nil {
			return errSend
		}
		if err == io.EOF {
			return nil
		}
	}
}
