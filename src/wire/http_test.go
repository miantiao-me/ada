package wire

import (
	"compress/zlib"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestUserAgent(t *testing.T) {
	for _, tc := range []struct{ version, header, want string }{
		{"1.2.3-rc.1", "", "ada/1.2.3-rc.1"},
		{"1.0", "   ", "ada/1.0"},
		{"invalid version", "", "ada/dev"},
		{"1.0", "test/2.0", "test/2.0"},
	} {
		h := http.Header{}
		h.Set("user-agent", tc.header)
		SetUserAgent(h, tc.version)
		if got := h.Values("User-Agent"); len(got) != 1 || got[0] != tc.want {
			t.Errorf("User-Agent = %q, want %q", got, tc.want)
		}
	}
}

func TestHTTPTransportReturnsStreamHeadersBeforeCompressedBody(t *testing.T) {
	ready := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.UserAgent(); got != "ada/dev" {
			t.Errorf("User-Agent = %q", got)
		}
		if got := r.Header.Get("Accept-Encoding"); got != "gzip, deflate" {
			t.Errorf("Accept-Encoding = %q", got)
		}
		w.Header().Set("Content-Encoding", "deflate")
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		body := zlib.NewWriter(w)
		_, _ = io.WriteString(body, "data: ready\n\n")
		_ = body.Close()
	}))
	defer server.Close()

	client := &http.Client{Transport: HTTPTransport{}, Timeout: 5 * time.Second}
	resp, err := client.Get(server.URL)
	close(ready)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Content-Encoding"); got != "deflate" {
		t.Errorf("Content-Encoding = %q", got)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "data: ready\n\n" {
		t.Errorf("body = %q, err = %v", body, err)
	}
}
