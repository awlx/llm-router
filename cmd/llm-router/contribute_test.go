package main

import (
	"bytes"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/awlx/llm-router/internal/config"
	"github.com/awlx/llm-router/internal/federation"
)

func TestQuickStart(t *testing.T) {
	s := httptest.NewUnstartedServer(nil)
	s.EnableHTTP2 = true
	s.StartTLS()
	defer s.Close()
	dir := t.TempDir()
	q := quickStart{hub: s.Listener.Addr().String(), endpoint: "http://localhost:8000/v1", name: "alice", models: "a,b", slots: 1, state: dir, ca: filepath.Join(dir, "ca.pem")}
	if err := os.WriteFile(q.ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	pin, err := federation.Inspect(q.hub, q.ca)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLM_HUB_PIN", pin)
	t.Setenv("LLM_HUB_KEY", "lr-node-fixture")
	var out bytes.Buffer
	reject := func(bad quickStart) {
		t.Helper()
		if _, err := bad.prepare(&out); err == nil || out.Len() != 0 {
			t.Fatal("accepted invalid enrollment or disclosed a key")
		}
	}
	bad := q
	bad.pin = "wrong"
	reject(bad)
	if _, err := os.Stat(filepath.Join(dir, "identity")); !os.IsNotExist(err) {
		t.Fatal("created identity for unapproved hub")
	}
	cfg, err := q.prepare(&out)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSpace(out.String())
	if !strings.HasPrefix(key, config.Sponsors.Prefix()) || strings.Join(cfg.Contributor.OfferModels, ",") != "a,b" {
		t.Fatal("incorrect key or model selection")
	}
	path := cfg.Contributor.SponsorFile
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte(key)) || bytes.Contains(data, []byte(os.Getenv("LLM_HUB_KEY"))) {
		t.Fatal("unexpected credential storage")
	}
	out.Reset()
	s.Close()
	if _, err := q.prepare(&out); err != nil || out.Len() != 0 {
		t.Fatal("restart did not reuse enrollment")
	}
	reject(bad)
	bad = q
	bad.name = "bob"
	reject(bad)
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, after) {
		t.Fatal("changed saved identity")
	}
}
