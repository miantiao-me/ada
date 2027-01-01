package wire

import (
	"compress/gzip"
	"compress/zlib"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/net/http/httpguts"
)

const DefaultAcceptEncoding = "gzip, deflate"
const WebAcceptEncoding = DefaultAcceptEncoding + ", zstd"

func SetUserAgent(headers http.Header, version string) {
	agent := strings.TrimSpace(headers.Get("User-Agent"))
	if agent == "" {
		// Product versions and HTTP field names share the token grammar.
		if !httpguts.ValidHeaderFieldName(version) {
			version = "dev"
		}
		agent = "ada/" + version
	}
	headers.Set("User-Agent", agent)
}

// NoRedirect lets the caller inspect the redirect status, headers and body.
func NoRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Windows sockets use Winsock codes instead of the Unix values in syscall.
const (
	wsaConnectionReset   = syscall.Errno(10054)
	wsaConnectionRefused = syscall.Errno(10061)
)

func NetworkErrorMessage(err error) string {
	if name := NetworkErrorName(err); name != "" {
		return "network error: " + name
	}
	return "network error: " + err.Error()
}

// NetworkErrorName returns the name of a recognized socket error.
func NetworkErrorName(err error) string {
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "HttpConnectionClosing"
	case errors.Is(err, syscall.ECONNREFUSED), runtime.GOOS == "windows" && errors.Is(err, wsaConnectionRefused):
		return "ConnectionRefused"
	case errors.Is(err, syscall.ECONNRESET), runtime.GOOS == "windows" && errors.Is(err, wsaConnectionReset):
		if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "read" {
			return "ReadFailed"
		}
	}
	return ""
}

// DNSNotFoundErrorName returns the diagnostic from Ada's resolver on this platform.
func DNSNotFoundErrorName(err error) string {
	if dns, ok := errors.AsType[*net.DNSError](err); ok && dns.IsNotFound {
		if runtime.GOOS == "linux" {
			return "NoAddressReturned"
		}
		return "UnknownHostName"
	}
	return ""
}

// LastHTTPHeader returns the final occurrence of a single-valued response field.
func LastHTTPHeader(header http.Header, name string) (value string, present bool) {
	values := header.Values(name)
	if len(values) == 0 {
		return "", false
	}
	return values[len(values)-1], true
}

var ErrHTTPEncoding = errors.New("HttpContentEncodingUnsupported")
var ErrHTTPHeaders = errors.New("HttpHeadersInvalid")
var ErrHTTPDecode = errors.New("ReadFailed")

// ErrHTTPChecksum marks a decoded body whose compression checksum did not match.
var ErrHTTPChecksum = httpChecksumError{ErrHTTPDecode}

type httpChecksumError struct{ error }

func (e httpChecksumError) Unwrap() error { return e.error }

type chunkedBodyError string

func (e chunkedBodyError) Error() string { return string(e) }

func (chunkedBodyError) Unwrap() error { return ErrHTTPDecode }

type chunkedHTTPBody struct{ io.ReadCloser }

func (b chunkedHTTPBody) Read(dst []byte) (int, error) {
	n, err := b.ReadCloser.Read(dst)
	switch {
	case err == nil || err == io.EOF:
		return n, err
	case errors.Is(err, io.ErrUnexpectedEOF):
		return n, chunkedBodyError("HttpChunkTruncated")
	case err.Error() == "http: unexpected EOF reading trailer", err.Error() == "invalid byte in chunk length":
		return n, chunkedBodyError("HttpChunkTruncated")
	case err.Error() == "malformed chunked encoding":
		return n, chunkedBodyError("HttpChunkInvalid")
	}
	// Ada drains trailer fields without interpreting them. net/http has
	// already closed the connection, so only this response can complete.
	if _, ok := errors.AsType[textproto.ProtocolError](err); ok && strings.HasPrefix(err.Error(), "malformed MIME header") {
		return n, io.EOF
	}
	return n, err
}

// HTTPTransport negotiates the encodings used by the standard HTTP endpoints.
type HTTPTransport struct {
	Base    http.RoundTripper
	Version string
}

func (t HTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	SetUserAgent(req.Header, t.Version)
	if req.Header.Get("Accept-Encoding") == "" {
		req.Header.Set("Accept-Encoding", DefaultAcceptEncoding)
	}
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	res, err := base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if err := DecodeHTTPBody(res, DefaultAcceptEncoding); err != nil {
		res.Body.Close()
		return nil, err
	}
	return res, nil
}

type decodedHTTPBody struct {
	source     io.ReadCloser
	newDecoder func(io.Reader) (io.ReadCloser, error)
	model      bool
	mu         sync.Mutex
	decoder    io.ReadCloser
	initErr    error
	closed     bool
}

func compressionReadError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrHTTPDecode) {
		return err
	}
	if errors.Is(err, gzip.ErrChecksum) || errors.Is(err, zlib.ErrChecksum) {
		return ErrHTTPChecksum
	}
	return ErrHTTPDecode
}

func (b *decodedHTTPBody) Read(dst []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, http.ErrBodyReadAfterClose
	}
	// A stream can flush its headers before it produces any compressed data.
	if b.newDecoder != nil {
		decoder, err := b.newDecoder(b.source)
		b.newDecoder = nil
		if err != nil {
			b.initErr = compressionReadError(err)
		} else {
			b.decoder = decoder
		}
	}
	if b.initErr != nil {
		return 0, b.initErr
	}
	n, err := b.decoder.Read(dst)
	if err != nil && err != io.EOF {
		err = compressionReadError(err)
		if b.model {
			// Ada consumes the footer without checking its checksum. A read
			// that cannot reach the footer does not expose its current batch.
			if errors.Is(err, ErrHTTPChecksum) {
				return n, io.EOF
			}
			return 0, err
		}
	}
	return n, err
}

func (b *decodedHTTPBody) Close() error {
	// Closing the source first unblocks a concurrent read on a live stream.
	err := b.source.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed && b.decoder != nil {
		err = errors.Join(err, b.decoder.Close())
	}
	b.closed = true
	return err
}

// HTTPContentEncoding reads Ada's response coding before a client follows redirects or reads a body.
func HTTPContentEncoding(header http.Header) (string, error) {
	encoding := "identity"
	for _, value := range header.Values("Content-Encoding") {
		if encoding != "identity" {
			return "", ErrHTTPHeaders
		}
		switch value := strings.Trim(value, " \t"); value {
		case "identity", "gzip", "deflate", "compress", "zstd":
			encoding = value
		case "x-gzip":
			encoding = "gzip"
		case "x-compress":
			encoding = "compress"
		default:
			return "", ErrHTTPHeaders
		}
	}
	return encoding, nil
}

// DecodeHTTPBody preserves the original headers for callers such as ada.fetch.
func DecodeHTTPBody(res *http.Response, accepted string) error {
	return decodeHTTPBody(res, accepted, httpBodyDefault)
}

// DecodeModelHTTPBody uses the model client's framing and decompression behavior.
func DecodeModelHTTPBody(res *http.Response) error {
	return decodeHTTPBody(res, DefaultAcceptEncoding, httpBodyModel)
}

// DecodeReleaseHTTPBody distinguishes download framing errors from decompression errors.
func DecodeReleaseHTTPBody(res *http.Response) error {
	return decodeHTTPBody(res, DefaultAcceptEncoding, httpBodyRelease)
}

type httpBodyMode uint8

const (
	httpBodyDefault httpBodyMode = iota
	httpBodyModel
	httpBodyRelease
)

func decodeHTTPBody(res *http.Response, accepted string, mode httpBodyMode) error {
	encoding, err := HTTPContentEncoding(res.Header)
	if err != nil {
		return err
	}
	if mode != httpBodyDefault && slices.Contains(res.TransferEncoding, "chunked") {
		res.Body = chunkedHTTPBody{res.Body}
	}
	bodyless := res.StatusCode == http.StatusNoContent || res.StatusCode == http.StatusNotModified
	// The release reader still checks for a gzip or deflate stream on a 304.
	if encoding == "identity" || res.StatusCode == http.StatusNotModified && mode != httpBodyRelease ||
		bodyless && (encoding == "zstd" || encoding == "compress") ||
		res.Request != nil && res.Request.Method == http.MethodHead {
		return nil
	}
	body := &decodedHTTPBody{source: res.Body, model: mode == httpBodyModel}
	switch encoding {
	case "gzip":
		body.newDecoder = func(r io.Reader) (io.ReadCloser, error) {
			decoder, err := gzip.NewReader(r)
			if err == nil && mode != httpBodyDefault {
				// Ada finishes the read at the end of the first gzip member.
				decoder.Multistream(false)
			}
			return decoder, err
		}
	case "deflate":
		body.newDecoder = zlib.NewReader
	case "zstd":
		if accepted != WebAcceptEncoding {
			return ErrHTTPEncoding
		}
		body.newDecoder = newZstdReader
	default:
		return ErrHTTPEncoding
	}
	res.Body = body
	return nil
}

func newZstdReader(source io.Reader) (io.ReadCloser, error) {
	decoder, err := zstd.NewReader(source, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(8<<20))
	if err != nil {
		return nil, err
	}
	return decoder.IOReadCloser(), nil
}
