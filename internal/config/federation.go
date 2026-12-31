package config

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const MaxSlots = 128

// SponsorSlots is the shared inference budget per contributor, not its offered capacity.
const SponsorSlots = 2

func (c *Config) ValidateImports() error {
	n := c.Contributor
	if n == nil || len(n.ImportModels) == 0 {
		return nil
	}
	if n.ImportPrefix == "" {
		n.ImportPrefix = "hub/"
	}
	if !strings.HasSuffix(n.ImportPrefix, "/") || ValidateGuestName(strings.TrimSuffix(n.ImportPrefix, "/")) != nil {
		return errors.New("import_prefix must be one namespace ending in /")
	}
	host, _, err := net.SplitHostPort(c.Listen)
	if err != nil || (!net.ParseIP(host).IsLoopback() && c.ClientAPIKey == "" && c.GuestsFile == "") {
		return errors.New("import_models requires loopback or local client authentication")
	}
	for _, id := range n.ImportModels {
		if id == "" || id != strings.TrimSpace(id) || id == AutoModel || (id == "*" && len(n.ImportModels) != 1) {
			return errors.New("import_models must be [\"*\"] or exact remote model IDs")
		}
	}
	return nil
}

type Hub struct {
	QueueTimeoutSeconds     int    `json:"queue_timeout_seconds,omitempty"`
	MaxQueuePerModel        int    `json:"max_queue_per_model,omitempty"`
	UsersFile               string `json:"users_file"`
	Listen                  string `json:"listen"`
	ContributorsFile        string `json:"contributors_file"`
	HeartbeatTimeoutSeconds int    `json:"heartbeat_timeout_seconds,omitempty"`
	Scheduling              string `json:"scheduling,omitempty"`
}

type Contributor struct {
	MaxInFlightPerModel int            `json:"max_in_flight_per_model,omitempty"`
	ModelLimits         map[string]int `json:"model_limits,omitempty"`
	MetricsListen       string         `json:"metrics_listen,omitempty"`
	ImportModels        []string       `json:"import_models,omitempty"`
	ImportPrefix        string         `json:"import_prefix,omitempty"`
	PreferLocal         *bool          `json:"prefer_local,omitempty"`
	PinFile             string         `json:"pin_file"`
	CAFile              string         `json:"ca_file,omitempty"`
	SponsorFile         string         `json:"sponsor_file,omitempty"`
	Hub                 string         `json:"hub"`
	APIKeyEnv           string         `json:"api_key_env"`
	OfferModels         []string       `json:"offer_models"`
	MaxInFlight         int            `json:"max_in_flight"`
	LocalPriority       bool           `json:"local_priority,omitempty"`
}

func ValidateMetricsListen(address string) error {
	if address == "" {
		return nil
	}
	addr, err := netip.ParseAddrPort(address)
	if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 {
		return errors.New("metrics_listen requires a loopback IP and port, for example 127.0.0.1:9096")
	}
	return nil
}

func (c *Config) validateFederation() error {
	if h := c.Hub; h != nil {
		if c.Contributor != nil || len(c.Endpoints) > 0 || c.AutoRouting != nil {
			return errors.New("hub must run separately from local endpoints, contributor and auto_routing")
		}
		if strings.TrimSpace(h.UsersFile) == "" || c.GuestsFile != "" || len(c.AuthTrustedCIDRs) > 0 || len(c.AuthExemptPaths) > 0 {
			return errors.New("hub requires hub.users_file and forbids guests_file, auth_exempt_paths and auth_trusted_cidrs")
		}
		if strings.TrimSpace(h.ContributorsFile) == "" || filepath.Clean(h.ContributorsFile) == filepath.Clean(h.UsersFile) {
			return errors.New("hub requires a separate contributors_file")
		}
		if h.Listen == "" {
			h.Listen = "127.0.0.1:9095"
		}
		for _, address := range []string{h.Listen, c.Listen} {
			host, _, err := net.SplitHostPort(address)
			if err != nil || !net.ParseIP(host).IsLoopback() {
				return errors.New("hub HTTP and gRPC listeners require loopback IPs behind a TLS proxy")
			}
		}
		if h.HeartbeatTimeoutSeconds == 0 {
			h.HeartbeatTimeoutSeconds = 45
		}
		if h.HeartbeatTimeoutSeconds < 3 || h.HeartbeatTimeoutSeconds > 600 {
			return errors.New("hub heartbeat timeout must be 3 to 600 seconds")
		}
		if h.Scheduling != "" && h.Scheduling != "least_loaded" {
			return errors.New("hub scheduling must be least_loaded")
		}
		if (h.QueueTimeoutSeconds == 0) != (h.MaxQueuePerModel == 0) || h.QueueTimeoutSeconds < 0 || h.QueueTimeoutSeconds > 3600 || h.MaxQueuePerModel < 0 || h.MaxQueuePerModel > 1024 {
			return errors.New("hub: disable both queue settings or set queue_timeout_seconds to 1..3600 and max_queue_per_model to 1..1024")
		}
	}
	if n := c.Contributor; n != nil {
		if err := ValidateMetricsListen(n.MetricsListen); err != nil {
			return err
		}
		if err := c.ValidateImports(); err != nil {
			return err
		}
		if strings.TrimSpace(n.PinFile) == "" {
			return errors.New("contributor requires pin_file; use llm-router hub enroll")
		}
		host, port, err := net.SplitHostPort(n.Hub)
		p, e := strconv.ParseUint(port, 10, 16)
		if err != nil || host == "" || strings.ContainsAny(host, "/@?#") || e != nil || p == 0 {
			return errors.New("contributor hub must be host:port")
		}
		if os.Getenv(n.APIKeyEnv) == "" {
			return errors.New("contributor api_key_env must name a nonempty variable")
		}
		if n.MaxInFlight < 1 || n.MaxInFlight > MaxSlots || len(n.OfferModels) == 0 {
			return errors.New("contributor requires 1 to 128 slots and explicit offer_models")
		}
		if n.MaxInFlightPerModel < 0 || n.MaxInFlightPerModel > n.MaxInFlight {
			return errors.New("max_in_flight_per_model must be between 0 and max_in_flight")
		}
		for id, limit := range n.ModelLimits {
			if id == "" || id != strings.TrimSpace(id) || id == "*" || id == AutoModel || limit < 1 || limit > n.MaxInFlight || !(slices.Contains(n.OfferModels, "*") || slices.Contains(n.OfferModels, id)) {
				return errors.New("model_limits requires offered model IDs and limits from 1 to max_in_flight")
			}
		}
		for _, id := range n.OfferModels {
			if id == "" || strings.TrimSpace(id) != id || (id == "*" && len(n.OfferModels) != 1) || id == AutoModel {
				return errors.New("offer_models must be [\"*\"] or local model IDs")
			}
		}
	}
	return nil
}
