package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"webfile/internal/config"
)

func healthServer(t *testing.T, path string) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	return server
}

func writeCertificate(t *testing.T, server *httptest.Server) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "webfile.crt")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

// writeOtherCertificate creates a certificate that differs from the shared
// httptest certificate used by every test TLS server.
func writeOtherCertificate(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "other"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "other.crt")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

func healthContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestGIVEN_ConfiguredCertificate_WHEN_Healthcheck_THEN_PinsTheServerLeaf(t *testing.T) {
	server := healthServer(t, "/files/api/health")
	server.StartTLS()
	defer server.Close()
	cfg := config.Config{Listen: server.Listener.Addr().String(), TLS: config.TLS{CertificateFile: writeCertificate(t, server)}}

	if err := checkHealth(healthContext(t), cfg, "/files"); err != nil {
		t.Fatalf("checkHealth with matching certificate: %v", err)
	}
	if err := checkHealth(healthContext(t), cfg, "/"); err == nil {
		t.Fatal("checkHealth ignored the mounted base path")
	}

	cfg.TLS.CertificateFile = writeOtherCertificate(t)
	err := checkHealth(healthContext(t), cfg, "/files")
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("checkHealth accepted an unpinned certificate: %v", err)
	}
}

func TestGIVEN_LoopbackHTTPListener_WHEN_Healthcheck_THEN_ReportsStatus(t *testing.T) {
	server := healthServer(t, "/api/health")
	server.Start()
	defer server.Close()
	cfg := config.Config{Listen: server.Listener.Addr().String()}
	if err := checkHealth(healthContext(t), cfg, "/"); err != nil {
		t.Fatalf("checkHealth over loopback HTTP: %v", err)
	}
	server.Close()
	if err := checkHealth(healthContext(t), cfg, "/"); err == nil {
		t.Fatal("checkHealth succeeded after the listener stopped")
	}
}

func TestHealthcheckAddressUsesLoopbackForWildcardListeners(t *testing.T) {
	for listen, want := range map[string]string{
		"0.0.0.0:8443":       "127.0.0.1:8443",
		":8443":              "127.0.0.1:8443",
		"[::]:8443":          "[::1]:8443",
		"192.0.2.10:8443":    "192.0.2.10:8443",
		"files.example:8443": "files.example:8443",
	} {
		got, err := healthcheckAddress(listen)
		if err != nil || got != want {
			t.Errorf("healthcheckAddress(%q) = %q, %v; want %q", listen, got, err, want)
		}
	}
}
