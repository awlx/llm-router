package router

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/awlx/llm-router/internal/config"
	pb "github.com/awlx/llm-router/internal/federation"
)

func TestImportedModelPermissions(t *testing.T) {
	c := config.Default()
	c.GuestsFile = filepath.Join(t.TempDir(), "guests.json")
	all, k1 := mustGuestEntry(t, "wildcard", []string{"*"}, 0, 0, 0, false)
	exact, k2 := mustGuestEntry(t, "exact", []string{"remote/org/m"}, 0, 0, 0, false)
	writeGuestsFile(t, c.GuestsFile, all, exact)
	c.Contributor = &config.Contributor{ImportModels: []string{"org/m"}, ImportPrefix: "remote/"}
	r, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	r.updateImports(context.Background(), nil, &pb.Lease{ImportToken: "test", HeartbeatSeconds: 10, ImportModels: []string{"org/m", "other", "auto"}})
	if got := serveWithKey(r, "GET", "/v1/models", k1); strings.Contains(got.Body.String(), "remote/") {
		t.Fatal("wildcard guest saw imports")
	}
	if got := serveWithKey(r, "GET", "/v1/models/remote/org/m", k1); got.Code != 403 {
		t.Fatal(got.Code)
	}
	if got := serveWithKey(r, "GET", "/v1/models/remote/org/m", k2); got.Code != 200 {
		t.Fatal(got.Code)
	}
	if got := serveWithKey(r, "GET", "/v1/models", k2); !strings.Contains(got.Body.String(), `"remote/org/m"`) || strings.Contains(got.Body.String(), "other") {
		t.Fatal(got.Body.String())
	}
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, guestRequest("POST", "/v1/chat/completions", `{"model":"remote/org/m"}`, k1, "", ""))
	if resp.Code != 403 {
		t.Fatal(resp.Code)
	}
	r.updateImports(context.Background(), nil, &pb.Lease{})
	if r.catalog() != nil {
		t.Fatal("kept a revoked catalog")
	}
}
