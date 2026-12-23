//go:build unix

package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/awlx/llm-router/internal/router"
)

func watchGuestReload(ctx context.Context, path string, llmRouter *router.Router) {
	if path == "" {
		return
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP)
	go func() {
		defer signal.Stop(signals)
		for {
			select {
			case <-ctx.Done():
				return
			case <-signals:
				if err := llmRouter.ReloadGuests(); err != nil {
					log.Printf("access configuration reload failed: %v", err)
				} else {
					log.Printf("access configuration reloaded: %s", path)
				}
			}
		}
	}()
}
