package federation

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net"
	"os"
	"strings"
	"time"
)

func publicKeyPin(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return "sha256/" + base64.StdEncoding.EncodeToString(sum[:])
}

func clientTLS(address, caFile string) (*tls.Config, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil || host == "" {
		return nil, errors.New("expected hub host:port")
	}
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2"}}
	if caFile != "" {
		data, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(data) {
			return nil, errors.New("invalid hub CA file")
		}
	}
	return cfg, nil
}

// Inspect performs a verified TLS handshake only. It sends no RPC or credentials.
func Inspect(address, caFile string) (string, error) {
	cfg, err := clientTLS(address, caFile)
	if err != nil {
		return "", err
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", address, cfg)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	state := conn.ConnectionState()
	if state.NegotiatedProtocol != "h2" {
		return "", errors.New("hub did not negotiate HTTP/2")
	}
	return publicKeyPin(state.PeerCertificates[0]), nil
}

func Enroll(address, caFile, approved, path string) error {
	if approved == "" || path == "" {
		return errors.New("enroll requires -pin and -file")
	}
	actual, err := Inspect(address, caFile)
	if err != nil {
		return err
	}
	if approved != actual {
		return errors.New("hub public key does not match approved fingerprint")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(address + " " + actual + "\n")
	return errors.Join(err, f.Close())
}

// VerifyConnection runs after normal chain and hostname verification, including on resumption.
func PinnedTLS(address, caFile, path string) (*tls.Config, error) {
	cfg, err := clientTLS(address, caFile)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(data))
	if len(fields) != 2 || fields[0] != address || !strings.HasPrefix(fields[1], "sha256/") {
		return nil, errors.New("missing or mismatched hub pin")
	}
	digest, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(fields[1], "sha256/"))
	if err != nil || len(digest) != sha256.Size {
		return nil, errors.New("invalid hub fingerprint")
	}
	cfg.VerifyConnection = func(state tls.ConnectionState) error {
		if state.NegotiatedProtocol != "h2" || len(state.PeerCertificates) == 0 || publicKeyPin(state.PeerCertificates[0]) != fields[1] {
			return errors.New("hub protocol or public key mismatch; verify the hub before re-enrolling")
		}
		return nil
	}
	return cfg, nil
}
