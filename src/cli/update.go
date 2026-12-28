package cli

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"
	ada "github.com/miantiao-me/ada/src"
	"github.com/miantiao-me/ada/src/wire"
)

func releaseBase() string {
	if u := os.Getenv("ADA_RELEASES_URL"); u != "" {
		return strings.TrimRight(u, "/")
	}
	return "https://github.com/miantiao-me/ada/releases"
}

func releaseRequest(ctx context.Context, target string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		if parse, ok := errors.AsType[*url.Error](err); ok {
			if strings.HasPrefix(parse.Err.Error(), "invalid port ") {
				return nil, errors.New("InvalidPort")
			}
			return nil, errors.New("InvalidFormat")
		}
		return nil, err
	}
	switch req.URL.Scheme {
	case "":
		return nil, errors.New("InvalidFormat")
	case "http", "https":
	default:
		return nil, errors.New("UnsupportedUriScheme")
	}
	if req.URL.Hostname() == "" {
		return nil, errors.New("UriMissingHost")
	}
	if port := req.URL.Port(); port != "" {
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return nil, errors.New("InvalidPort")
		}
	}
	return req, nil
}

func releaseConnectionErrorName(err error, handshakeFailed bool) string {
	if handshakeFailed {
		return "TlsInitializationFailed"
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return "HttpRequestTruncated"
	}
	if _, ok := errors.AsType[textproto.ProtocolError](err); ok {
		return "HttpHeadersInvalid"
	}
	if e, ok := errors.AsType[net.Error](err); ok && e.Timeout() {
		return "Timeout"
	}
	if name := wire.DNSNotFoundErrorName(err); name != "" {
		return name
	}
	return wire.NetworkErrorName(err)
}

func releaseDisplayURL(raw string) string {
	scheme, rest, absolute := strings.Cut(raw, "://")
	if !absolute {
		return raw
	}
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	if user := strings.LastIndexByte(rest[:end], '@'); user >= 0 {
		return scheme + "://" + rest[user+1:]
	}
	return raw
}

func fetch(ctx context.Context, u string, limit int64) ([]byte, error) {
	transport := ada.NewHTTPTransport()
	defer transport.CloseIdleConnections()
	target := u
	display := releaseDisplayURL(u)
	var r *http.Response
	var encoding string
	for redirects := 0; ; redirects++ {
		req, err := releaseRequest(ctx, target)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", display, err)
		}
		req.Header.Set("User-Agent", "ada/"+ada.Version)
		req.Header.Set("Accept-Encoding", wire.DefaultAcceptEncoding)
		if user := req.URL.User; user != nil {
			password, _ := user.Password()
			req.SetBasicAuth(user.Username(), password)
		}
		var handshakeFailed atomic.Bool
		trace := &httptrace.ClientTrace{TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			handshakeFailed.Store(err != nil)
		}}
		r, err = transport.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
		if err != nil {
			if name := releaseConnectionErrorName(err, handshakeFailed.Load()); name != "" && ctx.Err() == nil {
				return nil, fmt.Errorf("%s: %s", display, name)
			}
			return nil, fmt.Errorf("%s: %w", display, err)
		}
		encoding, err = wire.HTTPContentEncoding(r.Header)
		if err != nil {
			r.Body.Close()
			return nil, fmt.Errorf("%s: %w", display, err)
		}
		// A redirect needs valid headers even when its body uses an encoding we cannot read.
		if r.StatusCode/100 != 3 || r.StatusCode == http.StatusNotModified {
			break
		}
		r.Body.Close()
		if redirects == 3 {
			return nil, fmt.Errorf("%s: TooManyHttpRedirects", display)
		}
		location, present := wire.LastHTTPHeader(r.Header, "Location")
		if !present {
			return nil, fmt.Errorf("%s: HttpRedirectLocationMissing", display)
		}
		next, err := req.URL.Parse(location)
		if err != nil {
			return nil, fmt.Errorf("%s: HttpRedirectLocationInvalid", display)
		}
		target = next.String()
	}
	defer func() { r.Body.Close() }()
	if err := wire.DecodeReleaseHTTPBody(r); err != nil {
		return nil, fmt.Errorf("%s: %w", display, err)
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	switch {
	case err == nil, errors.Is(err, wire.ErrHTTPChecksum):
	case encoding == "identity" && r.ContentLength >= 0 && errors.Is(err, io.ErrUnexpectedEOF):
		// Ada leaves fixed-length data validation to the manifest or asset checksum.
	case err == wire.ErrHTTPDecode:
		return nil, err
	default:
		return nil, fmt.Errorf("%s: %w", display, err)
	}
	if r.StatusCode != 200 {
		return nil, fmt.Errorf("%s: HTTP %d", display, r.StatusCode)
	}
	if int64(len(b)) > limit {
		return nil, errors.New("download exceeds limit")
	}
	return b, nil
}

func latestRelease(ctx context.Context) (string, error) {
	b, err := fetch(ctx, releaseBase()+"/latest/download/latest.json", 64<<10)
	if err != nil && err != wire.ErrHTTPDecode {
		return "", err
	}
	if ada.ValidJSONDocument(b) {
		if version := wire.Str(wire.ParseExact(b)["version"]); version != "" {
			return strings.TrimPrefix(version, "v"), nil
		}
	}
	return "", errors.New("latest.json has no version")
}

// Resolve Homebrew links once. Running a standalone copy inside a mise shell
// must not change who owns that binary.
var installedUpdateCommand = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := ada.ResolveExistingPath(exe); err == nil {
		exe = resolved
	}
	return nativeUpdateCommand(exe)
})

func nativeUpdateCommand(exe string) string {
	const mise = "mise upgrade github:miantiao-me/ada"
	dir := filepath.Dir(exe)
	if filepath.Base(dir) == "bin" {
		dir = filepath.Dir(dir)
	}
	tool := filepath.Dir(dir)
	// mise's identity layout resolves version links to ada-<hash> in its store.
	if name := filepath.Base(dir); strings.HasPrefix(name, "ada-") {
		if _, err := os.Stat(filepath.Join(tool, ".mise-receipts", name)); err == nil {
			return mise
		}
	}
	name, root := filepath.Base(tool), filepath.Dir(tool)
	if name == "ada" && filepath.Base(root) == "Cellar" {
		return "brew upgrade ada"
	}
	if name != "github-miantiao-me-ada" && name != "ada" {
		return ""
	}
	if filepath.Base(root) != "installs" {
		if _, err := os.Stat(filepath.Join(tool, ".mise.backend.toml")); err != nil {
			return ""
		}
	}
	if name == "ada" {
		return "mise upgrade ada"
	}
	return mise
}

func managedUpdateCommand() string {
	tag := "latest"
	if strings.Contains(ada.Version, "-") {
		tag = "next"
	}
	switch os.Getenv("ADA_MANAGED_BY") {
	case "npm":
		return "npm install -g ada@" + tag
	case "pnpm":
		return "pnpm add -g ada@" + tag
	case "npx":
		return "npx ada@" + tag
	}
	return installedUpdateCommand()
}

func Update(ctx context.Context, out, stderr io.Writer, check bool) error {
	if command := managedUpdateCommand(); command != "" {
		fmt.Fprintf(out, "To update ada %s, run %s\n", ada.Version, command)
		return nil
	}
	version, err := latestRelease(ctx)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ada.Version == "dev" {
		fmt.Fprintf(out, "ada dev is a local build; the latest release is %s. Install releases with the install script (see README).\n", version)
		return nil
	}
	if !newerRelease(version) {
		fmt.Fprintf(out, "ada %s is up to date\n", ada.Version)
		return nil
	}
	if check {
		fmt.Fprintf(out, "ada %s is available (this is %s); run: ada update\n", version, ada.Version)
		return nil
	}
	fmt.Fprintf(stderr, "updating ada %s → %s …\n", ada.Version, version)
	if err := installRelease(ctx, version); err != nil {
		return err
	}
	fmt.Fprintf(out, "ada updated to %s\n", version)
	return nil
}

func newerRelease(version string) bool {
	latest, current := releaseNumber(version), releaseNumber(ada.Version)
	return slices.Compare(latest[:], current[:]) > 0
}

func releaseNumber(version string) [3]uint64 {
	version = strings.TrimPrefix(version, "v")
	if suffix := strings.IndexAny(version, "-+"); suffix >= 0 {
		version = version[:suffix]
	}
	var parts [3]uint64
	for i, field := range strings.SplitN(version, ".", len(parts)+1) {
		if i == len(parts) {
			break
		}
		if strings.HasPrefix(field, "_") || strings.HasSuffix(field, "_") {
			continue
		}
		if n, err := strconv.ParseUint(strings.ReplaceAll(field, "_", ""), 10, 64); err == nil {
			parts[i] = n
		}
	}
	return parts
}

func installRelease(ctx context.Context, version string) error {
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	name := "ada-" + runtime.GOOS + "-" + arch
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin, err := downloadRelease(ctx, version, name)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = ada.ResolveExistingPath(exe)
	if err != nil {
		return err
	}
	return installUpdateBinary(ctx, exe, bin)
}

func downloadRelease(ctx context.Context, version, name string) ([]byte, error) {
	const limit = 100 << 20
	base := releaseBase() + "/download/v" + url.PathEscape(version)
	checksums, err := fetch(ctx, base+"/checksums.txt", 1<<20)
	if err != nil && err != wire.ErrHTTPDecode {
		return nil, err
	}
	sums := make(map[string]string)
	for line := range strings.SplitSeq(string(checksums), "\n") {
		f := strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' })
		if len(f) != 2 {
			continue
		}
		file := strings.TrimPrefix(f[1], "*")
		if file != name && file != name+".gz" {
			continue
		}
		if sums[file] != "" {
			return nil, fmt.Errorf("%s: checksum mismatch, not installed", file)
		}
		sums[file] = strings.ToLower(f[0])
	}
	if sums[name] == "" {
		return nil, fmt.Errorf("release v%s has no %s", version, name)
	}
	file := name
	if sums[name+".gz"] != "" {
		file += ".gz"
	}
	data, err := fetch(ctx, base+"/"+file, limit)
	if err != nil && err != wire.ErrHTTPDecode {
		return nil, err
	}
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(data)) != sums[file] {
		return nil, fmt.Errorf("%s: checksum mismatch, not installed", file)
	}
	if file == name {
		return data, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	bin, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if len(bin) > limit {
		return nil, errors.New("download exceeds limit")
	}
	if fmt.Sprintf("%x", sha256.Sum256(bin)) != sums[name] {
		return nil, fmt.Errorf("%s: checksum mismatch, not installed", name)
	}
	return bin, nil
}

func installUpdateBinary(ctx context.Context, exe string, bin []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(filepath.Dir(exe), ".ada-update-*")
	if err != nil {
		return updateStageError(exe, err)
	}
	defer os.RemoveAll(dir)
	// Keep the staged executable private until the swap, regardless of its final mode.
	info, err := os.Stat(dir)
	if err != nil {
		return updateStageError(exe, err)
	}
	if info.Mode().Perm() != 0700 {
		if err := os.Chmod(dir, info.Mode()&os.ModeSetgid|0700); err != nil {
			return updateStageError(exe, err)
		}
	}
	staged := filepath.Join(dir, "binary")
	if err := os.WriteFile(staged, bin, 0777); err != nil {
		return updateStageError(exe, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return replaceUpdateBinary(staged, exe)
}

func updateStageError(exe string, err error) error {
	if pathErr, ok := errors.AsType[*os.PathError](err); ok {
		err = pathErr.Err
	}
	return fmt.Errorf("%w. Reinstall with the install script, or rerun with elevated privileges if Ada is installed in a system directory", ada.FileError("write an update next to", exe, err))
}

func updateDue(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, "update-check"))
	return err != nil || time.Since(info.ModTime()) >= 24*time.Hour
}

func backgroundUpdate(enabled bool) {
	if !enabled || ada.Version == "dev" || os.Getenv("ADA_NO_UPDATE") != "" || os.Getenv("ADA_OFFLINE") != "" {
		return
	}
	dir := ada.DataDir()
	if !updateDue(dir) {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(exe, "__update", dir)
	detachUpdater(cmd)
	if err := cmd.Start(); err == nil {
		go func() { _ = cmd.Wait() }()
	}
}

func runBackgroundUpdate(ctx context.Context, dir string) error {
	if managedUpdateCommand() != "" || ada.Version == "dev" || !updateDue(dir) {
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(dir, "update-check.lock"))
	defer lock.Close()
	locked, err := lock.TryLock()
	if err != nil || !locked || !updateDue(dir) {
		return err
	}
	version, err := latestRelease(ctx)
	if err != nil {
		return err
	}
	if newerRelease(version) {
		note := fmt.Sprintf("ada updated to %s; it takes effect next time you start ada", version)
		if err := installRelease(ctx, version); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			note = fmt.Sprintf("ada %s is available, but updating failed: %s", version, ada.Redact(err.Error()))
		}
		if err := os.WriteFile(filepath.Join(dir, "update-note"), []byte(note), 0600); err != nil {
			return err
		}
	}
	// The lock covers checks in progress. A stamp left by a stopped process would delay the retry.
	return os.WriteFile(filepath.Join(dir, "update-check"), []byte(ada.Version), 0600)
}

func reportUpdate(out io.Writer) {
	dir := ada.DataDir()
	path := filepath.Join(dir, "update-note")
	if _, err := os.Stat(path); err != nil {
		return
	}
	lock := flock.New(filepath.Join(dir, "update-check.lock"))
	defer lock.Close()
	if ok, err := lock.TryLock(); err != nil || !ok {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	const limit = 64 << 10
	note, err := io.ReadAll(io.LimitReader(f, limit))
	f.Close()
	if err == nil && len(note) < limit && os.Remove(path) == nil && len(note) != 0 {
		fmt.Fprintf(out, "\x1b[2m%s\x1b[0m\n", plain(string(note)))
	}
}
