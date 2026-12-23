package main

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/awlx/llm-router/internal/config"
)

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
