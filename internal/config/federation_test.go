package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMetricsListen(t *testing.T) {
	for _, addr := range []string{"", "127.0.0.1:9096", "[::1]:9096"} {
		if err := ValidateMetricsListen(addr); err != nil {
			t.Fatal(err)
		}
	}
	for _, addr := range []string{":9096", "0.0.0.0:9096", "[::]:9096", "192.0.2.1:9096", "localhost:9096", "127.0.0.1:0", "127.0.0.1"} {
		if ValidateMetricsListen(addr) == nil {
			t.Fatalf("accepted %q", addr)
		}
	}
}

func TestImportScope(t *testing.T) {
	c := Default()
	c.Contributor = &Contributor{ImportModels: []string{"*"}}
	if err := c.ValidateImports(); err != nil || c.Contributor.ImportPrefix != "hub/" {
		t.Fatal("expected prefixed loopback imports")
	}
	c.Listen = "0.0.0.0:1234"
	if c.ValidateImports() == nil {
		t.Fatal("allowed open imports outside loopback")
	}
	c.ClientAPIKey = "fixture"
	if err := c.ValidateImports(); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"bad", "/", "foo/bar/"} {
		c.Contributor.ImportPrefix = prefix
		if c.ValidateImports() == nil {
			t.Fatal("allowed ambiguous namespace")
		}
	}
	c.Contributor.ImportPrefix = "hub/"
	for _, models := range [][]string{{"*", "m"}, {"auto"}, {""}} {
		c.Contributor.ImportModels = models
		if c.ValidateImports() == nil {
			t.Fatal("allowed invalid imports")
		}
	}
}

func TestHubConfigRequiresSeparateNamedUsers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.json")
	load := func(data string) error {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		return err
	}
	const hub = `"hub":{"users_file":"users.json","contributors_file":"nodes.json"}`
	if err := load(`{` + hub + `}`); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{
		`{"hub":{"contributors_file":"nodes.json"}}`,
		`{"hub":{"contributors_file":"users.json","users_file":"./users.json"}}`,
		`{` + hub + `,"guests_file":"guests.json"}`,
		`{` + hub + `,"listen":"0.0.0.0:1234"}`,
		`{` + hub + `,"auth_trusted_cidrs":["127.0.0.1"]}`,
		`{` + hub + `,"endpoints":[{"name":"a","url":"http://localhost"}]}`,
	} {
		if load(data) == nil {
			t.Fatalf("accepted %s", data)
		}
	}
}
