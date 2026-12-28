package ada

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func pluginFetch(ctx context.Context, network bool, cfg PluginConfig, raw string, opts wire.Object) (*pluginFetchResult, error) {
	request, err := preparePluginFetch(network, cfg, raw, opts)
	if err != nil {
		return nil, err
	}
	p := newPluginHTTPTransport(NewHTTPTransport())
	defer p.transport.CloseIdleConnections()
	return environment(nil).pluginFetch(ctx, p, cfg, request)
}

func TestDeflateModelResponseStreams(t *testing.T) {
	more := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept-Encoding"); got != "gzip, deflate" {
			t.Errorf("Accept-Encoding = %q", got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "deflate")
		encoder := zlib.NewWriter(w)
		defer encoder.Close()
		io.WriteString(encoder, "data: {\"choices\":[{\"delta\":{\"content\":\"reply\"}}]}\n\n")
		if err := encoder.Flush(); err != nil {
			t.Error(err)
			return
		}
		w.(http.Flusher).Flush()
		select {
		case <-more:
			io.WriteString(encoder, "data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	llm := &LLM{client: server.Client()}
	chunk := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		_, err := llm.send(req, "completions", "test", "", nil, nil, func(kind, value string) {
			if kind == "text" {
				chunk <- value
			}
		})
		done <- err
	}()
	select {
	case value := <-chunk:
		if value != "reply" {
			t.Fatalf("first stream delta %q", value)
		}
	case err := <-done:
		t.Fatalf("stream ended before the first delta: %v", err)
	case <-ctx.Done():
		t.Fatal("no delta before the rest of the compressed response")
	}
	close(more)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestResponsesContentEncoding(t *testing.T) {
	const stream = `data: {"type":"response.output_text.delta","delta":"First reply."}

data: {"type":"response.output_item.done","item":{"type":"message","id":"msg_original"}}

data: {"type":"response.completed","response":{"status":"completed"}}

`
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := io.WriteString(writer, stream); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		encoding []string
		valid    bool
	}{
		{"legacy gzip", []string{"x-gzip"}, true},
		{"identity before gzip", []string{"identity", "gzip"}, true},
		{"uppercase gzip", []string{"GZIP"}, false},
		{"duplicate gzip", []string{"gzip", "gzip"}, false},
		{"identity after gzip", []string{"gzip", "identity"}, false},
		{"empty declaration", []string{""}, false},
		{"unknown coding", []string{"br"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}, "Content-Encoding": tc.encoding},
				Body:       io.NopCloser(bytes.NewReader(compressed.Bytes())),
			}
			result, retry, err := readModelResponse(res, "responses", "codex", "", true, nil)
			if !tc.valid {
				if err == nil || err.Error() != "network error: HttpHeadersInvalid" || !retry || len(result.Content) != 0 {
					t.Fatalf("invalid coding = %+v, retry = %t, error = %v", result, retry, err)
				}
				return
			}
			if err != nil || retry || result.Stop != "end_turn" || len(result.Content) != 1 {
				t.Fatalf("decoded stream = %+v, retry = %t, error = %v", result, retry, err)
			}
			if reply := result.Content[0]; reply.Text != "First reply." || wire.Parse(wire.JSON(reply))["_openai_id"] != "msg_original" {
				t.Fatalf("first reply = %+v", reply)
			}
		})
	}
}

func TestPluginFetchKeepsEncodedHeaders(t *testing.T) {
	const plain = `{"text":"fixture"}`
	var body bytes.Buffer
	encoder := gzip.NewWriter(&body)
	io.WriteString(encoder, plain)
	if err := encoder.Close(); err != nil {
		t.Fatal(err)
	}
	length := strconv.Itoa(body.Len())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept-Encoding"); got != "gzip, deflate" {
			t.Errorf("Accept-Encoding = %q", got)
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", length)
		w.Write(body.Bytes())
	}))
	defer server.Close()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			reply, err := pluginFetch(t.Context(), true, PluginConfig{Net: []string{"127.0.0.1"}}, server.URL, wire.Object{"method": method})
			if err != nil {
				t.Fatal(err)
			}
			want := plain
			if method == http.MethodHead {
				want = ""
			}
			if reply.Body != want || reply.Headers.values["content-encoding"] != "gzip" || reply.Headers.values["content-length"] != length {
				t.Fatalf("unexpected response: %#v", reply)
			}
		})
	}
}

func TestPluginFetchKeepsEncodingMetadataOnNoContentResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", r.URL.Query().Get("encoding"))
		if r.URL.Path == "/empty" {
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	cfg := PluginConfig{Net: []string{"127.0.0.1"}}
	for _, encoding := range []string{"gzip", "deflate", "zstd"} {
		t.Run(encoding, func(t *testing.T) {
			reply, err := pluginFetch(t.Context(), true, cfg, server.URL+"/empty?encoding="+encoding, nil)
			if err != nil || reply.Status != http.StatusNoContent || !reply.OK || reply.Body != "" ||
				reply.Headers.values["content-encoding"] != encoding {
				t.Fatalf("204 response = %+v, error = %v", reply, err)
			}
		})
	}
	for _, test := range []struct{ path, message string }{
		{"/empty?encoding=unknown", "HttpHeadersInvalid"},
		{"/ok?encoding=gzip", "ReadFailed"},
	} {
		if _, err := pluginFetch(t.Context(), true, cfg, server.URL+test.path, nil); err == nil ||
			err.Error() != "network error: "+test.message {
			t.Errorf("%s error = %v, want %s", test.path, err, test.message)
		}
	}
}

func TestPluginFetchTreatsClosureAccordingToResponsePhase(t *testing.T) {
	const longHead = "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nX-Fixture: "
	const headEnd = "\r\n\r\n"
	fullHead := longHead + strings.Repeat("x", pluginResponseHeaderLimit-len(longHead)-len(headEnd))
	interim := "HTTP/1.1 100 Continue\r\nX-Fixture: " + strings.Repeat("y", 5000) + headEnd
	responses := map[string]string{
		"/partial-body":       "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\nshort",
		"/partial-head":       "HTTP/1.1 200 OK\r\nContent-Ty",
		"/invalid-head":       "HTTP/1.1 200 OK\r\nContent-Length: unknown\r\n\r\n",
		"/full-head":          fullHead + headEnd,
		"/full-after-interim": interim + fullHead + headEnd,
		"/large-head":         fullHead + "x" + headEnd,
		"/over-after-interim": interim + fullHead + "x" + headEnd,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if head := responses[r.URL.Path]; head != "" {
			fmt.Fprint(rw, head)
			if err := rw.Flush(); err != nil {
				t.Error(err)
			}
		}
	}))
	defer server.Close()
	cfg := PluginConfig{Net: []string{"127.0.0.1"}}
	reply, err := pluginFetch(t.Context(), true, cfg, server.URL+"/partial-body", nil)
	if err != nil || reply.Status != http.StatusOK || reply.Body != "short" || reply.Headers.values["content-length"] != "10" {
		t.Fatalf("partial response = %+v, %v", reply, err)
	}
	for _, path := range []string{"/full-head", "/full-after-interim"} {
		if reply, err := pluginFetch(t.Context(), true, cfg, server.URL+path, nil); err != nil || reply.Status != http.StatusOK ||
			reply.Headers.values["x-fixture"] != strings.TrimPrefix(fullHead, longHead) {
			t.Fatalf("%s did not return the 8192-byte head, error = %v", path, err)
		}
	}
	for _, test := range []struct{ path, message string }{
		{"/close", "HttpConnectionClosing"},
		{"/partial-head", "HttpRequestTruncated"},
		{"/invalid-head", "HttpHeadersInvalid"},
		{"/large-head", "HttpHeadersOversize"},
		{"/over-after-interim", "HttpHeadersOversize"},
	} {
		if _, err := pluginFetch(t.Context(), true, cfg, server.URL+test.path, nil); err == nil ||
			err.Error() != "network error: "+test.message {
			t.Errorf("%s error = %v, want %s", test.path, err, test.message)
		}
	}
}

func TestModelHTTPOverflowUsesDecodedDiagnostic(t *testing.T) {
	escaped := `{"error":{"message":"Maximum\u0020context\u0020length is 4096 tokens."}}`
	padded := `[{"metadata":"` + strings.Repeat("x", 4500) + `","error":{"message":"Please reduce the length of the messages."}}]`
	for _, test := range []struct {
		name     string
		status   int
		body     string
		detail   string
		overflow bool
		retry    bool
	}{
		{"escaped message", 400, escaped, "Maximum context length is 4096 tokens.", true, false},
		{"array after long metadata", 422, padded, "Please reduce the length of the messages.", true, false},
		{"code in raw body", 400, `{"error":{"message":"Invalid request.","code":"context_length_exceeded"}}`, "Invalid request.", true, false},
		{"message after first line", 400, `{"message":"Invalid option.\nMaximum\u0020context\u0020length is 4096 tokens."}`, "Invalid option.", false, false},
		{"message past diagnostic limit", 400, `{"message":"` + strings.Repeat("x", 400) + ` Maximum\u0020context\u0020length"}`, strings.Repeat("x", 400), false, false},
		{"rate limit", 429, escaped, "Maximum context length is 4096 tokens.", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			res := &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(test.body))}
			_, retry, err := readModelResponse(res, "responses", "fixture", "", false, nil)
			if want := fmt.Sprintf("HTTP %d: %s", test.status, test.detail); err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
			if got := overflow(err); got != test.overflow || retry != test.retry {
				t.Errorf("overflow = %t, retry = %t; want %t, %t", got, retry, test.overflow, test.retry)
			}
		})
	}
}

func TestModelHTTPRetries(t *testing.T) {
	transient := []int{408, 409, 425, 429, 500, 502, 503}
	cases := []struct {
		name        string
		statuses    []int
		retryAfter  string
		retryMillis string
		attempts    int32
		err         string
	}{
		{"eighth attempt succeeds", transient, "301", "1", 8, ""},
		{"eighth failure is final", append(slices.Clone(transient), 529), "", "1", 8, "HTTP 529: temporary"},
		{"long provider delay", []int{429}, "301", "", 1, "HTTP 429: temporary (the provider asked to retry after 301s)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := int(count.Add(1))
				body, _ := io.ReadAll(r.Body)
				if string(body) != "test request" {
					t.Errorf("request %d body was %q", attempt, body)
				}
				if attempt <= len(tc.statuses) {
					w.Header().Set("Retry-After", tc.retryAfter)
					w.Header().Set("Retry-After-Ms", tc.retryMillis)
					w.WriteHeader(tc.statuses[attempt-1])
					fmt.Fprint(w, `{"error":{"message":"temporary"}}`)
					return
				}
				fmt.Fprint(w, `{"choices":[{"message":{"content":"reply"}}]}`)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("test request"))
			if err != nil {
				t.Fatal(err)
			}
			llm := &LLM{client: server.Client()}
			result, err := llm.send(req, "completions", "test", "", nil, nil, nil)
			if got := count.Load(); got != tc.attempts {
				t.Errorf("got %d requests, want %d", got, tc.attempts)
			}
			if tc.err != "" {
				if err == nil || err.Error() != tc.err {
					t.Errorf("got error %v, want %q", err, tc.err)
				}
			} else if err != nil || len(result.Content) != 1 || result.Content[0].Text != "reply" {
				t.Errorf("unexpected result: %+v, %v", result, err)
			}
		})
	}
}

func TestModelStreamRetryIgnoresRetryAfterOnHTTPSuccess(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", "301")
			_, _ = io.WriteString(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\",\"message\":\"temporary\"}}}\n\n")
			return
		}
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"Retried."}

data: {"type":"response.output_item.done","item":{"type":"message"}}

data: {"type":"response.completed","response":{"status":"completed"}}

`)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	llm := &LLM{client: server.Client()}
	result, err := llm.send(req, "responses", "test", "", nil, nil, nil)
	if err != nil || requests.Load() != 2 || len(result.Content) != 1 || result.Content[0].Text != "Retried." {
		t.Fatalf("after %d requests, result = %+v, error = %v", requests.Load(), result, err)
	}
}

func TestCancelDuringModelRetryKeepsStepCount(t *testing.T) {
	for _, tc := range []struct {
		name, initialEvent string
		steps              int
	}{
		{"without a response ID", "", 0},
		{"with a response ID", "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_fixture\"}}\n\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, tc.initialEvent)
				io.WriteString(w, "data: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"server_error\",\"message\":\"Temporary failure.\"}}}\n\n")
			}))
			defer server.Close()
			dir := t.TempDir()
			k, err := Open(dir, ":memory:", Config{
				Model: "fixture/main", Titles: false, env: environment{"HOME": dir, "ADA_OFFLINE": "1"},
				Providers: map[string]Provider{"fixture": {
					API: "openai-responses", BaseURL: server.URL, APIKey: "fixture-local", Models: map[string]ModelSpec{"main": {}},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer k.Close()
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			unsubscribe := k.SubscribeNotices(func(u Update) {
				if strings.HasPrefix(u.Text, "retrying model request in ") {
					cancel()
				}
			})
			defer unsubscribe()
			result, err := k.Prompt(ctx, session.ID, Prompt{Text: "Wait for the fixture."})
			if err != nil || result.Stop != "cancelled" || result.Steps != tc.steps || requests.Load() != 1 {
				t.Fatalf("got %+v and %v after %d model requests, want cancellation at step %d", result, err, requests.Load(), tc.steps)
			}
			path, err := k.Store.Events(session.ID, true)
			if err != nil || len(path) != 1 || path[0].Kind != "user" {
				t.Fatalf("history after cancellation = %+v, %v", path, err)
			}
		})
	}
}

func TestModelRetryReportsConnectionFailures(t *testing.T) {
	for _, tc := range []struct{ name, head, notice string }{
		{"closed before headers", "", "network error: HttpConnectionClosing"},
		{"partial response head", "HTTP/1.1 200 OK\r\nContent-Type:", "network error: HttpRequestTruncated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if requests.Add(1) == 1 {
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					if tc.head != "" {
						_, _ = io.WriteString(conn, tc.head)
					}
					return
				}
				fmt.Fprint(w, `{"choices":[{"message":{"content":"Recovered."}}]}`)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			var notices []string
			llm := &LLM{client: server.Client()}
			result, err := llm.send(req, "completions", "test", "", nil, nil, func(kind, text string) {
				if kind == "notice" {
					notices = append(notices, text)
				}
			})
			if err != nil || requests.Load() != 2 || len(result.Content) != 1 || result.Content[0].Text != "Recovered." {
				t.Fatalf("after %d requests, result = %+v, error = %v", requests.Load(), result, err)
			}
			if len(notices) != 1 || !strings.HasSuffix(notices[0], "(attempt 2 of 8): "+tc.notice) {
				t.Fatalf("retry notices = %v, want %s", notices, tc.notice)
			}
		})
	}
}

func TestModelResponseFramingControlsResumedHistory(t *testing.T) {
	const reply = "Original reply."
	const retried = "Retried reply."
	const followup = "Follow-up reply."
	stream := func(text string) string {
		return fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", text) +
			"data: {\"choices\":[{\"finish_reason\":\"stop\"}]}\n\n"
	}
	chunk := fmt.Sprintf("%x\r\n%s\r\n", len(stream(reply)), stream(reply))
	complete := fmt.Sprintf("Content-Length: %d\r\n", len(stream(reply)))
	chunked := "Transfer-Encoding: chunked\r\n"
	var gz, deflated bytes.Buffer
	for _, encoder := range []io.WriteCloser{gzip.NewWriter(&gz), zlib.NewWriter(&deflated)} {
		if _, err := io.WriteString(encoder, stream(reply)); err != nil {
			t.Fatal(err)
		}
		if err := encoder.Close(); err != nil {
			t.Fatal(err)
		}
	}
	gzipChecksum := slices.Clone(gz.Bytes())
	gzipChecksum[len(gzipChecksum)-8] ^= 1
	deflateChecksum := slices.Clone(deflated.Bytes())
	deflateChecksum[len(deflateChecksum)-1] ^= 1
	for _, tc := range []struct {
		name, headers, body, wantError, saved, emitted string
		attempts                                       int32
	}{
		{"complete", complete, stream(reply), "", reply, reply, 1},
		{"short content length", fmt.Sprintf("Content-Length: %d\r\n", len(stream(reply))+50), stream(reply), "", reply, reply, 1},
		{"missing last chunk", chunked, chunk, "network error: HttpChunkTruncated", "", reply, 1},
		{"missing trailer terminator", chunked, chunk + "0\r\n", "network error: HttpChunkTruncated", "", reply, 1},
		{"invalid chunk delimiter", chunked, strings.TrimSuffix(chunk, "\r\n") + "##", "network error: HttpChunkInvalid", "", reply, 1},
		{"malformed trailer field", chunked, chunk + "0\r\nNot a trailer\r\n\r\n", "", reply, reply, 1},
		{"closed before a chunk", chunked, "", "", retried, retried, 2},
		{"missing gzip footer", "Content-Encoding: gzip\r\n", string(gz.Bytes()[:gz.Len()-5]), "", retried, retried, 2},
		{"missing deflate footer", "Content-Encoding: deflate\r\n", string(deflated.Bytes()[:deflated.Len()-3]), "", retried, retried, 2},
		{"gzip checksum", "Content-Encoding: gzip\r\n", string(gzipChecksum), "", reply, reply, 1},
		{"deflate checksum", "Content-Encoding: deflate\r\n", string(deflateChecksum), "", reply, reply, 1},
		{"complete gzip member without a final HTTP chunk", chunked + "Content-Encoding: gzip\r\n",
			fmt.Sprintf("%x\r\n%s\r\n", gz.Len(), gz.Bytes()), "", reply, reply, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				n := calls.Add(1)
				data, err := io.ReadAll(req.Body)
				if err != nil {
					t.Error(err)
					return
				}
				if n == 1 {
					conn, buffered, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					_, _ = fmt.Fprintf(buffered, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n%s\r\n%s", tc.headers, tc.body)
					if err := buffered.Flush(); err != nil {
						t.Error(err)
					}
					return
				}
				text := retried
				if bytes.Contains(data, []byte("Second question.")) {
					text = followup
					for _, earlier := range []string{reply, retried} {
						if included := bytes.Contains(data, []byte(earlier)); included != (tc.saved == earlier) {
							t.Errorf("resumed model request includes %q = %v, saved reply = %q", earlier, included, tc.saved)
						}
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, stream(text))
			}))
			defer server.Close()
			k, _ := mockKernel(t, "", func(c *Config) {
				c.Titles, c.Model = false, "fixture/tiny"
				c.Providers = map[string]Provider{"fixture": {API: "openai-completions", BaseURL: server.URL}}
			})
			session, err := k.NewSession("")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var emitted strings.Builder
			result, err := k.Prompt(ctx, session.ID, Prompt{Text: "First question.", Emit: func(u Update) {
				if u.Kind == "text" {
					emitted.WriteString(u.Text)
				}
			}})
			cause := ""
			if err != nil {
				cause = err.Error()
			}
			if cause != tc.wantError || result.Error != tc.wantError || result.Text != tc.saved || emitted.String() != tc.emitted || calls.Load() != tc.attempts {
				t.Fatalf("initial turn = %+v, output = %q, requests = %d, error = %v", result, emitted.String(), calls.Load(), err)
			}
			result, err = k.Prompt(ctx, session.ID, Prompt{Text: "Second question."})
			if err != nil || result.IsError || result.Text != followup || calls.Load() != tc.attempts+1 {
				t.Fatalf("continued turn = %+v, requests = %d, error = %v", result, calls.Load(), err)
			}
		})
	}
}

func TestModelReturnsRedirectAsProviderError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/model" {
			t.Errorf("model request reached %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
		fmt.Fprint(w, `{"error":{"message":"inference temporarily relocated"}}`)
	}))
	defer server.Close()
	llm, err := newLLM(Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/model", strings.NewReader("request"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = llm.send(req, "completions", "test", "", nil, nil, nil)
	if err == nil || err.Error() != "HTTP 307: inference temporarily relocated" {
		t.Fatalf("error = %v", err)
	}
}

func TestModelIdleTimeoutRetriesOnlyBeforeOutput(t *testing.T) {
	for _, tc := range []struct {
		name, firstFrame string
		attempts         int32
	}{
		{"before output", "data: {}\n\n", 2},
		{"after output", "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				if attempts.Add(1) == 1 {
					fmt.Fprint(w, tc.firstFrame)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply\"},\"finish_reason\":\"stop\"}]}\n\n")
			}))
			defer server.Close()
			client := server.Client()
			client.Transport = modelStreamTransport{base: client.Transport, connectTimeout: time.Second, idleTimeout: 250 * time.Millisecond}
			limit := 5 * time.Second
			if tc.attempts == 1 {
				limit = 750 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("request"))
			if err != nil {
				t.Fatal(err)
			}
			l := &LLM{client: client}
			var streamed strings.Builder
			result, err := l.send(req, "completions", "test", "", nil, nil, func(kind, text string) {
				if kind == "text" {
					streamed.WriteString(text)
				}
			})
			if got := attempts.Load(); got != tc.attempts {
				t.Errorf("attempts = %d, want %d", got, tc.attempts)
			}
			if tc.attempts == 1 {
				if err == nil || err.Error() != "timed out after 250ms" || streamed.String() != "partial" {
					t.Fatalf("result = %+v, streamed = %q, error = %v", result, streamed.String(), err)
				}
			} else if err != nil || len(result.Content) != 1 || result.Content[0].Text != "reply" || streamed.String() != "reply" {
				t.Fatalf("unexpected result: %+v, streamed = %q, error = %v", result, streamed.String(), err)
			}
		})
	}
}

func TestModelActiveHTTP2StreamCanOutlastIdleLimit(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for range 6 {
			fmt.Fprint(w, ": keepalive\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(60 * time.Millisecond)
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply\"},\"finish_reason\":\"stop\"}]}\n\n")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	client := server.Client()
	client.Transport = modelStreamTransport{base: client.Transport, connectTimeout: time.Second, idleTimeout: 300 * time.Millisecond}
	res, err := client.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if res.ProtoMajor != 2 {
		t.Errorf("protocol = %s, want HTTP/2", res.Proto)
	}
	result, retry, err := readModelResponse(res, "completions", "test", "", false, nil)
	if err != nil || retry || len(result.Content) != 1 || result.Content[0].Text != "reply" {
		t.Fatalf("unexpected result: %+v, retry = %t, error = %v", result, retry, err)
	}
}

func TestModelResponseClassifiesOverflowFromProviderDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, api, body, want string
		status                int
		overflow, retry       bool
	}{
		{"HTTP code", "responses", `{"error":{"code":"context_length_exceeded","message":"invalid request"}}`,
			"HTTP 400: invalid request", http.StatusBadRequest, true, false},
		{"code outside the Responses diagnostic", "responses", `{"type":"response.failed","response":{"error":{"code":"context_length_exceeded","message":"invalid request with fixture-key"}}}`,
			"response failed: invalid request with [REDACTED]", http.StatusOK, false, false},
		{"code outside the Chat Completions diagnostic", "completions", `{"error":{"code":"context_length_exceeded","message":"invalid request"}}`,
			"provider error: invalid request", http.StatusOK, false, false},
		{"Chat Completions diagnostic without a message", "completions", `{"error":{"code":"context_length_exceeded"}}`,
			`provider error: {"code":"context_length_exceeded"}`, http.StatusOK, true, false},
		{"code in the Responses diagnostic", "responses", `{"type":"error","code":"context_length_exceeded","message":"invalid request"}`,
			"context_length_exceeded: invalid request", http.StatusOK, true, false},
		{"retriable stream failure", "responses", `{"type":"response.failed","response":{"error":{"code":"server_error","message":"maximum context length exceeded"}}}`,
			"response failed: maximum context length exceeded", http.StatusOK, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if tc.status == http.StatusOK {
				body = "data: " + body + "\n\n"
			}
			res := &http.Response{
				StatusCode: tc.status,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}
			_, retry, err := readModelResponse(res, tc.api, "test", "fixture-key", false, nil)
			if retry != tc.retry || overflow(err) != tc.overflow || err == nil || err.Error() != tc.want {
				t.Fatalf("got retry=%t, overflow=%t, error=%v", retry, overflow(err), err)
			}
		})
	}
}

func TestModelResponsePreservesStructuredProviderErrors(t *testing.T) {
	for _, tc := range []struct {
		body, want string
	}{
		{`{"error":{"message":"Specific diagnostic","detail":"` + strings.Repeat("x", 69000) + `"}}`, "HTTP 400: Specific diagnostic"},
		{`{"error":{"message":""}}`, "HTTP 400: "},
		{`{"error":{"message":"\u00a0A diagnostic\u00a0"}}`, "HTTP 400: \u00a0A diagnostic\u00a0"},
	} {
		res := &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(tc.body)),
		}
		_, retry, err := readModelResponse(res, "completions", "test", "", false, nil)
		if retry || err == nil || err.Error() != tc.want {
			t.Fatalf("got retry=%t, error=%v, want %q", retry, err, tc.want)
		}
	}
}

func TestModelResponseReadFailures(t *testing.T) {
	const media = "text/event-stream"
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"Partial reply.\"}}]}\n\n"
	const done = "data: [DONE]\n\n"
	const invalid = `{"error":{"message":"Invalid option."}}`
	const disconnected = "network error: ReadFailed"
	reset := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	for _, tc := range []struct {
		name, contentType, body, message, output string
		status                                   int
		readErr                                  error
		retry                                    bool
	}{
		{"reset before output", media, "", disconnected, "", 200, reset, true},
		{"reset after output", media, delta, disconnected, "Partial reply.", 200, reset, false},
		{"reset after terminal event", media, delta + done, disconnected, "Partial reply.", 200, reset, false},
		{"mislabeled stream resets after metadata", "text/plain", "extension: ping\n", disconnected, "", 200, reset, true},
		{"gateway metadata before close", "text/plain", "proxy-trace: upstream reconnected\r\n\r\n", "stream ended before the response completed", "", 200, io.EOF, true},
		{"temporary gateway page", "text/html", "<html>Temporary gateway page</html>", "stream ended before the response completed", "", 200, io.EOF, true},
		{"HTTP error with overstated length", "application/json", invalid, "HTTP 400: Invalid option.", "", 400, io.ErrUnexpectedEOF, false},
		{"HTTP error interrupted by a reset", "application/json", invalid, disconnected, "", 400, reset, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req.Header.Set("Accept", media)
			res := &http.Response{
				StatusCode: tc.status,
				Header:     http.Header{"Content-Type": {tc.contentType}},
				Body:       io.NopCloser(io.MultiReader(strings.NewReader(tc.body), iotest.ErrReader(tc.readErr))),
				Request:    req,
			}
			var output strings.Builder
			result, retry, err := readModelResponse(res, "completions", "fixture", "", false, func(_, text string) {
				output.WriteString(text)
			})
			if err == nil || err.Error() != tc.message || retry != tc.retry || output.String() != tc.output || len(result.Content) != 0 {
				t.Fatalf("result = %+v, error = %v, retry = %t, output = %q", result, err, retry, output.String())
			}
		})
	}
}

func TestModelResponseRecognizesEventStreamsThroughProxies(t *testing.T) {
	const sse = `data: {"choices":[{"delta":{"content":"reply"},"finish_reason":"stop"}]}

data: {"usage":{"prompt_tokens":20,"completion_tokens":5}}

data: [DONE]

`
	const jsonBody = `{"choices":[{"message":{"content":"reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":5}}`
	for _, tc := range []struct {
		name, contentType, body string
	}{
		{"mislabeled stream", "text/plain; charset=utf-8", sse},
		{"missing content type", "", "\r\n: keepalive\r\n\r\n" + sse},
		{"stream with event ID", "", "id: 1\n" + sse},
		{"stream resets event ID", "", "id\r\n" + sse},
		{"stream with proxy metadata", "text/plain", "proxy-trace: fixture\r\ncustom-field\r\n" + sse},
		{"stream with long proxy metadata", "text/plain", "proxy-trace: " + strings.Repeat("x", 8192) + "\r\n\r\n" + sse},
		{"declared stream with BOM", "text/event-stream", "\ufeff" + sse},
		{"undeclared stream with BOM", "", "\ufeff" + sse},
		{"mixed-case content type", "Text/Event-Stream; charset=UTF-8", sse},
		{"JSON fallback", "application/json", "\n" + jsonBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req.Header.Set("Accept", "text/event-stream")
			res := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {tc.contentType}},
				Body:       io.NopCloser(iotest.OneByteReader(strings.NewReader(tc.body))),
				Request:    req,
			}
			got, retry, err := readModelResponse(res, "completions", "test", "", false, nil)
			if err != nil || retry || got.Stop != "end_turn" || got.InputTokens != 20 || got.OutputTokens != 5 ||
				len(got.Content) != 1 || got.Content[0].Text != "reply" {
				t.Fatalf("response = %+v, retry = %t, error = %v", got, retry, err)
			}
		})
	}
}
