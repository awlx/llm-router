package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/awlx/llm-router/internal/config"
)

func runGuestsCommand(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printGuestsUsage(stderr)
		return errors.New("missing guests subcommand")
	}
	switch args[0] {
	case "add":
		return runGuestsAdd(args[1:], stdout, stderr)
	case "rotate":
		return runGuestsRotate(args[1:], stdout, stderr)
	case "update":
		return runGuestsUpdate(args[1:], stdout, stderr)
	case "disable":
		return runGuestsSetDisabled(args[1:], true, stdout, stderr)
	case "enable":
		return runGuestsSetDisabled(args[1:], false, stdout, stderr)
	case "remove":
		return runGuestsRemove(args[1:], stdout, stderr)
	case "list":
		return runGuestsList(args[1:], stdout, stderr)
	case "-h", "-help", "--help", "help":
		printGuestsUsage(stdout)
		return nil
	default:
		printGuestsUsage(stderr)
		return fmt.Errorf("unknown guests subcommand %q", args[0])
	}
}

func printGuestsUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: llm-router guests <command> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  add      Create a guest and print a one-time API key")
	fmt.Fprintln(w, "  rotate   Generate a new one-time API key for an existing guest")
	fmt.Fprintln(w, "  update   Change a guest's allowed models or limits")
	fmt.Fprintln(w, "  disable  Disable a guest key without removing it")
	fmt.Fprintln(w, "  enable   Re-enable a disabled guest key")
	fmt.Fprintln(w, "  remove   Delete a guest from the file")
	fmt.Fprintln(w, "  list     List guests without showing keys or hashes")
}

func resolveGuestsPath(fileFlag, configFlag string) (string, error) {
	if trimmed := strings.TrimSpace(fileFlag); trimmed != "" {
		return trimmed, nil
	}
	cfgPath := strings.TrimSpace(configFlag)
	if cfgPath == "" {
		cfgPath = strings.TrimSpace(os.Getenv("LLM_ROUTER_CONFIG"))
	}
	if cfgPath == "" {
		return "", errors.New("set -file or -config (or LLM_ROUTER_CONFIG)")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return "", err
	}
	if cfg.GuestsFile == "" {
		return "", fmt.Errorf("config %q does not set guests_file", cfgPath)
	}
	return cfg.GuestsFile, nil
}

func parseModelsCSV(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	models := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			models = append(models, trimmed)
		}
	}
	if len(models) == 0 {
		return nil, errors.New("-models must list at least one model ID or \"*\"")
	}
	return models, nil
}

func loadGuestsOrEmpty(path string) (config.GuestsConfig, error) {
	cfg, err := config.LoadGuests(path)
	if errors.Is(err, os.ErrNotExist) {
		return config.GuestsConfig{Version: config.GuestsFileVersion, Guests: []config.GuestConfig{}}, nil
	}
	return cfg, err
}

func findGuestIndex(cfg config.GuestsConfig, name string) int {
	for i, guest := range cfg.Guests {
		if guest.Name == name {
			return i
		}
	}
	return -1
}

func runGuestsAdd(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("guests add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	filePath := fs.String("file", "", "path to guests.json")
	configPath := fs.String("config", "", "path to router config.json to read guests_file from")
	name := fs.String("name", "", "unique guest name")
	modelsFlag := fs.String("models", "", "comma-separated allowed model IDs, or \"*\" for all models")
	maxInFlight := fs.Int("max-in-flight", 0, "maximum concurrent inference requests for this guest (0 = unlimited)")
	rpm := fs.Int("rpm", 0, "maximum API requests per minute for this guest (0 = unlimited)")
	maxBytes := fs.Int64("max-request-bytes", 0, "maximum request body size in bytes (0 = router default)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if err := config.ValidateGuestName(*name); err != nil {
		return err
	}
	models, err := parseModelsCSV(*modelsFlag)
	if err != nil {
		return err
	}
	target, err := resolveGuestsPath(*filePath, *configPath)
	if err != nil {
		return err
	}
	cfg, err := loadGuestsOrEmpty(target)
	if err != nil {
		return err
	}
	if findGuestIndex(cfg, *name) >= 0 {
		return fmt.Errorf("guest %q already exists", *name)
	}
	rawKey, err := config.GenerateGuestKey()
	if err != nil {
		return err
	}
	hash, err := config.HashGuestKey(rawKey)
	if err != nil {
		return err
	}
	entry := config.GuestConfig{
		Name:              *name,
		KeyHash:           hash,
		KeyPrefix:         config.GuestKeyDisplayPrefix(rawKey),
		AllowedModels:     models,
		MaxInFlight:       *maxInFlight,
		RequestsPerMinute: *rpm,
		MaxRequestBytes:   *maxBytes,
		CreatedAt:         time.Now().UTC().Format(time.RFC3339),
	}
	cfg.Guests = append(cfg.Guests, entry)
	sort.Slice(cfg.Guests, func(i, j int) bool { return cfg.Guests[i].Name < cfg.Guests[j].Name })
	if err := config.SaveGuests(target, cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Guest %q added to %s\n", entry.Name, target)
	fmt.Fprintf(stdout, "API key (shown once, stored as a salted hash):\n%s\n", rawKey)
	return nil
}

func runGuestsRotate(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("guests rotate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	filePath := fs.String("file", "", "path to guests.json")
	configPath := fs.String("config", "", "path to router config.json to read guests_file from")
	name := fs.String("name", "", "guest name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *name == "" {
		return errors.New("-name is required")
	}
	target, err := resolveGuestsPath(*filePath, *configPath)
	if err != nil {
		return err
	}
	cfg, err := config.LoadGuests(target)
	if err != nil {
		return err
	}
	index := findGuestIndex(cfg, *name)
	if index < 0 {
		return fmt.Errorf("guest %q not found", *name)
	}
	rawKey, err := config.GenerateGuestKey()
	if err != nil {
		return err
	}
	hash, err := config.HashGuestKey(rawKey)
	if err != nil {
		return err
	}
	cfg.Guests[index].KeyHash = hash
	cfg.Guests[index].KeyPrefix = config.GuestKeyDisplayPrefix(rawKey)
	cfg.Guests[index].RotatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := config.SaveGuests(target, cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Guest %q key rotated in %s\n", *name, target)
	fmt.Fprintf(stdout, "API key (shown once, stored as a salted hash):\n%s\n", rawKey)
	return nil
}

func runGuestsUpdate(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("guests update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	filePath := fs.String("file", "", "path to guests.json")
	configPath := fs.String("config", "", "path to router config.json to read guests_file from")
	name := fs.String("name", "", "guest name")
	modelsFlag := fs.String("models", "", "comma-separated allowed model IDs, or \"*\" for all models")
	maxInFlight := fs.Int("max-in-flight", 0, "maximum concurrent inference requests for this guest (0 = unlimited)")
	rpm := fs.Int("rpm", 0, "maximum API requests per minute for this guest (0 = unlimited)")
	maxBytes := fs.Int64("max-request-bytes", 0, "maximum request body size in bytes (0 = router default)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *name == "" {
		return errors.New("-name is required")
	}
	setFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })
	if !setFlags["models"] && !setFlags["max-in-flight"] && !setFlags["rpm"] && !setFlags["max-request-bytes"] {
		return errors.New("specify at least one of -models, -max-in-flight, -rpm, or -max-request-bytes")
	}
	target, err := resolveGuestsPath(*filePath, *configPath)
	if err != nil {
		return err
	}
	cfg, err := config.LoadGuests(target)
	if err != nil {
		return err
	}
	index := findGuestIndex(cfg, *name)
	if index < 0 {
		return fmt.Errorf("guest %q not found", *name)
	}
	if setFlags["models"] {
		models, err := parseModelsCSV(*modelsFlag)
		if err != nil {
			return err
		}
		cfg.Guests[index].AllowedModels = models
	}
	if setFlags["max-in-flight"] {
		cfg.Guests[index].MaxInFlight = *maxInFlight
	}
	if setFlags["rpm"] {
		cfg.Guests[index].RequestsPerMinute = *rpm
	}
	if setFlags["max-request-bytes"] {
		cfg.Guests[index].MaxRequestBytes = *maxBytes
	}
	if err := config.SaveGuests(target, cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Guest %q updated in %s\n", *name, target)
	return nil
}

func runGuestsSetDisabled(args []string, disabled bool, stdout, stderr io.Writer) error {
	verb := "enable"
	if disabled {
		verb = "disable"
	}
	fs := flag.NewFlagSet("guests "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	filePath := fs.String("file", "", "path to guests.json")
	configPath := fs.String("config", "", "path to router config.json to read guests_file from")
	name := fs.String("name", "", "guest name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *name == "" {
		return errors.New("-name is required")
	}
	target, err := resolveGuestsPath(*filePath, *configPath)
	if err != nil {
		return err
	}
	cfg, err := config.LoadGuests(target)
	if err != nil {
		return err
	}
	index := findGuestIndex(cfg, *name)
	if index < 0 {
		return fmt.Errorf("guest %q not found", *name)
	}
	cfg.Guests[index].Disabled = disabled
	if err := config.SaveGuests(target, cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Guest %q %sd in %s\n", *name, verb, target)
	return nil
}

func runGuestsRemove(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("guests remove", flag.ContinueOnError)
	fs.SetOutput(stderr)
	filePath := fs.String("file", "", "path to guests.json")
	configPath := fs.String("config", "", "path to router config.json to read guests_file from")
	name := fs.String("name", "", "guest name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if *name == "" {
		return errors.New("-name is required")
	}
	target, err := resolveGuestsPath(*filePath, *configPath)
	if err != nil {
		return err
	}
	cfg, err := config.LoadGuests(target)
	if err != nil {
		return err
	}
	index := findGuestIndex(cfg, *name)
	if index < 0 {
		return fmt.Errorf("guest %q not found", *name)
	}
	cfg.Guests = append(cfg.Guests[:index], cfg.Guests[index+1:]...)
	if err := config.SaveGuests(target, cfg); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Guest %q removed from %s\n", *name, target)
	return nil
}

func runGuestsList(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("guests list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	filePath := fs.String("file", "", "path to guests.json")
	configPath := fs.String("config", "", "path to router config.json to read guests_file from")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	target, err := resolveGuestsPath(*filePath, *configPath)
	if err != nil {
		return err
	}
	cfg, err := config.LoadGuests(target)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATUS\tKEY_PREFIX\tALLOWED_MODELS\tMAX_IN_FLIGHT\tRPM\tMAX_REQUEST_BYTES")
	for _, guest := range cfg.Guests {
		status := "enabled"
		if guest.Disabled {
			status = "disabled"
		}
		prefix := guest.KeyPrefix
		if prefix == "" {
			prefix = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\n",
			guest.Name, status, prefix, strings.Join(guest.AllowedModels, ","),
			guest.MaxInFlight, guest.RequestsPerMinute, guest.MaxRequestBytes)
	}
	return tw.Flush()
}
