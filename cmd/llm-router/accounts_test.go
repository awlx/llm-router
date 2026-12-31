package main

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/awlx/llm-router/internal/config"
)

func TestContributorSlotUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nodes.json")
	run := func(op string, args ...string) error {
		return runAccounts(config.Contributors, append([]string{op, "-file", path, "-name", "node"}, args...), io.Discard, io.Discard)
	}
	if err := run("add", "-models", "a,b"); err != nil {
		t.Fatal(err)
	}
	before, err := config.LoadAccounts(path, config.Contributors)
	if err != nil {
		t.Fatal(err)
	}
	if err := run("update", "-max-in-flight", "8", "-max-in-flight-per-model", "2"); err != nil {
		t.Fatal(err)
	}
	if err := run("update", "-max-in-flight-per-model", "9"); err == nil {
		t.Fatal("accepted a limit above the global ceiling")
	}
	after, err := config.LoadAccounts(path, config.Contributors)
	if err != nil {
		t.Fatal(err)
	}
	a := after.Guests[0]
	if a.MaxInFlight != 8 || a.MaxInFlightPerModel != 2 || a.KeyHash != before.Guests[0].KeyHash || !a.AllowSponsor {
		t.Fatal("unexpected contributor settings")
	}
}

func TestContributorSponsorDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "contributors.json")
	run := func(op, name string, args ...string) {
		t.Helper()
		if err := runAccounts(config.Contributors, append([]string{op, "-file", path, "-name", name}, args...), io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "old", "-models", "a", "-allow-sponsor=false")
	run("add", "new", "-models", "a")
	run("update", "old", "-models", "b")
	run("rotate", "new")
	check := func(want bool) {
		t.Helper()
		cfg, err := config.LoadAccounts(path, config.Contributors)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Guests[0].AllowSponsor || cfg.Guests[1].AllowSponsor != want {
			t.Fatal("unexpected sponsor policy")
		}
	}
	check(true)
	run("update", "new", "-allow-sponsor=false")
	check(false)
}

func TestHubAccountCLI(t *testing.T) {
	dir := t.TempDir()
	for _, kind := range []config.AccountKind{config.Users, config.Contributors, config.Sponsors} {
		path := filepath.Join(dir, string(kind)+".json")
		run := func(op string, args ...string) (string, error) {
			var out bytes.Buffer
			err := runAccounts(kind, append([]string{op, "-file", path}, args...), &out, io.Discard)
			return strings.TrimSpace(out.String()), err
		}
		args := []string{"-name", "alice"}
		if kind != config.Sponsors {
			args = append(args, "-models", "*")
		}
		key, err := run("add", args...)
		if err != nil || !strings.HasPrefix(key, kind.Prefix()) {
			t.Fatalf("%s add: %v", kind, err)
		}
		if kind == config.Sponsors {
			if _, err := run("add", "-name", "bob"); err == nil {
				t.Fatal("allowed a second sponsor")
			}
		}
		if kind != config.Users {
			if _, err := config.LoadAccounts(path, config.Users); err == nil {
				t.Fatal("credential store mix-up")
			}
		}
		list, err := run("list")
		if err != nil || strings.Contains(list, key) || !strings.Contains(list, "alice") {
			t.Fatal("invalid account listing")
		}
		next, err := run("rotate", "-name", "alice")
		if err != nil || key == next {
			t.Fatal("rotation failed")
		}
		for _, op := range []string{"disable", "enable", "remove"} {
			if out, err := run(op, "-name", "alice"); err != nil || out != "" {
				t.Fatalf("%s: %v", op, err)
			}
		}
	}
}
