package cli

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	ada "github.com/miantiao-me/ada/src"
	"github.com/miantiao-me/ada/src/wire"
)

// One authenticated endpoint owns one ACP connection. POST and SSE share its
// session set, so a disconnected subscriber never owns the work it started.
type acpHTTP struct {
	token   string
	in      *io.PipeWriter
	mu      sync.Mutex
	pending map[string][]byte
	replies map[string]chan []byte
	events  []frame
	bytes   int
	cursor  uint64
	changed chan struct{}
}

type frame struct {
	id   uint64
	data []byte
}

const defaultServeAddress = "127.0.0.1:2323"

func serveAddress(args []string) (string, error) {
	const usage = "usage: ada serve [port|loopback:port] (default " + defaultServeAddress + ")"
	addr := defaultServeAddress
	if len(args) > 1 {
		return "", errors.New(usage)
	}
	if len(args) == 1 {
		addr = args[0]
		if !strings.Contains(addr, ":") {
			addr = net.JoinHostPort("127.0.0.1", addr)
		}
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return "", errors.New(usage)
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return "", errors.New(usage)
	}
	return addr, nil
}

func serveACP(ctx context.Context, k *ada.Kernel, addr string, stderr io.Writer, token string) error {
	if len(token) < 16 || strings.TrimSpace(token) != token {
		return errors.New("set ADA_SERVE_TOKEN to a secret of at least 16 characters")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	input, w := io.Pipe()
	h := &acpHTTP{token: token, pending: map[string][]byte{}, in: w, replies: map[string]chan []byte{}, changed: make(chan struct{})}
	c, stop := context.WithCancel(ctx)
	defer stop()
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, BaseContext: func(net.Listener) context.Context { return c }}
	done := make(chan error, 1)
	go func() { err := k.RPC(c, input, h); input.Close(); done <- err; stop() }()
	go func() { <-c.Done(); w.Close(); srv.Close() }()
	fmt.Fprintf(stderr, "ACP http://%s/acp · SSE /events\n", ln.Addr())
	err = srv.Serve(ln)
	stop()
	rpcErr := <-done
	if !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return rpcErr
}

func (h *acpHTTP) Write(p []byte) (int, error) {
	data := []byte(strings.TrimSpace(string(p)))
	var msg struct {
		ID     json.RawMessage
		Method string
		Params struct{ RequestID json.RawMessage }
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return 0, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if msg.Method == "" {
		if ch := h.replies[string(msg.ID)]; ch != nil {
			delete(h.replies, string(msg.ID))
			select {
			case ch <- data:
			default:
			}
		}
		return len(p), nil
	}
	if len(msg.ID) > 0 {
		h.pending[string(msg.ID)] = data
	}
	if msg.Method == "$/cancel_request" {
		delete(h.pending, string(msg.Params.RequestID))
	}
	h.cursor++
	h.events = append(h.events, frame{h.cursor, data})
	h.bytes += len(data)
	for len(h.events) > 1 && (len(h.events) > 2048 || h.bytes > 8<<20) {
		h.bytes -= len(h.events[0].data)
		h.events[0] = frame{}
		h.events = h.events[1:]
	}
	close(h.changed)
	h.changed = make(chan struct{})
	return len(p), nil
}

func (h *acpHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == "GET" && r.URL.Path == "/events":
		h.stream(w, r)
	case r.Method == "POST" && r.URL.Path == "/acp":
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
		if err != nil {
			http.Error(w, "invalid body", http.StatusRequestEntityTooLarge)
			return
		}
		var msg map[string]json.RawMessage
		if json.Unmarshal(body, &msg) != nil || msg == nil || !wire.ValidJSONDocument(body) {
			http.Error(w, "expected an ACP message", http.StatusBadRequest)
			return
		}
		id := msg["id"]
		if id != nil {
			// Compare string IDs by value, without rounding numeric IDs through float64.
			var value any
			if wire.UnmarshalExact(id, &value) != nil {
				http.Error(w, "invalid id", http.StatusBadRequest)
				return
			}
			switch value.(type) {
			case string, json.Number:
				id, _ = json.Marshal(value)
			default:
				http.Error(w, "invalid id", http.StatusBadRequest)
				return
			}
		}
		key := string(id)
		var reply chan []byte
		if raw, ok := msg["method"]; ok {
			var method string
			if json.Unmarshal(raw, &method) != nil || method == "" || msg["result"] != nil || msg["error"] != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			if (method == "session/cancel" || method == "$/cancel_request") && id != nil {
				http.Error(w, "cancel is an ACP notification", http.StatusBadRequest)
				return
			}
			if id != nil {
				h.mu.Lock()
				if h.replies[key] != nil {
					h.mu.Unlock()
					http.Error(w, "request id in use", http.StatusConflict)
					return
				}
				reply = make(chan []byte, 1)
				h.replies[key] = reply
				h.mu.Unlock()
			}
		} else {
			if id == nil || (msg["result"] == nil) == (msg["error"] == nil) {
				http.Error(w, "expected an ACP reply", http.StatusBadRequest)
				return
			}
			// Only the first client to answer a pending request can claim it.
			h.mu.Lock()
			_, pending := h.pending[key]
			delete(h.pending, key)
			h.mu.Unlock()
			if !pending {
				http.Error(w, "no pending ACP request", http.StatusConflict)
				return
			}
		}
		// ACP reads one JSON object per line, even when a client posts formatted JSON.
		var line bytes.Buffer
		line.Grow(len(body) + 1)
		if err := json.Compact(&line, body); err != nil {
			http.Error(w, "invalid ACP message", http.StatusBadRequest)
			return
		}
		line.WriteByte('\n')
		if _, err = h.in.Write(line.Bytes()); err != nil {
			http.Error(w, "ACP closed", http.StatusServiceUnavailable)
			return
		}
		if reply == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case p := <-reply:
			w.Header().Set("Content-Type", "application/json")
			w.Write(p)
		}
	default:
		http.NotFound(w, r)
	}
}

func (h *acpHTTP) stream(w http.ResponseWriter, r *http.Request) {
	cursor := uint64(0)
	raw := r.Header.Get("Last-Event-ID")
	if raw != "" {
		var err error
		cursor, err = strconv.ParseUint(raw, 10, 64)
		if err != nil {
			http.Error(w, "invalid event id", http.StatusBadRequest)
			return
		}
	}
	h.mu.Lock()
	var pending [][]byte
	if raw == "" {
		for _, p := range h.pending {
			pending = append(pending, p)
		}
		cursor = h.cursor
	}
	if cursor > h.cursor || len(h.events) > 0 && cursor < h.events[0].id-1 {
		h.mu.Unlock()
		http.Error(w, "reopen the ACP session", http.StatusConflict)
		return
	}
	h.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	for _, data := range pending {
		rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return
		}
	}
	if rc.Flush() != nil {
		return
	}
	for {
		h.mu.Lock()
		changed := h.changed
		if len(h.events) > 0 && cursor < h.events[0].id-1 {
			h.mu.Unlock()
			return
		}
		if cursor < h.cursor {
			e := h.events[len(h.events)-int(h.cursor-cursor)]
			h.mu.Unlock()
			rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
			if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.id, e.data); err != nil || rc.Flush() != nil {
				return
			}
			cursor = e.id
			continue
		}
		h.mu.Unlock()
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		}
	}
}
