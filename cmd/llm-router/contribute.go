package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/awlx/llm-router/internal/config"
	"github.com/awlx/llm-router/internal/federation"
)

type quickStart struct {
	hub, pin, ca, endpoint, models, name, state string
	slots, perModel                             int
}

func (q *quickStart) flags(fs *flag.FlagSet) {
	fs.StringVar(&q.hub, "hub", "", "hub host:port (uses LLM_HUB_KEY)")
	fs.StringVar(&q.pin, "pin", "", "approved hub sha256/ fingerprint (default: LLM_HUB_PIN)")
	fs.StringVar(&q.ca, "ca-file", "", "private hub CA PEM")
	fs.StringVar(&q.endpoint, "endpoint", "", "local model API URL (optional key: LLM_BACKEND_KEY)")
	fs.StringVar(&q.models, "models", "", "comma-separated model IDs or *")
	fs.StringVar(&q.name, "name", "", "personal sponsor name")
	fs.StringVar(&q.state, "state", "", "persistent directory (default: user config directory/llm-router)")
	fs.IntVar(&q.slots, "max-in-flight", 1, "maximum shared worker slots")
	fs.IntVar(&q.perModel, "max-in-flight-per-model", 0, "per-model slot ceiling (0 = shared limit only)")
}

func (q *quickStart) requested(fs *flag.FlagSet) bool {
	used := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name != "config" && f.Name != "version" && f.Name != "import-models" && f.Name != "metrics-listen" {
			used = true
		}
	})
	return used
}

func (q quickStart) prepare(out io.Writer) (config.Config, error) {
	if q.pin == "" {
		q.pin = os.Getenv("LLM_HUB_PIN")
	}
	if q.pin == "" || q.hub == "" || q.endpoint == "" || q.models == "" || q.name == "" {
		return config.Config{}, errors.New("contribute requires -hub, -endpoint, -models, -name and an approved -pin or LLM_HUB_PIN")
	}
	if err := config.ValidateGuestName(q.name); err != nil {
		return config.Config{}, err
	}
	if !strings.HasPrefix(os.Getenv("LLM_HUB_KEY"), config.Contributors.Prefix()) {
		return config.Config{}, errors.New("set LLM_HUB_KEY to a contributor key")
	}
	u, err := url.Parse(q.endpoint)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return config.Config{}, errors.New("use an HTTP(S) endpoint without credentials, query or fragment")
	}
	models, err := parseModelsCSV(q.models)
	if err != nil {
		return config.Config{}, err
	}
	if q.state == "" {
		root, err := os.UserConfigDir()
		if err != nil {
			return config.Config{}, err
		}
		q.state = filepath.Join(root, "llm-router")
	}
	dir := filepath.Join(q.state, "identity")
	c := config.Default()
	c.Endpoints = []config.EndpointConfig{{Name: "local", URL: q.endpoint}}
	if os.Getenv("LLM_BACKEND_KEY") != "" {
		c.Endpoints[0].APIKeyEnv = "LLM_BACKEND_KEY"
	}
	c.Contributor = &config.Contributor{
		MaxInFlightPerModel: q.perModel,
		Hub:                 q.hub, APIKeyEnv: "LLM_HUB_KEY", OfferModels: models, MaxInFlight: q.slots, CAFile: q.ca,
		PinFile: filepath.Join(dir, "hub.pin"), SponsorFile: filepath.Join(dir, "sponsors.json"),
	}
	c, err = config.Complete(c)
	if err != nil {
		return config.Config{}, err
	}
	if _, err := os.Lstat(dir); err == nil {
		pin, err := os.ReadFile(c.Contributor.PinFile)
		if err != nil {
			return config.Config{}, err
		}
		if strings.TrimSpace(string(pin)) != q.hub+" "+q.pin {
			return config.Config{}, errors.New("hub or approved pin differs from stored identity; review enrollment")
		}
		saved, err := config.LoadAccounts(c.Contributor.SponsorFile, config.Sponsors)
		if err != nil {
			return config.Config{}, err
		}
		if len(saved.Guests) != 1 || saved.Guests[0].Name != q.name {
			return config.Config{}, errors.New("stored sponsor missing or name changed; refusing to replace identity")
		}
		return c, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return config.Config{}, err
	}

	// Publish the pin and verifier together, before showing the only copy of the key.
	if err := os.MkdirAll(q.state, 0700); err != nil {
		return config.Config{}, err
	}
	tmp, err := os.MkdirTemp(q.state, ".enroll-")
	if err != nil {
		return config.Config{}, err
	}
	defer os.RemoveAll(tmp)
	if err := federation.Enroll(q.hub, q.ca, q.pin, filepath.Join(tmp, "hub.pin")); err != nil {
		return config.Config{}, err
	}
	var secret bytes.Buffer
	if err := runAccounts(config.Sponsors, []string{"add", "-name", q.name, "-file", filepath.Join(tmp, "sponsors.json")}, &secret, io.Discard); err != nil {
		return config.Config{}, err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return config.Config{}, err
	}
	if _, err := secret.WriteTo(out); err != nil {
		return config.Config{}, fmt.Errorf("could not print personal key; rotate it with sponsors rotate: %w", err)
	}
	return c, nil
}
