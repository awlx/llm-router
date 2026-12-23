package config

import (
	"os"
	"path/filepath"
	"testing"
)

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
