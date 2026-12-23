package federation

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestEnrollmentAndPinnedHandshake(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	addr := server.Listener.Addr().String()
	dir := t.TempDir()
	ca, path := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "hub.pin")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(addr, ""); err == nil {
		t.Fatal("trusted an unknown certificate")
	}
	pin, err := Inspect(addr, ca)
	if err != nil {
		t.Fatal(err)
	}
	wrong := "sha256/" + base64.StdEncoding.EncodeToString(make([]byte, 32))
	if Enroll(addr, ca, wrong, path) == nil {
		t.Fatal("accepted unapproved public key")
	}
	if err := Enroll(addr, ca, pin, path); err != nil {
		t.Fatal(err)
	}
	if Enroll(addr, ca, pin, path) == nil {
		t.Fatal("overwrote existing trust file")
	}
	if _, err := PinnedTLS("localhost:443", ca, path); err == nil {
		t.Fatal("accepted another hub address")
	}
	dial := func(caFile string) error {
		cfg, err := PinnedTLS(addr, caFile, path)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := tls.Dial("tcp", addr, cfg)
		if err == nil {
			conn.Close()
		}
		return err
	}
	if err := dial(ca); err != nil {
		t.Fatal(err)
	}
	if dial("") == nil {
		t.Fatal("pin bypassed chain verification")
	}
	if err := os.WriteFile(path, []byte(addr+" "+wrong), 0600); err != nil {
		t.Fatal(err)
	}
	if dial(ca) == nil {
		t.Fatal("valid certificate bypassed pin")
	}
}
