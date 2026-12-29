package cli

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	ada "github.com/miantiao-me/ada/src"
	"golang.org/x/term"
)

// OSC 7501 is write-only here. A feature query would feed a reply to readline.
// Only send fixed status labels, never prompt text, model output or tool arguments.
type programStatus struct{ out io.Writer }

func terminalStatus(activity io.Writer) programStatus {
	if f, ok := activity.(*os.File); ok && term.IsTerminal(int(f.Fd())) && os.Getenv("TERM") != "dumb" {
		return programStatus{f}
	}
	return programStatus{}
}

func (s programStatus) report(state string) {
	if s.out != nil {
		fmt.Fprintf(s.out, "\x1b]7501;state=%s:app=ada\x1b\\", state)
	}
}

func (s programStatus) blocked(kind string) {
	s.report("blocked:kind=" + kind)
}

func (s programStatus) finish(r ada.Result, err error) {
	switch {
	case r.Stop == "cancelled" || errors.Is(err, context.Canceled):
		s.report("idle")
	case err != nil || r.IsError || r.Stop == "error":
		s.report("error")
	case r.Stop == "waiting":
		s.report("blocked")
	default:
		s.report("done")
	}
}

// OSC 7577 records belong to the interactive process, not to a single turn.
type programResume struct {
	out   io.Writer
	token string

	mu      sync.Mutex
	payload string
}

func takeResumeToken() string {
	token := os.Getenv("OSC7577_TOKEN")
	_ = os.Unsetenv("OSC7577_TOKEN")
	if len(token) < 22 || len(token) > 64 {
		return ""
	}
	for _, c := range token {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return ""
		}
	}
	return token
}

func resumeSequence(pid int, now int64, payload, token string) string {
	body := fmt.Sprintf("pid=%d:time=%d:%s", pid, now, payload)
	mac := sha256.Sum256([]byte(body + ":" + token))
	return fmt.Sprintf("\x1b]7577;%s:mac=%x\x1b\\", body, mac)
}

func (r *programResume) sequence(payload string) string {
	return resumeSequence(os.Getpid(), time.Now().Unix(), payload, r.token)
}

func (r *programResume) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.payload != "" {
		io.WriteString(r.out, r.sequence("clear=1"))
		r.payload = ""
	}
}

func (r *programResume) session(opt options, cwd, id, mode string) {
	if r.out == nil || r.token == "" || opt.noSave {
		return
	}
	args := sessionResumeArgs(opt.db, id)
	if len(args) == 0 || !filepath.IsAbs(cwd) || !validResumeArg(cwd) {
		r.clear()
		return
	}
	// Keep a plain launch matchable by Rex's -s rule when ask is the default.
	start := opt.mode
	if start == "" && opt.defaults != nil {
		start = opt.defaults.PermissionMode
	}
	switch {
	case mode == "read-only" || start == "read-only":
		args = append(args, "--mode", "read-only")
	case opt.mode == "ask" || mode == "ask" && (start == "auto" || start == "yolo"):
		args = append(args, "--mode", "ask")
	}
	if opt.sandbox == "on" || opt.sandbox == "require" {
		args = append(args, "--sandbox", opt.sandbox)
	}
	if opt.noNet {
		args = append(args, "--no-net")
	}
	if opt.noPlugins {
		args = append(args, "--no-plugins")
	}
	// Only numeric CLI limits belong in the terminal's restore command.
	for _, limit := range [...]struct {
		flag string
		n    int
	}{
		{"--max-steps", opt.task.MaxSteps},
		{"--max-tools", opt.task.MaxTools},
		{"--token-budget", opt.task.MaxTokens},
		{"--timeout-ms", opt.task.TimeoutMS},
	} {
		if limit.n > 0 {
			args = append(args, limit.flag, strconv.Itoa(limit.n))
		}
	}
	if opt.task.BudgetUSD > 0 {
		args = append(args, "--budget-usd", strconv.FormatFloat(opt.task.BudgetUSD, 'f', -1, 64))
	}
	encode := base64.StdEncoding.EncodeToString
	for i, arg := range args {
		args[i] = encode([]byte(arg))
	}
	payload := "argv=" + strings.Join(args, ",") + ":cwd=" + encode([]byte(cwd))
	seq := r.sequence(payload)
	if len(seq) > 2048 {
		r.clear()
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	io.WriteString(r.out, seq)
	r.payload = payload
}
