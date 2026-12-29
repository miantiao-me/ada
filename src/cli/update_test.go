package cli

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ada "github.com/miantiao-me/ada/src"
)

func gzipAsset(t *testing.T, binary string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := io.WriteString(w, binary); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestUnixInstallerChecksums(t *testing.T) {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" ||
		arch != "arm64" && (arch != "x64" || runtime.GOOS != "linux") {
		t.Skip("installer is unavailable on this platform")
	}
	script, err := filepath.Abs("../../website/public/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	const binary = "#!/bin/sh\necho ada 0.1.22\n"
	asset := "ada-" + runtime.GOOS + "-" + arch
	checksum := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(binary)), asset)
	packed := gzipAsset(t, binary)
	gzSum := fmt.Sprintf("%x  %s.gz\n", sha256.Sum256(packed), asset)
	for _, tc := range []struct {
		name, checksums string
		install         bool
	}{
		{"missing gzip checksum", checksum, false},
		{"duplicate checksum", checksum + checksum + gzSum, false},
		{"conflicting checksums", strings.Repeat("0", 64) + "  " + asset + "\n" + checksum + gzSum, false},
		{"gzip", strings.ToUpper(checksum[:64]) + " *" + asset + "\r\n" + gzSum, true},
		{"duplicate gzip checksum", checksum + gzSum + gzSum, false},
		{"bad gzip checksum", checksum + strings.Repeat("0", 64) + "  " + asset + ".gz\n", false},
		{"bad binary checksum", strings.Repeat("0", 64) + "  " + asset + "\n" + gzSum, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/latest/download/" + asset + ".gz":
					_, _ = w.Write(packed)
				case "/latest/download/checksums.txt":
					_, _ = io.WriteString(w, tc.checksums)
				default:
					t.Errorf("unexpected installer request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			dir := t.TempDir()
			exe := filepath.Join(dir, "ada")
			const before = "previous ada binary"
			if err := os.WriteFile(exe, []byte(before), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "sh", script)
			cmd.Env = append(os.Environ(), "HOME="+dir, "ADA_RELEASES_URL="+server.URL, "ADA_INSTALL_DIR="+dir,
				"ADA_VERSION=", "no_proxy=127.0.0.1", "NO_PROXY=127.0.0.1")
			output, err := cmd.CombinedOutput()
			want := before
			if tc.install {
				want = binary
				if err != nil {
					t.Fatalf("install failed: %v\n%s", err, output)
				}
			} else if err == nil || (!strings.Contains(string(output), "checksum mismatch for "+asset) && !strings.Contains(string(output), "checksums.txt has no entry for "+asset+".gz")) {
				t.Fatalf("expected checksum failure: %v\n%s", err, output)
			}
			if got, err := os.ReadFile(exe); err != nil || string(got) != want {
				t.Fatalf("installed binary = %q, %v, want %q", got, err, want)
			}
		})
	}
}

func TestDownloadRelease(t *testing.T) {
	const name = "ada-linux-x64"
	const binary = "ada binary"
	packed := gzipAsset(t, binary)
	rawSum := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(binary)), name)
	gzSum := fmt.Sprintf("%x  *%s.gz\r\n", sha256.Sum256(packed), name)
	for _, tc := range []struct {
		name, manifest, file string
		data                 []byte
		wantError            bool
	}{
		{"missing gzip checksum", rawSum, "", nil, true},
		{"gzip", gzSum + rawSum, name + ".gz", packed, false},
		{"duplicate gzip", rawSum + gzSum + gzSum, "", nil, true},
		{"missing raw checksum", gzSum, "", nil, true},
		{"corrupt archive", rawSum + gzSum, name + ".gz", packed[:len(packed)-1], true},
		{"wrong binary", strings.Repeat("0", 64) + "  " + name + "\n" + gzSum, name + ".gz", packed, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const base = "/download/v2.0.1/"
				switch r.URL.Path {
				case base + "checksums.txt":
					io.WriteString(w, tc.manifest)
				case base + tc.file:
					w.Write(tc.data)
				default:
					t.Errorf("unexpected download: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("ADA_RELEASES_URL", server.URL)
			got, err := downloadRelease(t.Context(), "2.0.1", name)
			if tc.wantError {
				if err == nil || got != nil {
					t.Fatalf("accepted invalid release: %q, %v", got, err)
				}
			} else if err != nil || string(got) != binary {
				t.Fatalf("downloaded %q, %v", got, err)
			}
		})
	}
}

func TestUpdateRejectsAmbiguousChecksumsBeforeDownloadingBinary(t *testing.T) {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	asset := "ada-" + runtime.GOOS + "-" + arch
	if runtime.GOOS == "windows" {
		asset += ".exe"
	}
	const version = "0.1.23"
	checksum := strings.Repeat("a", 64) + "  " + asset + "\n"
	for _, tc := range []struct{ name, first string }{
		{"duplicate checksum", checksum},
		{"conflicting checksums", strings.Repeat("b", 64) + " *" + asset + "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var downloads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/download/v"+version+"/checksums.txt" {
					_, _ = io.WriteString(w, tc.first+checksum)
					return
				}
				downloads.Add(1)
				http.NotFound(w, r)
			}))
			defer server.Close()
			t.Setenv("ADA_RELEASES_URL", server.URL)
			want := asset + ": checksum mismatch, not installed"
			if err := installRelease(t.Context(), version); err == nil || err.Error() != want {
				t.Errorf("update error = %v, want %q", err, want)
			}
			if got := downloads.Load(); got != 0 {
				t.Errorf("downloaded %d assets from an ambiguous manifest", got)
			}
		})
	}
}

func TestUpdateReportsInvalidReleaseMirrors(t *testing.T) {
	const path = "/latest/download/latest.json"
	for _, test := range []struct{ mirror, want string }{
		{"releases/ada", "releases/ada" + path + ": InvalidFormat"},
		{"ftp://mirror.invalid", "ftp://mirror.invalid" + path + ": UnsupportedUriScheme"},
		{"http:///releases", "http:///releases" + path + ": UriMissingHost"},
		{"http://fixture-user:fixture-password@mirror.invalid:bad-port", "http://mirror.invalid:bad-port" + path + ": InvalidPort"},
		{"http://mirror.invalid:65536", "http://mirror.invalid:65536" + path + ": InvalidPort"},
	} {
		t.Setenv("ADA_RELEASES_URL", test.mirror)
		if _, err := latestRelease(t.Context()); err == nil || err.Error() != test.want {
			t.Errorf("release check error = %v, want %q", err, test.want)
		}
	}
}

func TestUpdateReportsReleaseMirrorConnectionFailures(t *testing.T) {
	const path = "/latest/download/latest.json"
	t.Run("unknown host", func(t *testing.T) {
		want := "UnknownHostName"
		if runtime.GOOS == "linux" {
			want = "NoAddressReturned"
		}
		err := &net.DNSError{Name: "fixture.invalid", IsNotFound: true}
		if got := releaseConnectionErrorName(fmt.Errorf("dial: %w", err), false); got != want {
			t.Fatalf("release diagnostic = %q, want %q", got, want)
		}
	})
	t.Run("refused connection", func(t *testing.T) {
		var lc net.ListenConfig
		listener, err := lc.Listen(t.Context(), "tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		mirror := "http://" + listener.Addr().String()
		if err := listener.Close(); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ADA_RELEASES_URL", mirror)
		if _, err := latestRelease(t.Context()); err == nil || err.Error() != mirror+path+": ConnectionRefused" {
			t.Fatalf("refused connection reported %v", err)
		}
	})
	for _, test := range []struct{ name, response, diagnostic string }{
		{"closed connection", "", "HttpConnectionClosing"},
		{"interrupted headers", "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n", "HttpRequestTruncated"},
		{"invalid header", "HTTP/1.1 200 OK\r\nInvalid header\r\n\r\n", "HttpHeadersInvalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, rw, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				if _, err := rw.WriteString(test.response); err != nil {
					t.Error(err)
				}
				if err := rw.Flush(); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			t.Setenv("ADA_RELEASES_URL", server.URL)
			if _, err := latestRelease(t.Context()); err == nil || err.Error() != server.URL+path+": "+test.diagnostic {
				t.Fatalf("release check error = %v, want %s", err, test.diagnostic)
			}
		})
	}
}

func TestUpdateReportsTLSInitializationFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(http.Handler) *httptest.Server
	}{
		{"untrusted certificate", httptest.NewTLSServer},
		{"HTTP mirror reached over HTTPS", httptest.NewServer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := tc.start(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("received a request despite the failed TLS handshake")
			}))
			defer server.Close()
			mirror := "https://" + server.Listener.Addr().String()
			t.Setenv("ADA_RELEASES_URL", mirror)
			const path = "/latest/download/latest.json"
			if _, err := latestRelease(t.Context()); err == nil || err.Error() != mirror+path+": TlsInitializationFailed" {
				t.Fatalf("release check error = %v", err)
			}
		})
	}
}

func TestUpdateOmitsReleaseMirrorCredentialsFromErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, ok := r.BasicAuth(); !ok || user != "fixture-user" || password != "fixture-password" {
			t.Error("release request did not authenticate to the mirror")
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	t.Setenv("ADA_RELEASES_URL", "http://fixture-user:fixture-password@"+server.Listener.Addr().String())
	if _, err := latestRelease(t.Context()); err == nil || err.Error() != server.URL+"/latest/download/latest.json: HTTP 401" {
		t.Fatalf("unexpected release check error: %v", err)
	}
}

func TestUpdateReadsCompressedReleaseMetadata(t *testing.T) {
	for _, tc := range []struct {
		name     string
		encoding string
		badSum   bool
	}{
		{"deflate", "deflate", false},
		{"gzip", "gzip", false},
		{"gzip alias", "x-gzip", false},
		{"deflate with damaged trailer", "deflate", true},
		{"gzip with damaged trailer", "gzip", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/latest/download/latest.json" || r.Header.Get("Accept-Encoding") != "gzip, deflate" {
					t.Errorf("unexpected release request %s with encodings %q", r.URL.Path, r.Header.Get("Accept-Encoding"))
				}
				w.Header().Set("Content-Encoding", tc.encoding)
				var encoded bytes.Buffer
				var compressed io.WriteCloser
				if tc.encoding == "deflate" {
					compressed = zlib.NewWriter(&encoded)
				} else {
					compressed = gzip.NewWriter(&encoded)
				}
				if _, err := io.WriteString(compressed, `{"version":"v0.1.23"}`); err != nil {
					t.Error(err)
				}
				if err := compressed.Close(); err != nil {
					t.Error(err)
				}
				body := encoded.Bytes()
				if tc.badSum {
					body[len(body)-4] ^= 0xff
				}
				_, _ = w.Write(body)
			}))
			defer server.Close()
			t.Setenv("ADA_RELEASES_URL", server.URL)
			if version, err := latestRelease(t.Context()); err != nil || version != "0.1.23" {
				t.Fatalf("latest release = %q, error = %v", version, err)
			}
		})
	}
}

func TestUpdateReadsReleaseResponseBodies(t *testing.T) {
	const path = "/latest/download/latest.json"
	const manifest = `{"version":"v0.1.23"}`
	const first = `{"version":`
	gzipMember := func(payload string) string {
		var buf bytes.Buffer
		writer := gzip.NewWriter(&buf)
		if _, err := io.WriteString(writer, payload); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	chunk := func(body string) string { return fmt.Sprintf("%x\r\n%s\r\n", len(body), body) }
	const fixedLength = "Content-Length: 100\r\n"
	const chunked = "Transfer-Encoding: chunked\r\n"
	const gzipHeader = "Content-Encoding: gzip\r\n"
	compressed := gzipMember(manifest)
	for _, tc := range []struct {
		name, status, headers, body string
		manifestError, httpError    string
	}{
		{name: "valid manifest with short fixed-length transfer", headers: fixedLength, body: manifest},
		{name: "incomplete manifest with short fixed-length transfer", headers: fixedLength, body: first, manifestError: "latest.json has no version"},
		{name: "short fixed-length error response", status: "503 Service Unavailable", headers: fixedLength, body: "mirror unavailable", httpError: "HTTP 503"},
		{name: "no content with zstd metadata", status: "204 No Content", headers: "Content-Encoding: zstd\r\n", httpError: "HTTP 204"},
		{name: "not modified with zstd metadata", status: "304 Not Modified", headers: "Content-Encoding: zstd\r\n", httpError: "HTTP 304"},
		{name: "not modified with an empty gzip body", status: "304 Not Modified", headers: gzipHeader, manifestError: "latest.json has no version"},
		{name: "complete chunks", headers: chunked, body: chunk(manifest) + "0\r\n\r\n"},
		{name: "missing final chunk", headers: chunked, body: chunk(manifest), httpError: "HttpChunkTruncated"},
		{name: "invalid chunk delimiter", headers: chunked, body: fmt.Sprintf("%x\r\n%s##", len(manifest), manifest), httpError: "HttpChunkInvalid"},
		{name: "gzip member with trailing bytes", headers: gzipHeader, body: compressed + "mirror footer"},
		{name: "manifest split across gzip members", headers: gzipHeader, body: gzipMember(first) + gzipMember(manifest[len(first):]), manifestError: "latest.json has no version"},
		{name: "complete gzip member with missing final chunk", headers: chunked + gzipHeader, body: chunk(compressed)},
		{name: "gzip member cut off in a chunk", headers: chunked + gzipHeader, body: fmt.Sprintf("%x\r\n%s", len(compressed), compressed[:len(compressed)/2]), httpError: "HttpChunkTruncated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, rw, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				status := tc.status
				if status == "" {
					status = "200 OK"
				}
				fmt.Fprintf(rw, "HTTP/1.1 %s\r\nConnection: close\r\n%s\r\n%s", status, tc.headers, tc.body)
				if err := rw.Flush(); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			t.Setenv("ADA_RELEASES_URL", server.URL)
			version, err := latestRelease(t.Context())
			want := tc.manifestError
			if tc.httpError != "" {
				want = server.URL + path + ": " + tc.httpError
			}
			if want == "" {
				if version != "0.1.23" || err != nil {
					t.Fatalf("latest release = %q, error = %v", version, err)
				}
			} else if version != "" || err == nil || err.Error() != want {
				t.Fatalf("latest release = %q, error = %v, want %s", version, err, want)
			}
		})
	}
}

func TestUpdateFollowsReleaseRedirects(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		redirects int32
		location  []string
		requests  int32
		failure   string
		encoding  string
	}{
		{"three redirects with a relative location", 302, 3, []string{"?hop=%d"}, 4, "", ""},
		{"fourth redirect is refused", 302, 4, []string{"?hop=%d"}, 4, "TooManyHttpRedirects", ""},
		{"multiple choices redirects", 300, 1, []string{"?hop=%d"}, 2, "", ""},
		{"other 3xx responses redirect", 399, 1, []string{"?hop=%d"}, 2, "", ""},
		{"not modified is a status error", 304, 1, []string{"?hop=%d"}, 1, "HTTP 304", ""},
		{"missing location is reported", 302, 1, nil, 1, "HttpRedirectLocationMissing", ""},
		{"last location wins", 302, 1, []string{"/wrong?hop=%d", "?hop=%d"}, 2, "", ""},
		{"redirect with zstd body", 302, 1, []string{"?hop=%d"}, 2, "", "zstd"},
		{"redirect with legacy compression", 302, 1, []string{"?hop=%d"}, 2, "", "x-compress"},
		{"unknown redirect encoding", 302, 1, []string{"?hop=%d"}, 1, "HttpHeadersInvalid", "br"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			const path = "/latest/download/latest.json"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := requests.Add(1)
				want := path
				if n > 1 {
					want += fmt.Sprintf("?hop=%d", n-1)
				}
				if r.Method != http.MethodGet || r.URL.RequestURI() != want {
					t.Errorf("request %d was %s %s, want GET %s", n, r.Method, r.URL.RequestURI(), want)
				}
				if n > tc.redirects {
					_, _ = io.WriteString(w, `{"version":"v0.1.23"}`)
					return
				}
				for _, location := range tc.location {
					w.Header().Add("Location", fmt.Sprintf(location, n))
				}
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				w.WriteHeader(tc.status)
				if tc.encoding != "" {
					_, _ = io.WriteString(w, "Redirecting")
				}
			}))
			defer server.Close()
			t.Setenv("ADA_RELEASES_URL", server.URL)

			version, err := latestRelease(t.Context())
			if tc.failure == "" {
				if version != "0.1.23" || err != nil {
					t.Fatalf("latest release = %q, error = %v", version, err)
				}
			} else if want := server.URL + path + ": " + tc.failure; err == nil || err.Error() != want || version != "" {
				t.Fatalf("latest release = %q, error = %v, want %s", version, err, want)
			}
			if count := requests.Load(); count != tc.requests {
				t.Errorf("got %d requests, want %d", count, tc.requests)
			}
		})
	}
}

func TestUpdateRejectsUnusableManifestEncoding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		values  []string
		failure string
	}{
		{"unsupported", []string{"zstd"}, "HttpContentEncodingUnsupported"},
		{"unknown", []string{"br"}, "HttpHeadersInvalid"},
		{"duplicate", []string{"gzip", "gzip"}, "HttpHeadersInvalid"},
		{"empty declaration", []string{""}, "HttpHeadersInvalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header()["Content-Encoding"] = tc.values
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			t.Setenv("ADA_RELEASES_URL", server.URL)
			version, err := latestRelease(t.Context())
			want := server.URL + "/latest/download/latest.json: " + tc.failure
			if version != "" || err == nil || err.Error() != want {
				t.Fatalf("latest release = %q, error = %v, want %s", version, err, want)
			}
		})
	}
}

func TestManagedUpdateUsesPackageManager(t *testing.T) {
	t.Setenv("ADA_RELEASES_URL", "invalid")
	for _, tc := range []struct{ manager, command string }{
		{"npm", "npm install -g ada@latest"},
		{"pnpm", "pnpm add -g ada@latest"},
		{"npx", "npx ada@latest"},
	} {
		t.Setenv("ADA_MANAGED_BY", tc.manager)
		for _, args := range [][]string{{"update"}, {"update", "--check"}} {
			var out, stderr bytes.Buffer
			if code := Run(t.Context(), args, nil, &out, &stderr); code != 0 || !strings.Contains(out.String(), tc.command) || stderr.Len() != 0 {
				t.Errorf("%s %v: exit=%d, stdout=%q, stderr=%q", tc.manager, args, code, out.String(), stderr.String())
			}
		}
	}
}

func TestNativePackageUpdates(t *testing.T) {
	base := t.TempDir()
	for _, marker := range []string{"store/.mise-receipts/ada-cckkxm5b", "custom/github-miantiao-me-ada/.mise.backend.toml"} {
		path := filepath.Join(base, marker)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ path, command string }{
		{"Cellar/ada/2.0.0_1/bin/ada", "brew upgrade ada"},
		{"mise/installs/github-miantiao-me-ada/2.0.0/ada", "mise upgrade github:miantiao-me/ada"},
		{"custom/installs/github-miantiao-me-ada/2.0.0-beta.1/ada.exe", "mise upgrade github:miantiao-me/ada"},
		{"mise/installs/ada/2.0.0/ada", "mise upgrade ada"},
		{"custom/github-miantiao-me-ada/2.0.0/ada", "mise upgrade github:miantiao-me/ada"},
		{"store/ada-cckkxm5b/ada", "mise upgrade github:miantiao-me/ada"},
		{"store/ada-standalone/ada", ""},
		{"bin/ada", ""},
		{"Cellar/other/2.0.0/bin/ada", ""},
		{"mise/installs/node/24/bin/ada", ""},
		{"projects/ada/2.0.0/ada", ""},
	} {
		path := filepath.Join(base, tc.path)
		if got := nativeUpdateCommand(path); got != tc.command {
			t.Errorf("%s: got %q, want %q", tc.path, got, tc.command)
		}
	}
}

func TestUpdateCheckComparesReleaseNumbers(t *testing.T) {
	priorVersion := ada.Version
	ada.Version = "0.1.22"
	t.Cleanup(func() { ada.Version = priorVersion })
	for _, tc := range []struct {
		published, message string
	}{
		{"0.1.22+build.3", "ada 0.1.22 is up to date\n"},
		{"0.1.22-rc.1", "ada 0.1.22 is up to date\n"},
		{"v0.1.23-rc.1", "ada 0.1.23-rc.1 is available (this is 0.1.22); run: ada update\n"},
		{"000.01.023", "ada 0.1.22 is up to date\n"},
		{"0.1.2__3", "ada 0.1.22 is up to date\n"},
		{"0.1._23", "ada 0.1.22 is up to date\n"},
		{"0.1.23_", "ada 0.1.22 is up to date\n"},
	} {
		t.Run(tc.published, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/latest/download/latest.json" {
					t.Errorf("unexpected request %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				fmt.Fprintf(w, `{"version":%q}`, tc.published)
			}))
			defer server.Close()
			t.Setenv("ADA_RELEASES_URL", server.URL)
			var out, stderr bytes.Buffer
			if err := Update(t.Context(), &out, &stderr, true); err != nil || out.String() != tc.message || stderr.Len() != 0 {
				t.Fatalf("check returned %q, stderr %q, error %v", out.String(), stderr.String(), err)
			}
		})
	}
}

func TestReleasePrecedence(t *testing.T) {
	prior := ada.Version
	t.Cleanup(func() { ada.Version = prior })
	ada.Version = "v1.2.3-rc.9"
	if !newerRelease("1.2.3-rc.10") || !newerRelease("1.2.3") || newerRelease("1.2.3-rc.8") {
		t.Fatal("unexpected prerelease order")
	}
}

func TestUpdateRejectsMalformedReleaseMetadata(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		encoding string
		status   int
	}{
		{"wrong case", `{"Version":"0.1.23"}`, "identity", http.StatusOK},
		{"duplicate key", `{"version":"0.1.23","version":"0.1.24"}`, "identity", http.StatusOK},
		{"damaged gzip manifest", "\x1f\x8b\x08\x00", "gzip", http.StatusOK},
		{"damaged deflate error response", "Not found", "deflate", http.StatusNotFound},
		{"empty deflate error response", "", "deflate", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Encoding", tc.encoding)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			t.Setenv("ADA_RELEASES_URL", server.URL)
			var out, stderr bytes.Buffer
			err := Update(t.Context(), &out, &stderr, true)
			if err == nil || err.Error() != "latest.json has no version" || out.Len() != 0 || stderr.Len() != 0 {
				t.Fatalf("check returned %q, stderr %q, error %v", out.String(), stderr.String(), err)
			}
		})
	}
}

func TestUpdateCancellationReturnsInterruptedExitStatus(t *testing.T) {
	isolateModelCommandTest(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer server.Close()
	t.Setenv("ADA_RELEASES_URL", server.URL)
	var out, stderr bytes.Buffer
	code := Run(ctx, []string{"update", "--check"}, nil, &out, &stderr)
	if code != 130 || out.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("cancelled update: exit=%d, stdout=%q, stderr=%q", code, &out, &stderr)
	}
}

func TestCancelledUpdateKeepsTheInstalledBinary(t *testing.T) {
	target := filepath.Join(t.TempDir(), "ada")
	original := []byte("previous executable fixture")
	if err := os.WriteFile(target, original, 0755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := installUpdateBinary(ctx, target, []byte("replacement fixture")); !errors.Is(err, context.Canceled) {
		t.Fatalf("update after cancellation: %v", err)
	}
	if data, err := os.ReadFile(target); err != nil || !bytes.Equal(data, original) {
		t.Fatalf("installed binary = %q, %v", data, err)
	}
}

func TestInstallUpdateBinaryRespectsUmask(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permissions")
	}
	const newBinary = "updated executable fixture"
	const destination = "ADA_TEST_UPDATE_DESTINATION"
	if target := os.Getenv(destination); target != "" {
		if err := installUpdateBinary(t.Context(), target, []byte(newBinary)); err != nil {
			t.Fatal(err)
		}
		return
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mask string
		want os.FileMode
	}{
		{"0027", 0750},
		{"0077", 0700},
		{"0111", 0666},
	} {
		t.Run(tc.mask, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "ada")
			if err := os.WriteFile(target, []byte("previous executable fixture"), 0755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `umask "$1" && shift && exec "$@"`,
				"sh", tc.mask, self, "-test.run=^TestInstallUpdateBinaryRespectsUmask$")
			if testing.CoverMode() != "" {
				// With umask 0111 the child cannot traverse a directory it creates itself.
				cmd.Args = append(cmd.Args, "-test.gocoverdir="+t.TempDir())
			}
			cmd.Env = append(os.Environ(), destination+"="+target)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("install with umask %s: %v\n%s", tc.mask, err, output)
			}
			data, err := os.ReadFile(target)
			if err != nil || string(data) != newBinary {
				t.Fatalf("installed binary = %q, %v", data, err)
			}
			info, err := os.Stat(target)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != tc.want {
				t.Errorf("installed permissions = %#o, want %#o", got, tc.want)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("update left unexpected files: %v, %v", entries, err)
			}
		})
	}
}

func TestBackgroundUpdateRetriesFailedChecksThenChecksDaily(t *testing.T) {
	priorVersion := ada.Version
	ada.Version = "0.1.22"
	t.Cleanup(func() { ada.Version = priorVersion })
	dir := t.TempDir()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/latest/download/latest.json" {
			t.Errorf("unexpected request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if !updateDue(dir) {
			t.Error("the running check has already postponed the next check")
		}
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"version":"0.1.22"}`)
	}))
	defer server.Close()
	t.Setenv("ADA_RELEASES_URL", server.URL)
	var out, stderr bytes.Buffer
	if code := Run(t.Context(), []string{"__update", dir}, nil, &out, &stderr); code != 1 || out.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("failed background check returned %d, stdout %q, stderr %q", code, out.String(), stderr.String())
	}
	for range 2 {
		if err := runBackgroundUpdate(t.Context(), dir); err != nil {
			t.Fatal(err)
		}
	}
	if count := requests.Load(); count != 2 {
		t.Fatalf("got %d requests after retry and reopened session, want 2", count)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "update-check"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := runBackgroundUpdate(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if count := requests.Load(); count != 3 {
		t.Fatalf("got %d requests after a day, want 3", count)
	}
}

func TestBackgroundUpdateReportsReadableNotesOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
		read bool
	}{
		{"empty", 0, true},
		{"ordinary", 20, true},
		{"below the limit", (64 << 10) - 1, true},
		{"at the limit", 64 << 10, false},
		{"above the limit", (64 << 10) + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			dir := ada.DataDir()
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			note := filepath.Join(dir, "update-note")
			text := bytes.Repeat([]byte{'a'}, tc.size)
			if err := os.WriteFile(note, text, 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			reportUpdate(&out)
			reportUpdate(&out)
			var want string
			if tc.read && tc.size != 0 {
				want = "\x1b[2m" + string(text) + "\x1b[0m\n"
			}
			if got := out.String(); got != want {
				t.Errorf("read %d output bytes, want %d", len(got), len(want))
			}
			_, err := os.Stat(note)
			if tc.read && !errors.Is(err, os.ErrNotExist) || !tc.read && err != nil {
				t.Errorf("update note after reporting: %v, expected removal = %v", err, tc.read)
			}
		})
	}
}
