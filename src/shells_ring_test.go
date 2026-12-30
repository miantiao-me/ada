package ada

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestBackgroundOutputRingWrapsDuringPoll(t *testing.T) {
	const limit = 4 << 20
	var buf tailBuffer
	write := func(data []byte) {
		t.Helper()
		if n, err := buf.Write(data); err != nil || n != len(data) {
			t.Fatalf("write %d bytes = %d, %v", len(data), n, err)
		}
	}
	write(bytes.Repeat([]byte("a"), limit-2))
	write([]byte("wrapped"))
	write([]byte(" again"))
	write(nil)
	if got := buf.snapshot(); len(got) != limit || buf.dropped != 11 || !bytes.HasSuffix(got, []byte("awrapped again")) {
		t.Fatalf("wrapped buffer = %d bytes, %d dropped", len(got), buf.dropped)
	}
	through := buf.dropped + len(buf.data)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := buf.consume(ctx, through); !errors.Is(err, context.Canceled) || buf.dropped != 11 || len(buf.data) != limit {
		t.Fatalf("canceled poll = %d bytes, %d dropped, %v", len(buf.data), buf.dropped, err)
	}
	// The next write wraps twice before filtering of the old snapshot finishes.
	write(bytes.Repeat([]byte("b"), limit+3))
	write([]byte("last"))
	if err := buf.consume(t.Context(), through); err != nil {
		t.Fatal(err)
	}
	if got := buf.snapshot(); len(got) != limit || buf.dropped != 7 || !bytes.HasSuffix(got, []byte("blast")) {
		t.Fatalf("after poll = %d bytes, %d dropped", len(got), buf.dropped)
	}
	through = buf.dropped + len(buf.data)
	write([]byte("next"))
	if err := buf.consume(t.Context(), through); err != nil || buf.dropped != 0 || string(buf.snapshot()) != "next" {
		t.Fatalf("new output = %d bytes, %d dropped, %v", len(buf.data), buf.dropped, err)
	}
}

func TestBackgroundOutputRingRetainsUnreadJob(t *testing.T) {
	const limit = 4 << 20
	job := &shellJob{owner: "s", status: "exited", done: make(chan struct{})}
	close(job.done)
	job.buf.Write(bytes.Repeat([]byte("x"), limit))
	job.buf.Write([]byte("\nmatch\n"))
	k := &Kernel{jobs: map[string]*shellJob{"sh_1": job}}
	k.pruneShells()
	var status strings.Builder
	if err := k.ShellStatus(job.owner, "", &status); err != nil || !strings.Contains(status.String(), "4194304 bytes unread") {
		t.Fatalf("status = %q, %v", status.String(), err)
	}
	in := wire.Object{"id": "sh_1", "filter": "^match$"}
	if got := k.background(t.Context(), Scope{Session: Session{ID: "other"}}, "process.poll", in); !got.IsError {
		t.Fatal("another session could read this job")
	}
	got := k.background(t.Context(), Scope{Session: Session{ID: job.owner}}, "process.poll", in)
	if got.IsError || got.Content != "[7 earlier bytes were dropped (buffer full)]\nmatch\n[sh_1 exited with code 0]" {
		t.Fatalf("poll = %d bytes, error = %v", len(got.Content), got.IsError)
	}
	k.pruneShells()
	if len(k.jobs) != 0 || job.buf.data != nil || job.buf.ring != nil {
		t.Fatal("consumed job retained its output")
	}
}
