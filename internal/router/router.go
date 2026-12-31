// Package router discovers models on the configured endpoints and proxies requests to the endpoint that serves the model.
package router

import (
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/awlx/llm-router/internal/config"
	pb "github.com/awlx/llm-router/internal/federation"
)

type modelDocument struct {
	Object string            `json:"object"`
	Data   []json.RawMessage `json:"data"`
}

type modelIdentity struct {
	ID string `json:"id"`
}

type endpoint struct {
	config config.EndpointConfig
	proxy  *httputil.ReverseProxy
}

// upstreamModel returns the ID that the endpoint itself uses for a routed model ID.
func (e *endpoint) upstreamModel(model string) string {
	return strings.TrimPrefix(model, e.config.ModelPrefix)
}

type registrySnapshot struct {
	models    map[string]*endpoint
	conflicts map[string][]string
	documents map[string]json.RawMessage
	errors    map[string]string
	// unavailable maps model IDs of endpoints in the discovery grace period to the endpoint name.
	unavailable map[string]string
	updatedAt   time.Time
}

type seenModels struct {
	documents map[string]json.RawMessage
	at        time.Time
}

// Router routes requests by model to the discovered endpoints.
type Router struct {
	hub              *hub
	load             modelLoad
	sponsor          atomic.Pointer[pb.Sponsor]
	imports          atomic.Pointer[importCatalog]
	metrics          *routerMetrics
	trustedProxies   []*net.IPNet
	authTrustedCIDRs []*net.IPNet
	config           config.Config
	client           *http.Client
	endpoints        []*endpoint
	mu               sync.RWMutex
	snapshot         registrySnapshot
	// corsOrigins is nil when CORS is disabled.
	corsOrigins map[string]bool
	// discoveryMu serializes discovery cycles and protects lastSeen.
	discoveryMu sync.Mutex
	lastSeen    map[string]seenModels
	// auto is nil when auto routing is disabled.
	auto *autoRouter
	// prefix is nil when prefix cache diagnostics are disabled.
	prefix *prefixTracker
	// guests is nil when guests_file is not configured.
	guests *guestManager
	users  *guestManager
}

func newPooledTransport(maxIdlePerHost int, responseHeaderTimeout, idleTimeout time.Duration) *http.Transport {
	if maxIdlePerHost < 1 {
		maxIdlePerHost = 32
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = maxIdlePerHost
	transport.MaxIdleConns = max(128, maxIdlePerHost*4)
	if responseHeaderTimeout > 0 {
		transport.ResponseHeaderTimeout = responseHeaderTimeout
	}
	if idleTimeout > 0 {
		transport.IdleConnTimeout = idleTimeout
	}
	return transport
}

func newEndpoint(config config.EndpointConfig, responseHeaderTimeout time.Duration, maxIdlePerHost int) (*endpoint, error) {
	target, err := url.Parse(strings.TrimRight(config.URL, "/"))
	if err != nil {
		return nil, err
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	originalDirector := proxy.Director
	proxy.Director = func(request *http.Request) {
		originalDirector(request)
		request.Host = target.Host
		if config.APIKey != "" {
			request.Header.Set("Authorization", "Bearer "+config.APIKey)
		}
	}
	proxy.Transport = newPooledTransport(maxIdlePerHost, responseHeaderTimeout, 0)
	proxy.FlushInterval = -1
	proxy.ErrorHandler = func(writer http.ResponseWriter, request *http.Request, proxyErr error) {
		if request.Context().Err() != nil {
			return
		}
		log.Printf("proxy %s: %v", config.Name, proxyErr)
		writeError(writer, http.StatusBadGateway, "upstream unavailable", "upstream_error", "upstream_unavailable")
	}
	return &endpoint{config: config, proxy: proxy}, nil
}

// New creates a Router. Call Discover before it serves requests.
func New(cfg config.Config) (*Router, error) {
	if cfg.MaxIdleConnsPerHost < 1 {
		cfg.MaxIdleConnsPerHost = config.Default().MaxIdleConnsPerHost
	}
	result := &Router{
		config: cfg,
		client: &http.Client{
			Transport: newPooledTransport(cfg.MaxIdleConnsPerHost, 0, 0),
			Timeout:   time.Duration(cfg.DiscoveryTimeoutSeconds) * time.Second,
		},
		snapshot: registrySnapshot{},
		lastSeen: map[string]seenModels{},
	}
	trusted, err := config.ParseTrustedProxies(cfg.TrustedProxies)
	if err != nil {
		return nil, err
	}
	result.trustedProxies = trusted
	if len(cfg.AuthTrustedCIDRs) > 0 {
		authCIDRs, err := config.ParseTrustedProxies(cfg.AuthTrustedCIDRs)
		if err != nil {
			return nil, err
		}
		result.authTrustedCIDRs = authCIDRs
	}
	if cfg.GuestsFile != "" {
		guestsCfg, err := config.LoadGuests(cfg.GuestsFile)
		if err != nil {
			return nil, err
		}
		manager, err := newGuestManager(guestsCfg, cfg.GuestsMaxInFlight, func(guest string, count int) {
			if result.metrics != nil {
				result.metrics.guestInFlight.WithLabelValues(guest).Set(float64(count))
			}
		})
		if err != nil {
			return nil, err
		}
		result.guests = manager
	}
	for _, item := range cfg.Endpoints {
		upstream, err := newEndpoint(item, time.Duration(cfg.ResponseHeaderTimeoutSeconds)*time.Second, cfg.MaxIdleConnsPerHost)
		if err != nil {
			return nil, err
		}
		if len(cfg.CORSAllowedOrigins) > 0 {
			upstream.proxy.ModifyResponse = removeCORSHeaders
		}
		result.endpoints = append(result.endpoints, upstream)
	}
	if len(cfg.CORSAllowedOrigins) > 0 {
		result.corsOrigins = map[string]bool{}
		for _, origin := range cfg.CORSAllowedOrigins {
			result.corsOrigins[origin] = true
		}
	}
	if cfg.AutoRouting != nil {
		result.auto = newAutoRouter(cfg.AutoRouting, cfg.MaxIdleConnsPerHost)
	}
	if cfg.PrefixCacheDiagnostics {
		result.prefix = newPrefixTracker(prefixCacheLimit)
	}
	if cfg.Hub != nil {
		result.hub = &hub{router: result, nodes: map[string]*node{}}
		if err := result.hub.reload(); err != nil {
			return nil, err
		}
	}
	if cfg.Contributor != nil {
		result.load.changed = make(chan struct{}, 1)
	}
	result.metrics = newRouterMetrics(result)
	if err := result.reloadSponsor(); err != nil {
		return nil, err
	}
	return result, nil
}

// ReloadGuests reloads guests_file from disk without interrupting open connections.
// If loading or validation fails, the previously loaded guest table stays active.
func (r *Router) ReloadGuests() error {
	if err := r.reloadSponsor(); err != nil {
		return err
	}
	if r.hub != nil {
		if err := r.hub.reload(); err != nil {
			return err
		}
	}
	if r.config.GuestsFile == "" || r.guests == nil {
		return nil
	}
	guestsCfg, err := config.LoadGuests(r.config.GuestsFile)
	if err != nil {
		return err
	}
	return r.guests.load(guestsCfg)
}
