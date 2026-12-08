package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGuestKeyGenerateHashVerify(t *testing.T) {
	key, err := GenerateGuestKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, GuestKeyPrefix) || len(key) < len(GuestKeyPrefix)+40 {
		t.Fatalf("unexpected generated key format: %q", key)
	}
	if prefix := GuestKeyDisplayPrefix(key); !strings.HasPrefix(key, prefix) || len(prefix) != len(GuestKeyPrefix)+6 {
		t.Fatalf("unexpected display prefix %q for key %q", prefix, key)
	}
	hashA, err := HashGuestKey(key)
	if err != nil {
		t.Fatal(err)
	}
	hashB, err := HashGuestKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if hashA == hashB {
		t.Fatal("expected distinct random salts for identical keys")
	}
	salt, digest, err := ParseGuestKeyHash(hashA)
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyGuestKeyHash(key, salt, digest) {
		t.Fatal("expected valid key to verify")
	}
	if VerifyGuestKeyHash(key+"x", salt, digest) {
		t.Fatal("expected wrong key to fail verification")
	}
}

func TestSaveAndLoadGuests(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "guests.json")
	key, err := GenerateGuestKey()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := HashGuestKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := GuestsConfig{
		Version: GuestsFileVersion,
		Guests: []GuestConfig{{
			Name:              "alice",
			KeyHash:           hash,
			KeyPrefix:         GuestKeyDisplayPrefix(key),
			AllowedModels:     []string{"fast-model"},
			MaxInFlight:       2,
			RequestsPerMinute: 30,
			MaxRequestBytes:   4096,
		}},
	}
	if err := SaveGuests(path, cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), key) {
		t.Fatal("plaintext key must never be stored in guests.json")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("new file mode=%o, want 0600", info.Mode().Perm())
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := SaveGuests(path, cfg); err != nil {
			t.Fatal(err)
		}
		info, err = os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Fatalf("clamped file mode=%o, want 0640", info.Mode().Perm())
		}
	}
	loaded, err := LoadGuests(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Guests) != 1 || loaded.Guests[0].Name != "alice" || loaded.Guests[0].MaxInFlight != 2 {
		t.Fatalf("loaded=%+v", loaded)
	}
}

func TestLoadGuestsValidation(t *testing.T) {
	hash, err := HashGuestKey("sk-lr-example-secret-value")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		body string
	}{
		{"wrong version", `{"version":2,"guests":[]}`},
		{"unknown field", `{"version":1,"guests":[],"extra":true}`},
		{"invalid name", `{"version":1,"guests":[{"name":"bad name","key_hash":"` + hash + `","allowed_models":["m"]}]}`},
		{"duplicate name", `{"version":1,"guests":[{"name":"a","key_hash":"` + hash + `","allowed_models":["m"]},{"name":"a","key_hash":"` + hash + `","allowed_models":["m"]}]}`},
		{"bad hash", `{"version":1,"guests":[{"name":"a","key_hash":"plain:abc","allowed_models":["m"]}]}`},
		{"empty allowed models", `{"version":1,"guests":[{"name":"a","key_hash":"` + hash + `","allowed_models":[]}]}`},
		{"wildcard mixed", `{"version":1,"guests":[{"name":"a","key_hash":"` + hash + `","allowed_models":["*","m"]}]}`},
		{"duplicate model", `{"version":1,"guests":[{"name":"a","key_hash":"` + hash + `","allowed_models":["m","m"]}]}`},
		{"negative in-flight", `{"version":1,"guests":[{"name":"a","key_hash":"` + hash + `","allowed_models":["m"],"max_in_flight":-1}]}`},
		{"rpm too high", `{"version":1,"guests":[{"name":"a","key_hash":"` + hash + `","allowed_models":["m"],"requests_per_minute":100001}]}`},
		{"max bytes too small", `{"version":1,"guests":[{"name":"a","key_hash":"` + hash + `","allowed_models":["m"],"max_request_bytes":512}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "guests.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadGuests(path); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestLoadConfigGuestsAndTrustedCIDRs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"guests_file":"/tmp/guests.json","guests_max_in_flight":2,"auth_trusted_cidrs":["192.0.2.0/24"]}`)
	cfg, err := Load(path)
	if err != nil || cfg.GuestsFile != "/tmp/guests.json" || cfg.GuestsMaxInFlight != 2 || len(cfg.AuthTrustedCIDRs) != 1 {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
	for _, invalid := range []string{
		`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"auth_trusted_cidrs":["192.0.2.0/24"]}`,
		`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"guests_max_in_flight":2}`,
		`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"guests_file":"/tmp/g.json","guests_max_in_flight":-1}`,
		`{"listen":"127.0.0.1:1","endpoints":[{"name":"a","url":"http://127.0.0.1:2"}],"guests_file":"/tmp/g.json","auth_trusted_cidrs":["bad-cidr"]}`,
	} {
		write(invalid)
		if _, err := Load(path); err == nil {
			t.Fatalf("expected config error for %s", invalid)
		}
	}
}
