package ada

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/wire"
)

const modelConnectTimeout = 30 * time.Second
const modelIdleTimeout = 120 * time.Second

func newModelTransport(base *http.Transport) modelStreamTransport {
	base.TLSHandshakeTimeout = modelConnectTimeout
	return modelStreamTransport{base: base, connectTimeout: modelConnectTimeout, idleTimeout: modelIdleTimeout}
}

type modelStreamTransport struct {
	base                        http.RoundTripper
	connectTimeout, idleTimeout time.Duration
}

func (t modelStreamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	activity := newModelActivity(cancel, t.connectTimeout, t.idleTimeout)
	trace := &httptrace.ClientTrace{
		GotConn:      func(httptrace.GotConnInfo) { activity.progress() },
		WroteRequest: func(httptrace.WroteRequestInfo) { activity.progress() },
	}
	res, err := t.base.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if err != nil {
		activity.stop()
		if timeout, ok := context.Cause(ctx).(modelTimeoutError); ok {
			return nil, timeout
		}
		return nil, err
	}
	if res.Body == http.NoBody {
		activity.stop()
	} else {
		activity.progress()
		res.Body = &modelResponseBody{ReadCloser: res.Body, activity: activity, ctx: ctx}
	}
	return res, nil
}

type modelTimeoutError time.Duration

func (e modelTimeoutError) Error() string {
	limit := time.Duration(e)
	if limit >= time.Second {
		return fmt.Sprintf("timed out after %ds", (limit+time.Second-1)/time.Second)
	}
	return fmt.Sprintf("timed out after %dms", limit/time.Millisecond)
}

func (modelTimeoutError) Unwrap() error { return context.DeadlineExceeded }

type networkRequestError struct {
	message string
	cause   error
}

func (e networkRequestError) Error() string { return e.message }
func (e networkRequestError) Unwrap() error { return e.cause }

func modelRequestFailure(cause error) error {
	if errors.Is(cause, io.ErrUnexpectedEOF) {
		return networkRequestError{message: "network error: HttpRequestTruncated", cause: cause}
	}
	return networkRequestError{message: wire.NetworkErrorMessage(cause), cause: cause}
}

type modelActivity struct {
	mu                 sync.Mutex
	timer              *time.Timer
	deadline           time.Time
	limit, idleTimeout time.Duration
	cancel             context.CancelCauseFunc
}

func newModelActivity(cancel context.CancelCauseFunc, connect, idle time.Duration) *modelActivity {
	a := &modelActivity{limit: connect, idleTimeout: idle, deadline: time.Now().Add(connect), cancel: cancel}
	a.mu.Lock()
	a.timer = time.AfterFunc(connect, a.expire)
	a.mu.Unlock()
	return a
}

func (a *modelActivity) progress() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.deadline.IsZero() {
		a.deadline = time.Now().Add(a.idleTimeout)
		if a.limit != a.idleTimeout {
			a.limit = a.idleTimeout
			a.timer.Reset(a.idleTimeout)
		}
	}
}

func (a *modelActivity) expire() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.deadline.IsZero() {
		return
	}
	// Recheck the deadline here so each arriving chunk need not reset the timer.
	if wait := time.Until(a.deadline); wait > 0 {
		a.timer.Reset(wait)
		return
	}
	a.deadline = time.Time{}
	a.cancel(modelTimeoutError(a.limit))
}

func (a *modelActivity) stop() {
	a.mu.Lock()
	a.deadline = time.Time{}
	a.timer.Stop()
	a.mu.Unlock()
	a.cancel(nil)
}

type modelResponseBody struct {
	io.ReadCloser
	activity *modelActivity
	ctx      context.Context
}

func (b *modelResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.activity.stop()
		if timeout, ok := context.Cause(b.ctx).(modelTimeoutError); ok {
			return n, timeout
		}
	} else if n > 0 {
		b.activity.progress()
	}
	return n, err
}

func (b *modelResponseBody) Close() error {
	b.activity.stop()
	return b.ReadCloser.Close()
}

func modelRetryAfter(header http.Header) time.Duration {
	var milliseconds time.Duration
	for _, value := range header.Values("Retry-After-Ms") {
		if n, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && n > 0 && n < 1e9 {
			milliseconds = time.Duration(math.Ceil(n)) * time.Millisecond
		}
	}
	if milliseconds > 0 {
		return milliseconds
	}
	for _, value := range header.Values("Retry-After") {
		if n, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && n > 0 && n < 1e6 {
			return time.Duration(math.Ceil(n*1000)) * time.Millisecond
		}
	}
	return 0
}

type modelHTTPError struct {
	status                 int
	detail                 string
	overflow               bool
	modelNotFound          bool
	unsupportedOutputLimit bool
}

func (e *modelHTTPError) Error() string {
	if e.status == 0 {
		return e.detail
	}
	return fmt.Sprintf("HTTP %d: %s", e.status, e.detail)
}

func sniffEventStream(body *bufio.Reader) (bool, error) {
	for {
		first, err := body.Peek(1)
		if len(first) == 0 {
			// The caller requested a stream. An empty body has no completion event.
			return true, err
		}
		switch first[0] {
		case ' ', '\t', '\r', '\n':
			_, _ = body.Discard(1)
			continue
		case 0xef:
			bom, err := body.Peek(len("\ufeff"))
			if string(bom) != "\ufeff" {
				return true, err
			}
			_, _ = body.Discard(len(bom))
			continue
		case '{', '[':
			return false, nil
		default:
			// Let the stream parser skip proxy fields and detect a disconnect before output.
			return true, nil
		}
	}
}

func readModelResponse(res *http.Response, kind, provider, key string, subscribed bool, emit wire.Emit) (wire.Response, bool, error) {
	defer func() { res.Body.Close() }()
	if err := wire.DecodeModelHTTPBody(res); err != nil {
		return wire.Response{}, true, fmt.Errorf("network error: %w", err)
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		if p := plugins.Lookup(kind); p != nil && p.Decision {
			data, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
			if err != nil || len(data) > 1<<20 {
				return wire.Response{}, false, errors.New("unreadable decision response")
			}
			answer, err := wire.Decode(kind, bytes.NewReader(data), false, nil)
			return answer, false, err
		}
		var body io.Reader = res.Body
		contentType, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";")
		stream := strings.EqualFold(strings.TrimSpace(contentType), "text/event-stream")
		if !stream && res.Request != nil && res.Request.Header.Get("Accept") == "text/event-stream" {
			// Some providers and proxies omit or mislabel the SSE content type.
			buffered := bufio.NewReader(body)
			var err error
			stream, err = sniffEventStream(buffered)
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return wire.Response{}, true, modelRequestFailure(err)
			}
			body = buffered
		}
		ctx := context.Background()
		if res.Request != nil {
			ctx = res.Request.Context()
		}
		result, err := wire.DecodeContext(ctx, kind, body, stream, emit)
		if err == nil {
			return result, false, nil
		}
		retry := wire.RetryableStreamError(err)
		_, modelNotFound := errors.AsType[wire.ModelNotFoundError](err)
		contextOverflow := overflowMessage(0, err.Error())
		if errors.Is(err, wire.ErrHTTPDecode) || wire.NetworkErrorName(err) != "" {
			err = modelRequestFailure(err)
		}
		if key != "" && strings.Contains(err.Error(), key) {
			err = errors.New(strings.ReplaceAll(err.Error(), key, "[REDACTED]"))
		}
		if contextOverflow || modelNotFound {
			return result, retry, &modelHTTPError{detail: err.Error(), overflow: contextOverflow, modelNotFound: modelNotFound}
		}
		return result, retry, err
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	// As with SSE, a clean close can end the body before its advertised length.
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return wire.Response{}, true, modelRequestFailure(err)
	}
	status := res.StatusCode
	raw := string(b)
	detail, fields := modelErrorMessage(b, raw)
	diagnostic := firstLine(strings.Trim(detail, " \t\r\n"), 400)
	contextOverflow := overflowMessage(status, raw) || overflowMessage(status, diagnostic)
	if key != "" {
		detail = strings.ReplaceAll(detail, key, "[REDACTED]")
	}
	problem := &modelHTTPError{status: status, detail: firstLine(strings.Trim(detail, " \t\r\n"), 400), overflow: contextOverflow}
	if subscribed && kind == "responses" && status == http.StatusBadRequest {
		parameter, explicit := strings.CutPrefix(strings.ToLower(strings.TrimSpace(detail)), "unsupported parameter:")
		unsupportedOutputLimit := fields["code"] == "unsupported_parameter" && fields["param"] == "max_output_tokens"
		problem.unsupportedOutputLimit = unsupportedOutputLimit || explicit && strings.Trim(parameter, " \t\"'.") == "max_output_tokens"
		problem.modelNotFound = fields["code"] == "model_not_found"
	}
	if subscribed && status == http.StatusTooManyRequests && subscriptions[provider].Quota != "" && strings.Contains(raw, subscriptions[provider].Quota) {
		problem.detail += " (your " + SubscriptionLabel(provider) + " plan's usage limit; `ada usage` shows when it resets)"
		return wire.Response{}, false, problem
	}
	switch status {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529:
		return wire.Response{}, true, problem
	default:
		return wire.Response{}, false, problem
	}
}

func modelErrorMessage(body []byte, raw string) (string, wire.Object) {
	var parsed any
	if json.Unmarshal(body, &parsed) != nil {
		return raw, nil
	}
	if entries := wire.Arr(parsed); len(entries) > 0 {
		parsed = entries[0]
	}
	obj := wire.Obj(parsed)
	if problem, ok := obj["error"]; ok {
		if msg, ok := problem.(string); ok {
			return msg, nil
		}
		fields := wire.Obj(problem)
		if msg, ok := fields["message"].(string); ok {
			return msg, fields
		}
		return raw, fields
	} else if msg := wire.Str(obj["message"]); msg != "" {
		return msg, nil
	} else if msg := wire.Str(obj["detail"]); msg != "" {
		return msg, nil
	}
	return raw, nil
}
