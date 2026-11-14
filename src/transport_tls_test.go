package ada

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTransportUsesCustomCertificateRoots(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	certDir := t.TempDir()
	trusted := filepath.Join(certDir, "fixture.0")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(trusted, cert, 0600); err != nil {
		t.Fatal(err)
	}
	invalid := filepath.Join(certDir, "readme.txt")
	if err := os.WriteFile(invalid, []byte("not a PEM certificate"), 0600); err != nil {
		t.Fatal(err)
	}
	fileClient := environment{"SSL_CERT_FILE": " " + trusted + " "}.newHTTPTransport()
	dirClient := environment{
		"SSL_CERT_FILE": invalid,
		"SSL_CERT_DIR":  filepath.Join(certDir, "missing") + string(os.PathListSeparator) + " " + certDir + " ",
	}.newHTTPTransport()
	untrustedClient := environment{"SSL_CERT_FILE": invalid}.newHTTPTransport()

	for _, tc := range []struct {
		name      string
		transport *http.Transport
		trusted   bool
	}{
		{"file", fileClient, true},
		{"directory", dirClient, true},
		{"separate snapshot", untrustedClient, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(tc.transport.CloseIdleConnections)
			client := &http.Client{Transport: tc.transport, Timeout: 3 * time.Second}
			response, err := client.Get(server.URL)
			if err != nil {
				if tc.trusted {
					t.Fatal(err)
				}
				return
			}
			response.Body.Close()
			if !tc.trusted || response.StatusCode != http.StatusNoContent {
				t.Fatalf("unexpected trusted response: %d", response.StatusCode)
			}
		})
	}
}

func TestCustomCertificateRootsExtendExistingTrust(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "fixture.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(path, cert, 0600); err != nil {
		t.Fatal(err)
	}
	system, err := x509.SystemCertPool()
	if err != nil {
		t.Skipf("no system cert pool: %v", err)
	}
	before := system.Clone()
	expected := before.Clone()
	expected.AppendCertsFromPEM(cert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: system}}
	environment{"SSL_CERT_FILE": path}.configureCertificateRoots(transport)
	if !transport.TLSClientConfig.RootCAs.Equal(expected) || !system.Equal(before) {
		t.Fatal("certificate roots were replaced or the original pool was mutated")
	}
}
