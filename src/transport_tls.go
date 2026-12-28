package ada

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

func (env environment) configureCertificateRoots(transport *http.Transport) {
	file := strings.TrimSpace(env.get("SSL_CERT_FILE"))
	dirs := strings.TrimSpace(env.get("SSL_CERT_DIR"))
	if file == "" && dirs == "" && (runtime.GOOS != "linux" || env == nil) {
		return
	}
	config := transport.TLSClientConfig.Clone()
	if config == nil {
		config = &tls.Config{}
	}
	roots := config.RootCAs
	switch {
	case roots != nil:
		roots = roots.Clone()
	case runtime.GOOS == "linux":
		// Go's Unix root pool honors process-wide SSL_CERT_* overrides. Load the
		// OS paths separately so an embedding handle cannot inherit another CA.
		roots = linuxCertificateRoots().Clone()
	default:
		var err error
		roots, err = x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
	}
	if file != "" {
		addCertificateFile(roots, file)
	}
	for _, dir := range filepath.SplitList(dirs) {
		if dir = strings.TrimSpace(dir); dir != "" {
			addCertificateDirectory(roots, dir)
		}
	}
	config.RootCAs = roots
	transport.TLSClientConfig = config
}

var linuxCertificateRoots = sync.OnceValue(func() *x509.CertPool {
	roots := x509.NewCertPool()
	// The system bundle locations used by Ada on Linux.
	for _, file := range []string{
		"/etc/ssl/certs/ca-certificates.crt",
		"/etc/pki/tls/certs/ca-bundle.crt",
		"/etc/ssl/ca-bundle.pem",
		"/etc/pki/tls/cacert.pem",
		"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
		"/etc/ssl/cert.pem",
	} {
		if addCertificateFile(roots, file) {
			return roots
		}
	}
	for _, dir := range []string{"/etc/ssl/certs", "/etc/pki/tls/certs", "/system/etc/security/cacerts"} {
		addCertificateDirectory(roots, dir)
	}
	return roots
})

func addCertificateDirectory(roots *x509.CertPool, dir string) {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if entry.Type().IsRegular() || entry.Type()&os.ModeSymlink != 0 {
			addCertificateFile(roots, filepath.Join(dir, entry.Name()))
		}
	}
}

func addCertificateFile(roots *x509.CertPool, path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	pem, err := os.ReadFile(path)
	return err == nil && roots.AppendCertsFromPEM(pem)
}
