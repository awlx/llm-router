package config

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// GuestsFileVersion is the supported schema version for guests.json.
	GuestsFileVersion = 1
	// GuestKeyPrefix is the prefix for generated guest API keys.
	GuestKeyPrefix = "sk-lr-"
	maxGuestRPM    = 100000
	guestSaltBytes = 16
	guestKeyBytes  = 32
)

var guestNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// GuestsConfig is the on-disk schema of guests_file.
// The router daemon only reads this file; the CLI manages writes.
type GuestsConfig struct {
	Version int           `json:"version"`
	Guests  []GuestConfig `json:"guests"`
}

// GuestConfig describes one named guest API key and its limits.
type GuestConfig struct {
	MaxInFlightPerModel int      `json:"max_in_flight_per_model,omitempty"`
	AllowSponsor        bool     `json:"allow_sponsor,omitempty"`
	Name                string   `json:"name"`
	KeyHash             string   `json:"key_hash"`
	KeyPrefix           string   `json:"key_prefix,omitempty"`
	Disabled            bool     `json:"disabled,omitempty"`
	AllowedModels       []string `json:"allowed_models"`
	MaxInFlight         int      `json:"max_in_flight,omitempty"`
	RequestsPerMinute   int      `json:"requests_per_minute,omitempty"`
	MaxRequestBytes     int64    `json:"max_request_bytes,omitempty"`
	CreatedAt           string   `json:"created_at,omitempty"`
	RotatedAt           string   `json:"rotated_at,omitempty"`
}

// ValidateGuestName checks whether name is valid for logs, metrics and config.
func ValidateGuestName(name string) error {
	if !guestNamePattern.MatchString(name) {
		return fmt.Errorf("invalid guest name %q: use 1 to 64 letters, digits, '.', '_' or '-', starting with a letter or digit", name)
	}
	return nil
}

// GenerateGuestKey creates a random high-entropy API key.
func GenerateGuestKey() (string, error) {
	var raw [guestKeyBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate guest key: %w", err)
	}
	return GuestKeyPrefix + base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// GuestKeyDisplayPrefix returns a non-secret display prefix for an API key.
func GuestKeyDisplayPrefix(rawKey string) string {
	const visible = len(GuestKeyPrefix) + 6
	if len(rawKey) <= visible {
		return ""
	}
	return rawKey[:visible]
}

// HashGuestKey hashes rawKey with a fresh random salt as sha256:<salt_hex>:<digest_hex>.
func HashGuestKey(rawKey string) (string, error) {
	if rawKey == "" {
		return "", errors.New("guest API key must not be empty")
	}
	var salt [guestSaltBytes]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", fmt.Errorf("generate key salt: %w", err)
	}
	sum := hashWithSalt(salt, rawKey)
	return fmt.Sprintf("sha256:%s:%s", hex.EncodeToString(salt[:]), hex.EncodeToString(sum[:])), nil
}

// ParseGuestKeyHash parses a sha256:<salt_hex>:<digest_hex> string.
func ParseGuestKeyHash(encoded string) (salt [guestSaltBytes]byte, digest [sha256.Size]byte, err error) {
	parts := strings.Split(encoded, ":")
	if len(parts) != 3 || parts[0] != "sha256" {
		return salt, digest, errors.New("key_hash must use format sha256:<salt_hex>:<digest_hex>")
	}
	saltBytes, err := hex.DecodeString(parts[1])
	if err != nil || len(saltBytes) != guestSaltBytes {
		return salt, digest, errors.New("key_hash has an invalid salt")
	}
	digestBytes, err := hex.DecodeString(parts[2])
	if err != nil || len(digestBytes) != sha256.Size {
		return salt, digest, errors.New("key_hash has an invalid digest")
	}
	copy(salt[:], saltBytes)
	copy(digest[:], digestBytes)
	return salt, digest, nil
}

// VerifyGuestKeyHash compares rawKey against salt and digest in constant time.
func VerifyGuestKeyHash(rawKey string, salt [guestSaltBytes]byte, expected [sha256.Size]byte) bool {
	sum := hashWithSalt(salt, rawKey)
	return subtle.ConstantTimeCompare(sum[:], expected[:]) == 1
}

func hashWithSalt(salt [guestSaltBytes]byte, rawKey string) [sha256.Size]byte {
	hash := sha256.New()
	_, _ = hash.Write(salt[:])
	_, _ = hash.Write([]byte(rawKey))
	var sum [sha256.Size]byte
	hash.Sum(sum[:0])
	return sum
}

// Validate checks one guest definition.
func (g GuestConfig) Validate() error {
	if err := ValidateGuestName(g.Name); err != nil {
		return err
	}
	if _, _, err := ParseGuestKeyHash(g.KeyHash); err != nil {
		return fmt.Errorf("guest %q: %w", g.Name, err)
	}
	if len(g.AllowedModels) == 0 {
		return fmt.Errorf("guest %q: allowed_models must list at least one model ID or \"*\"", g.Name)
	}
	seen := make(map[string]bool, len(g.AllowedModels))
	for _, model := range g.AllowedModels {
		if strings.TrimSpace(model) == "" || model != strings.TrimSpace(model) {
			return fmt.Errorf("guest %q: invalid allowed_models entry %q", g.Name, model)
		}
		if seen[model] {
			return fmt.Errorf("guest %q: duplicate allowed_models entry %q", g.Name, model)
		}
		seen[model] = true
	}
	if seen["*"] && len(seen) > 1 {
		return fmt.Errorf("guest %q: allowed_models cannot combine \"*\" with specific model IDs", g.Name)
	}
	if g.MaxInFlight < 0 {
		return fmt.Errorf("guest %q: max_in_flight must be 0 or greater", g.Name)
	}
	if g.RequestsPerMinute < 0 || g.RequestsPerMinute > maxGuestRPM {
		return fmt.Errorf("guest %q: requests_per_minute must be from 0 to %d", g.Name, maxGuestRPM)
	}
	if g.MaxRequestBytes != 0 && g.MaxRequestBytes < 1024 {
		return fmt.Errorf("guest %q: max_request_bytes must be 0 or at least 1024", g.Name)
	}
	return nil
}

// Validate checks the full guests file structure.
func (c GuestsConfig) Validate() error {
	if c.Version != GuestsFileVersion {
		return fmt.Errorf("guests file version must be %d", GuestsFileVersion)
	}
	names := make(map[string]bool, len(c.Guests))
	for _, guest := range c.Guests {
		if err := guest.Validate(); err != nil {
			return err
		}
		if names[guest.Name] {
			return fmt.Errorf("duplicate guest %q", guest.Name)
		}
		names[guest.Name] = true
	}
	return nil
}

// LoadGuests reads and validates a guests.json file.
func LoadGuests(path string) (GuestsConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return GuestsConfig{}, err
	}
	var cfg GuestsConfig
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return GuestsConfig{}, fmt.Errorf("decode guests file: %w", err)
	}
	if cfg.Guests == nil {
		cfg.Guests = []GuestConfig{}
	}
	if err := cfg.Validate(); err != nil {
		return GuestsConfig{}, err
	}
	return cfg, nil
}

// SaveGuests atomically writes a validated guests.json file.
// New files are created with mode 0600. Existing files preserve non-world-readable permissions and ownership.
func SaveGuests(path string, cfg GuestsConfig) error {
	if cfg.Guests == nil {
		cfg.Guests = []GuestConfig{}
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return saveKeyFile(path, encoded)
}

func saveKeyFile(path string, encoded []byte) error {
	mode := os.FileMode(0o600)
	existing, statErr := os.Stat(path)
	if statErr == nil {
		mode = existing.Mode().Perm() & 0o660
		if mode&0o600 != 0o600 {
			mode |= 0o600
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}

	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".guests-*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tempPath)
		}
	}()
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return err
	}
	if statErr == nil {
		preserveFileOwner(temp, existing)
	}
	if _, err := temp.Write(encoded); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
