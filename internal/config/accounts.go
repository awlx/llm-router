package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

type AccountKind string

const (
	Users        AccountKind = "users"
	Contributors AccountKind = "contributors"
	Sponsors     AccountKind = "sponsors"
)

func (kind AccountKind) Prefix() string {
	if kind == Users {
		return "lr-user-"
	}
	if kind == Sponsors {
		return "lr-sponsor-"
	}
	return "lr-node-"
}

// Keep the stores disjoint even when an operator points a command at the wrong file.
type accountFile struct {
	Kind     AccountKind   `json:"kind"`
	Accounts []GuestConfig `json:"accounts"`
}

func (a accountFile) validate(kind AccountKind) error {
	if a.Kind != kind || a.Accounts == nil {
		return fmt.Errorf("expected a %s account file", kind)
	}
	if kind == Sponsors && len(a.Accounts) > 1 {
		return errors.New("only one sponsor account is allowed")
	}
	for _, entry := range a.Accounts {
		if entry.MaxInFlightPerModel != 0 && (kind != Contributors || entry.MaxInFlightPerModel < 0 || entry.MaxInFlightPerModel > entry.MaxInFlight) {
			return errors.New("per-model slots are only for contributors and cannot exceed total slots")
		}
		if !strings.HasPrefix(entry.KeyPrefix, kind.Prefix()) || len(entry.KeyPrefix) != len(kind.Prefix())+6 {
			return errors.New("invalid account key prefix")
		}
		if kind == Contributors {
			if entry.MaxInFlight < 1 || entry.MaxInFlight > MaxSlots || entry.MaxRequestBytes != 0 || entry.RequestsPerMinute != 0 {
				return errors.New("contributors require 1 to 128 slots and no user limits")
			}
			for _, m := range entry.AllowedModels {
				if m == AutoModel {
					return errors.New("cannot offer auto")
				}
			}
		}
	}
	return (GuestsConfig{Version: GuestsFileVersion, Guests: a.Accounts}).Validate()
}

func LoadAccounts(path string, kind AccountKind) (GuestsConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return GuestsConfig{}, err
	}
	var a accountFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if !json.Valid(data) || dec.Decode(&a) != nil {
		return GuestsConfig{}, fmt.Errorf("invalid %s JSON", kind)
	}
	if err := a.validate(kind); err != nil {
		return GuestsConfig{}, err
	}
	return GuestsConfig{Version: GuestsFileVersion, Guests: a.Accounts}, nil
}

func SaveAccounts(path string, kind AccountKind, entries []GuestConfig) error {
	a := accountFile{Kind: kind, Accounts: entries}
	if err := a.validate(kind); err != nil {
		return err
	}
	data, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	return saveKeyFile(path, append(data, '\n'))
}
