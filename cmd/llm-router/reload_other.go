//go:build !unix

package main

import (
	"context"

	"github.com/awlx/llm-router/internal/router"
)

func watchGuestReload(_ context.Context, _ string, _ *router.Router) {}
