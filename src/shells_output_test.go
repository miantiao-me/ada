package ada

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/miantiao-me/ada/src/wire"
)

func (k *Kernel) waitForShellOutput(ctx context.Context, s Scope, id string) ToolResult {
	k.mu.Lock()
	job := k.jobs[id]
	k.mu.Unlock()
	select {
	case <-ctx.Done():
		return failure(ctx.Err())
	case <-job.done:
		return k.background(ctx, s, "process.poll", wire.Object{"id": id})
	}
}

func TestBackgroundOutputRejectsFilterBeforeConsuming(t *testing.T) {
	job := &shellJob{owner: "session", status: "running"}
	job.buf.Write([]byte("first\nsecond\n"))
	job.buf.dropped = 42
	k := &Kernel{jobs: map[string]*shellJob{"sh_1": job}}
	s := Scope{Session: Session{ID: job.owner}}
	poll := func(filter string) ToolResult {
		return k.background(t.Context(), s, "process.poll", wire.Object{"id": "sh_1", "filter": filter})
	}
	if got := poll("["); !got.IsError || !strings.Contains(got.Content, "invalid filter") {
		t.Fatalf("invalid filter: %+v", got)
	}
	job.buf.Write([]byte("third\n"))
	if got := poll("first|third"); got.IsError || got.Content != "[42 earlier bytes were dropped (buffer full)]\nfirst\nthird\n[sh_1 is running]" {
		t.Fatalf("retry: %+v", got)
	}
	if got := poll(""); got.IsError || got.Content != "[no new output]\n[sh_1 is running]" {
		t.Fatalf("after successful poll: %+v", got)
	}
}

func TestBackgroundOutputFiltersOnlyActualLines(t *testing.T) {
	job := &shellJob{owner: "session", status: "running"}
	k := &Kernel{jobs: map[string]*shellJob{"sh_1": job}}
	s := Scope{Session: Session{ID: job.owner}}
	for _, tc := range []struct{ text, want string }{
		{"", "[no new output]\n"},
		{"first\n", "[no new output]\n"},
		{"first\n\nlast", "\n"},
	} {
		job.buf.Write([]byte(tc.text))
		got := k.background(t.Context(), s, "process.poll", wire.Object{"id": "sh_1", "filter": "^$"})
		if got.IsError || got.Content != tc.want+"[sh_1 is running]" {
			t.Errorf("filtering %q: %q", tc.text, got.Content)
		}
	}
}

func TestBackgroundOutputCancellationKeepsUnreadBytes(t *testing.T) {
	job := &shellJob{owner: "session", status: "exited", done: make(chan struct{})}
	close(job.done)
	job.buf.Write([]byte("partial"))
	job.buf.dropped = 7
	k := &Kernel{jobs: map[string]*shellJob{"sh_1": job}}
	s := Scope{Session: Session{ID: job.owner}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got := k.background(ctx, s, "process.poll", wire.Object{"id": "sh_1", "filter": "partial"})
	if !got.IsError || !strings.Contains(got.Content, context.Canceled.Error()) {
		t.Errorf("canceled poll: %+v", got)
	}
	got = k.background(t.Context(), s, "process.poll", wire.Object{"id": "sh_1"})
	if got.IsError || got.Content != "[7 earlier bytes were dropped (buffer full)]\npartial\n[sh_1 exited with code 0]" {
		t.Fatalf("retry: %+v", got)
	}
}

func TestBackgroundOutputKeepsWritesDuringPoll(t *testing.T) {
	const limit = 4 << 20
	for _, size := range []int{5, limit - 1, limit + 1} {
		var buf tailBuffer
		buf.Write([]byte("previous"))
		buf.dropped = 9
		through := buf.dropped + len(buf.data)
		// Filtering a snapshot may overlap a write that evicts part or all of it.
		more := strings.Repeat("x", size)
		buf.Write([]byte(more))
		if err := buf.consume(t.Context(), through); err != nil {
			t.Fatal(err)
		}
		dropped := max(0, size-limit)
		if buf.dropped != dropped || string(buf.data) != more[dropped:] {
			t.Errorf("appended %d bytes: dropped %d, retained %d", size, buf.dropped, len(buf.data))
		}
	}
}

func TestShellOutputOverflowKeepsWholeRunes(t *testing.T) {
	const half = 2 << 20
	output := strings.Repeat("好", half+1)
	var capture shellCapture
	capture.Write([]byte(output))
	kept := half / len("好") * len("好")
	marker := fmt.Sprintf("\n[… %d bytes of output not kept …]\n", len(output)-2*kept)
	if text := capture.String(); !utf8.ValidString(text) || text != output[:kept]+marker+output[len(output)-kept:] {
		t.Errorf("foreground output: valid UTF-8=%t, bytes=%d", utf8.ValidString(text), len(text))
	}
	job := &shellJob{owner: "session", status: "running"}
	job.buf.Write([]byte(output))
	k := &Kernel{jobs: map[string]*shellJob{"sh_1": job}}
	s := Scope{Session: Session{ID: job.owner}}
	got := k.background(t.Context(), s, "process.poll", wire.Object{"id": "sh_1"})
	dropped := len(output) - (4<<20)/len("好")*len("好")
	prefix := fmt.Sprintf("[%d earlier bytes were dropped (buffer full)]\n", dropped)
	if got.IsError || !utf8.ValidString(got.Content) || got.Content != prefix+output[dropped:]+"\n[sh_1 is running]" {
		t.Errorf("background output: %.72q", got.Content)
	}
}

func TestShellTimeoutRetainsPartialOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	t.Setenv("ADA_SHELL", "/bin/sh")
	k, _ := mockKernel(t, "", func(c *Config) { c.Sandbox = "off" })
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	s := Scope{Session: session, Config: k.Config, state: &scopeState{tools: map[string]wire.Tool{}}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const command = `printf start; printf err >&2; (sleep 2; printf late) & exit 0`
	for _, background := range []bool{true, false} {
		got := k.bash(ctx, s, command, nil, 500, background)
		if background {
			if got.IsError {
				t.Fatal(got.Content)
			}
			got = k.waitForShellOutput(ctx, s, "sh_1")
		}
		if !got.IsError || !strings.HasPrefix(got.Content, "starterr\n") || !strings.Contains(got.Content, "timed out") || strings.Contains(got.Content, "late") {
			t.Errorf("background=%t: %+v", background, got)
		}
	}
}

func TestBackgroundOutputSavesFullResult(t *testing.T) {
	k, _ := mockKernel(t, `{"tool":"bash_output","input":{"id":"sh_1"}}
{"text":"done"}`)
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	chunk := strings.Repeat("background log line\n", 2000)
	output := chunk + "middle of log\n" + chunk
	job := &shellJob{owner: session.ID, status: "exited", done: make(chan struct{}), cancel: func() {}}
	job.buf.Write([]byte(output))
	close(job.done)
	k.jobs["sh_1"] = job
	var preview Update
	_, err = k.Prompt(t.Context(), session.ID, Prompt{Text: "Read the job output", Mode: "yolo", Emit: func(u Update) {
		if u.Kind == "tool_result" {
			preview = u
		}
	}})
	if err != nil || preview.IsError || len(preview.Text) > toolPreviewBytes || strings.Contains(preview.Text, "middle of log") || !strings.Contains(preview.Text, "sh_1 exited with code 0") {
		t.Fatalf("preview: %q, %v", preview.Text, err)
	}
	path := filepath.Join(k.Config.env.dataDir(), "tool-output", session.ID, preview.ToolID+".txt")
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(preview.Text, path) || string(data) != output+"[sh_1 exited with code 0]" {
		t.Fatalf("saved output: %d bytes, middle present: %t, error: %v", len(data), strings.Contains(string(data), "middle of log"), err)
	}
}
