package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Task 6.2 — TLS tests (docs/specs/PHASE6_EXECUTION_SPEC_v1.md).

// TestLoadTLSCertBothOrNeither: a half-configured pair is a startup error;
// neither configured is plaintext (nil, no error).
func TestLoadTLSCertBothOrNeither(t *testing.T) {
	if _, err := loadTLSCert(Config{TLSCert: "/cert.pem"}); err == nil {
		t.Error("cert without key must refuse")
	}
	if _, err := loadTLSCert(Config{TLSKey: "/key.pem"}); err == nil {
		t.Error("key without cert must refuse")
	}
	cfg, err := loadTLSCert(Config{})
	if err != nil || cfg != nil {
		t.Errorf("no cert configured: cfg = %v, err = %v, want (nil, nil)", cfg, err)
	}
}

// TestLoadTLSCertBrokenRefuses: files that exist but do not parse are a
// refuse-to-start — never a plaintext fallback.
func TestLoadTLSCertBrokenRefuses(t *testing.T) {
	dir := t.TempDir()
	cert := filepath.Join(dir, "cert.pem")
	key := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(cert, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTLSCert(Config{TLSCert: cert, TLSKey: key}); err == nil {
		t.Fatal("a broken cert must refuse to start")
	}
}

// fixtureCA mints a throwaway CA and a server cert for 127.0.0.1 signed by
// it (the Phase 4 mock-forge pattern: the test's own CA, so the client can
// verify the chain instead of skipping verification). It returns the
// cert/key PEM paths for loadTLSCert and the CA pool for the test client.
func fixtureCA(t *testing.T) (certPath, keyPath string, roots *x509.CertPool) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "workbench-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	keyDER, err := x509.MarshalECPrivateKey(srvKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	roots = x509.NewCertPool()
	roots.AddCert(caCert)
	return certPath, keyPath, roots
}

// TestTLSRunServesHTTPSAndWSS: with certs configured, run() serves HTTPS and
// the WS upgrade rides the same connection as WSS — verified against the
// fixture CA (the client verifies the chain; nothing is skipped).
func TestTLSRunServesHTTPSAndWSS(t *testing.T) {
	certPath, keyPath, roots := fixtureCA(t)

	srv, err := NewServer(Config{Addr: "127.0.0.1:0", DataDir: t.TempDir(), Token: "sekret", Models: []string{"qwen"}, DefaultModel: "qwen"})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	tlsCfg, err := loadTLSCert(Config{TLSCert: certPath, TLSKey: keyPath})
	if err != nil {
		t.Fatalf("loadTLSCert: %v", err)
	}

	// run() on a real listener: pick a free port, then serve.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- run(ctx, addr, srv.Handler(), tlsCfg) }()

	// Wait for the listener (run() starts it in a goroutine).
	deadline := time.Now().Add(3 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start listening: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}},
		Timeout:   5 * time.Second,
	}

	// HTTPS: /health (unauthenticated) and an authenticated API call.
	resp, err := client.Get("https://" + addr + "/health")
	if err != nil {
		t.Fatalf("GET /health over TLS: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health over TLS: status = %d, want 200", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, "https://"+addr+"/api/v1/projects", nil)
	req.Header.Set("Authorization", "Bearer sekret")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/projects over TLS: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated API over TLS: status = %d, want 200", resp.StatusCode)
	}

	// WSS: the upgrade rides the TLS connection; the snapshot arrives.
	repo := newCommittedRepo(t)
	body := strings.NewReader(`{"path":"` + repo + `"}`)
	req, _ = http.NewRequest(http.MethodPost, "https://"+addr+"/api/v1/projects", body)
	req.Header.Set("Authorization", "Bearer sekret")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/projects over TLS: %v", err)
	}
	var proj map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&proj)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/v1/projects over TLS: status = %d, body = %v", resp.StatusCode, proj)
	}

	body = strings.NewReader(`{}`)
	req, _ = http.NewRequest(http.MethodPost, "https://"+addr+"/api/v1/projects/"+proj["id"].(string)+"/threads", body)
	req.Header.Set("Authorization", "Bearer sekret")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("POST threads over TLS: %v", err)
	}
	var th map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&th)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST threads over TLS: status = %d", resp.StatusCode)
	}

	wsURL := "wss://" + addr + "/api/v1/threads/" + th["id"].(string) + "/events"
	wsHeader := http.Header{}
	wsHeader.Set("Authorization", "Bearer sekret")
	dialer := &websocket.Dialer{TLSClientConfig: &tls.Config{RootCAs: roots}}
	conn, _, err := dialer.DialContext(ctx, wsURL, wsHeader)
	if err != nil {
		t.Fatalf("WSS dial: %v", err)
	}
	defer conn.Close()
	f := readWSFrame(t, conn, 2*time.Second)
	if f.Kind != "snapshot" {
		t.Fatalf("first WSS frame = %q, want snapshot", f.Kind)
	}
}

// TestTLSPlaintextClientRefused: a plaintext client against the TLS server
// gets a TLS error, not a silent downgrade to plaintext.
func TestTLSPlaintextClientRefused(t *testing.T) {
	certPath, keyPath, _ := fixtureCA(t)

	srv, err := NewServer(Config{Addr: "127.0.0.1:0", DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	tlsCfg, err := loadTLSCert(Config{TLSCert: certPath, TLSKey: keyPath})
	if err != nil {
		t.Fatalf("loadTLSCert: %v", err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- run(ctx, addr, srv.Handler(), tlsCfg) }()

	// Wait for the listener (run() starts it in a goroutine) — the refusal
	// under test is the TLS handshake, not a connection race.
	deadline := time.Now().Add(3 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start listening: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Plaintext HTTP against an HTTPS listener: the server refuses it
	// (400 "client sent an HTTP request to an HTTPS server") — it never
	// serves it, and there is no plaintext fallback to try.
	resp, err := http.Get("http://" + addr + "/health")
	if err != nil {
		t.Fatalf("plaintext client: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("a plaintext client against the TLS server must not be served")
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("plaintext client: status = %d, want 400 (the refusal)", resp.StatusCode)
	}
}
