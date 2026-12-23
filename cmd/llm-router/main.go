// Command llm-router routes OpenAI-compatible requests to the endpoint that serves the requested model.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/awlx/llm-router/internal/config"
	"github.com/awlx/llm-router/internal/federation"
	"github.com/awlx/llm-router/internal/router"
	"github.com/awlx/llm-router/internal/server"
	"github.com/awlx/llm-router/internal/version"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hub" {
		if len(os.Args) < 3 || (os.Args[2] != "inspect" && os.Args[2] != "enroll") {
			log.Fatal("usage: llm-router hub inspect|enroll -address host:port [-ca-file FILE] [-pin SHA256 -file FILE]")
		}
		fs := flag.NewFlagSet("hub "+os.Args[2], flag.ExitOnError)
		address := fs.String("address", "", "hub host:port")
		ca := fs.String("ca-file", "", "optional private CA PEM")
		pin := fs.String("pin", "", "approved sha256/ fingerprint")
		file := fs.String("file", "", "new pin file")
		fs.Parse(os.Args[3:])
		if fs.NArg() != 0 {
			log.Fatal("unexpected hub arguments")
		}
		if os.Args[2] == "inspect" {
			value, err := federation.Inspect(*address, *ca)
			if err != nil {
				log.Fatal(err)
			}
			fmt.Println(value)
		} else if err := federation.Enroll(*address, *ca, *pin, *file); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "contributors" || os.Args[1] == "users" || os.Args[1] == "sponsors") {
		if err := runAccounts(config.AccountKind(os.Args[1]), os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "guests" {
		if err := runGuestsCommand(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}
	configPath := flag.String("config", "", "path to the JSON config file (default: $LLM_ROUTER_CONFIG)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	args := os.Args[1:]
	imports := flag.String("import-models", "", "import comma-separated hub models or * (enables local API)")
	metricsListen := flag.String("metrics-listen", "", "optional metrics-only loopback IP:port for outbound-only contributors")
	outboundOnly := len(args) > 0 && args[0] == "contribute"
	var quick quickStart
	if outboundOnly {
		args = args[1:]
		quick.flags(flag.CommandLine)
	}
	flag.CommandLine.Parse(args)
	if flag.NArg() != 0 {
		log.Fatal("unexpected arguments; use contribute -config FILE or -config FILE")
	}
	if *showVersion {
		fmt.Println(version.Version)
		return
	}
	var cfg config.Config
	var err error
	if outboundOnly && quick.requested(flag.CommandLine) {
		if *configPath != "" {
			log.Fatal("use either contributor flags or -config, not both")
		}
		cfg, err = quick.prepare(os.Stdout)
	} else {
		path := *configPath
		if path == "" {
			path = os.Getenv("LLM_ROUTER_CONFIG")
		}
		if path == "" {
			log.Fatal("set -config or LLM_ROUTER_CONFIG")
		}
		cfg, err = config.Load(path)
	}
	if err != nil {
		log.Fatal(err)
	}
	if outboundOnly && cfg.Contributor == nil {
		log.Fatal("contribute requires a contributor configuration")
	}
	if *imports != "" {
		if cfg.Contributor == nil {
			log.Fatal("-import-models requires a contributor")
		}
		cfg.Contributor.ImportModels, err = parseModelsCSV(*imports)
		if err != nil {
			log.Fatal(err)
		}
	}
	if cfg.Contributor != nil && len(cfg.Contributor.ImportModels) > 0 {
		if outboundOnly {
			cfg.Listen = "127.0.0.1:1234"
			outboundOnly = false
		}
		if err := cfg.ValidateImports(); err != nil {
			log.Fatal(err)
		}
	}
	if *metricsListen != "" {
		if cfg.Contributor == nil {
			log.Fatal("-metrics-listen requires a contributor")
		}
		cfg.Contributor.MetricsListen = *metricsListen
	}
	if cfg.Contributor != nil && cfg.Contributor.MetricsListen != "" {
		if !outboundOnly {
			log.Fatal("metrics_listen requires outbound-only mode; use /metrics on the local API instead")
		}
		if err := config.ValidateMetricsListen(cfg.Contributor.MetricsListen); err != nil {
			log.Fatal(err)
		}
	}
	llmRouter, err := router.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	if !outboundOnly && cfg.Hub == nil && server.IsLoopbackListen(cfg.Listen) && server.InContainer() {
		log.Printf("warning: listen address %s is loopback inside a container; clients outside the container cannot connect. Use 0.0.0.0:<port> to publish the port", cfg.Listen)
	}
	if cfg.Hub == nil {
		llmRouter.Discover()
		go llmRouter.RunDiscovery()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	closeFederation, err := llmRouter.StartFederation(ctx, stop)
	if err != nil {
		log.Fatal(err)
	}
	defer closeFederation()
	reloadPath := cfg.GuestsFile
	if cfg.Hub != nil {
		reloadPath = cfg.Hub.ContributorsFile
	}
	if cfg.Contributor != nil && cfg.Contributor.SponsorFile != "" {
		reloadPath = cfg.Contributor.SponsorFile
	}
	watchGuestReload(ctx, reloadPath, llmRouter)
	address := cfg.Listen
	var handler http.Handler = llmRouter
	if outboundOnly {
		address = cfg.Contributor.MetricsListen
		if address == "" {
			log.Printf("llm-router %s contributing without inbound listeners", version.Version)
			<-ctx.Done()
			return
		}
		handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != "/metrics" || (req.Method != http.MethodGet && req.Method != http.MethodHead) {
				http.NotFound(w, req)
				return
			}
			llmRouter.ServeHTTP(w, req)
		})
		log.Printf("contributor: metrics only on %s", address)
	}
	httpServer := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("llm-router %s listening on %s with %d endpoints", version.Version, address, len(cfg.Endpoints))
	if err := server.Serve(ctx, httpServer, listener, time.Duration(cfg.ShutdownTimeoutSeconds)*time.Second); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
