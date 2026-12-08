package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/awlx/llm-router/internal/config"
)

func TestGuestsCLILifecycle(t *testing.T) {
	dir := t.TempDir()
	guestsPath := filepath.Join(dir, "guests.json")
	cfgPath := filepath.Join(dir, "config.json")
	cfgBody := `{"listen":"127.0.0.1:1234","endpoints":[{"name":"a","url":"http://127.0.0.1:8000"}],"guests_file":"` + guestsPath + `"}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (string, error) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		err := runGuestsCommand(args, &stdout, &stderr)
		return stdout.String(), err
	}

	// Add via -config (creates guests.json automatically).
	out, err := run("add", "-config", cfgPath, "-name", "alice", "-models", "fast-model,auto", "-max-in-flight", "2", "-rpm", "20", "-max-request-bytes", "4096")
	if err != nil {
		t.Fatalf("add failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	key1 := strings.TrimSpace(lines[len(lines)-1])
	if !strings.HasPrefix(key1, config.GuestKeyPrefix) {
		t.Fatalf("expected API key in output, got:\n%s", out)
	}

	// Verify file contains hash, never plaintext key.
	raw, err := os.ReadFile(guestsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), key1) {
		t.Fatal("plaintext key leaked into guests.json")
	}
	loaded, err := config.LoadGuests(guestsPath)
	if err != nil {
		t.Fatal(err)
	}
	salt, digest, err := config.ParseGuestKeyHash(loaded.Guests[0].KeyHash)
	if err != nil || !config.VerifyGuestKeyHash(key1, salt, digest) {
		t.Fatalf("stored hash did not verify generated key: err=%v", err)
	}

	// Duplicate add fails.
	if _, err := run("add", "-file", guestsPath, "-name", "alice", "-models", "*"); err == nil {
		t.Fatal("expected duplicate add error")
	}

	// List shows metadata without hash or key.
	out, err = run("list", "-file", guestsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "alice") || !strings.Contains(out, "fast-model,auto") || strings.Contains(out, key1) || strings.Contains(out, "sha256:") {
		t.Fatalf("unexpected list output:\n%s", out)
	}

	// Update limits without touching key.
	if _, err := run("update", "-file", guestsPath, "-name", "alice", "-models", "fast-model", "-max-in-flight", "1"); err != nil {
		t.Fatal(err)
	}
	loaded, err = config.LoadGuests(guestsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Guests[0].AllowedModels) != 1 || loaded.Guests[0].AllowedModels[0] != "fast-model" || loaded.Guests[0].MaxInFlight != 1 || loaded.Guests[0].RequestsPerMinute != 20 {
		t.Fatalf("unexpected updated guest: %+v", loaded.Guests[0])
	}

	// Disable and re-enable.
	if _, err := run("disable", "-file", guestsPath, "-name", "alice"); err != nil {
		t.Fatal(err)
	}
	loaded, _ = config.LoadGuests(guestsPath)
	if !loaded.Guests[0].Disabled {
		t.Fatal("expected alice disabled")
	}
	if _, err := run("enable", "-file", guestsPath, "-name", "alice"); err != nil {
		t.Fatal(err)
	}
	loaded, _ = config.LoadGuests(guestsPath)
	if loaded.Guests[0].Disabled {
		t.Fatal("expected alice enabled")
	}

	// Rotate replaces key hash and prints a new key.
	out, err = run("rotate", "-file", guestsPath, "-name", "alice")
	if err != nil {
		t.Fatal(err)
	}
	lines = strings.Split(strings.TrimSpace(out), "\n")
	key2 := strings.TrimSpace(lines[len(lines)-1])
	if key2 == key1 || !strings.HasPrefix(key2, config.GuestKeyPrefix) {
		t.Fatalf("unexpected rotated key: %q", key2)
	}
	loaded, _ = config.LoadGuests(guestsPath)
	salt, digest, _ = config.ParseGuestKeyHash(loaded.Guests[0].KeyHash)
	if config.VerifyGuestKeyHash(key1, salt, digest) || !config.VerifyGuestKeyHash(key2, salt, digest) {
		t.Fatal("rotated hash should verify only new key")
	}

	// Remove deletes guest.
	if _, err := run("remove", "-file", guestsPath, "-name", "alice"); err != nil {
		t.Fatal(err)
	}
	loaded, err = config.LoadGuests(guestsPath)
	if err != nil || len(loaded.Guests) != 0 {
		t.Fatalf("expected 0 guests after remove, got %+v err=%v", loaded, err)
	}
}
