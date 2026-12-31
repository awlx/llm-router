package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/awlx/llm-router/internal/config"
)

func runAccounts(kind config.AccountKind, args []string, out, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintf(out, "Usage: llm-router %s add|update|list|rotate|disable|enable|remove [-file %s.json] [-name NAME] [-models IDS] [-max-in-flight N]\n", kind, kind)
		return nil
	}
	op := args[0]
	fs := flag.NewFlagSet(string(kind)+" "+op, flag.ContinueOnError)
	fs.SetOutput(stderr)
	path := fs.String("file", "", "account file")
	cfgPath := fs.String("config", os.Getenv("LLM_ROUTER_CONFIG"), "hub configuration")
	var name, models string
	var slots, perModel, rpm int
	var limit int64
	var sponsor bool
	if op != "list" {
		fs.StringVar(&name, "name", "", "account name")
	}
	if op == "add" || op == "update" {
		if kind != config.Sponsors {
			fs.StringVar(&models, "models", "", "comma-separated model IDs or *")
			defaultSlots := 1
			if kind == config.Contributors {
				defaultSlots = 2
			}
			fs.IntVar(&slots, "max-in-flight", defaultSlots, "concurrent slots")
		} else {
			models = "*"
			slots = config.SponsorSlots
		}
		if kind == config.Contributors {
			fs.IntVar(&perModel, "max-in-flight-per-model", 0, "per-model slot ceiling (0 = shared limit only)")
			fs.BoolVar(&sponsor, "allow-sponsor", op == "add", "allow one live sponsored user (enabled for new contributors)")
		}
		if kind == config.Users {
			fs.IntVar(&rpm, "rpm", 0, "requests per minute (0 = unlimited)")
			fs.Int64Var(&limit, "max-request-bytes", 0, "request body limit (0 = router default)")
		}
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected account arguments")
	}
	if *path == "" {
		if *cfgPath == "" {
			return errors.New("set -file or -config")
		}
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			return err
		}
		if kind == config.Sponsors {
			if cfg.Contributor == nil || cfg.Contributor.SponsorFile == "" {
				return errors.New("no sponsor_file configured")
			}
			*path = cfg.Contributor.SponsorFile
		} else {
			if cfg.Hub == nil {
				return errors.New("not a hub config")
			}
			*path = cfg.Hub.UsersFile
			if kind == config.Contributors {
				*path = cfg.Hub.ContributorsFile
			}
		}
	}
	cfg, err := config.LoadAccounts(*path, kind)
	if err != nil && !(op == "add" && errors.Is(err, os.ErrNotExist)) {
		return err
	}
	if op == "list" {
		for _, a := range cfg.Guests {
			fmt.Fprintf(out, "%s enabled=%t models=%s max_in_flight=%d rpm=%d max_request_bytes=%d allow_sponsor=%t", a.Name, !a.Disabled, strings.Join(a.AllowedModels, ","), a.MaxInFlight, a.RequestsPerMinute, a.MaxRequestBytes, a.AllowSponsor)
			if kind == config.Contributors {
				fmt.Fprintf(out, " max_in_flight_per_model=%d", a.MaxInFlightPerModel)
			}
			fmt.Fprintln(out)
		}
		return nil
	}
	if err := config.ValidateGuestName(name); err != nil {
		return err
	}
	idx := findGuestIndex(cfg, name)
	if op == "add" {
		if idx >= 0 {
			return errors.New("account already exists")
		}
		idx = len(cfg.Guests)
		cfg.Guests = append(cfg.Guests, config.GuestConfig{Name: name, CreatedAt: time.Now().UTC().Format(time.RFC3339)})
	} else if idx < 0 {
		return errors.New("account not found")
	}
	entry := &cfg.Guests[idx]
	var secret string
	switch op {
	case "add", "update":
		set := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
		if op == "update" && !set["models"] && !set["max-in-flight"] && !set["max-in-flight-per-model"] && !set["rpm"] && !set["max-request-bytes"] && !set["allow-sponsor"] {
			return errors.New("specify an account setting to update")
		}
		if op == "add" || set["models"] {
			entry.AllowedModels, err = parseModelsCSV(models)
			if err != nil {
				return err
			}
		}
		if op == "add" || set["max-in-flight"] {
			entry.MaxInFlight = slots
		}
		if set["max-in-flight-per-model"] {
			entry.MaxInFlightPerModel = perModel
		}
		if set["rpm"] {
			entry.RequestsPerMinute = rpm
		}
		if set["max-request-bytes"] {
			entry.MaxRequestBytes = limit
		}
		if op == "add" || set["allow-sponsor"] {
			entry.AllowSponsor = sponsor
		}
	case "rotate":
		entry.RotatedAt = time.Now().UTC().Format(time.RFC3339)
	case "disable", "enable":
		entry.Disabled = op == "disable"
	case "remove":
		cfg.Guests = append(cfg.Guests[:idx], cfg.Guests[idx+1:]...)
	default:
		return errors.New("unknown account command")
	}
	if op == "add" || op == "rotate" {
		raw, err := config.GenerateGuestKey()
		if err != nil {
			return err
		}
		secret = kind.Prefix() + strings.TrimPrefix(raw, config.GuestKeyPrefix)
		entry.KeyPrefix = secret[:len(kind.Prefix())+6]
		entry.KeyHash, err = config.HashGuestKey(secret)
		if err != nil {
			return err
		}
	}
	if err := config.SaveAccounts(*path, kind, cfg.Guests); err != nil {
		return err
	}
	if secret != "" {
		_, err = fmt.Fprintln(out, secret)
		return err
	}
	return nil
}
