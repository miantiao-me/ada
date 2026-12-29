package plane

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpStdio struct {
	command       *exec.Cmd
	notifications mcpNotifications
	closed        *atomic.Bool
	stopStartup   func() bool
}

func startMCPStdio(command func() (*exec.Cmd, error), notifications mcpNotifications) (mcpStdio, error) {
	if command == nil {
		return mcpStdio{}, errors.New("missing MCP transport")
	}
	cmd, err := command()
	if err != nil {
		return mcpStdio{}, err
	}
	return mcpStdio{command: cmd, notifications: notifications, closed: new(atomic.Bool)}, nil
}

func (t *mcpStdio) Connect(ctx context.Context) (mcp.Connection, error) {
	stdout, err := t.command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stdin, err := t.command.StdinPipe()
	if err != nil {
		_ = stdout.Close()
		return nil, err
	}
	if err := t.command.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	// Before the handshake completes this process has no other borrowers.
	process, closed := t.command.Process, t.closed
	abort := func() {
		closed.Store(true)
		_ = process.Kill()
		_ = stdin.Close()
	}
	t.stopStartup = context.AfterFunc(ctx, abort)
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 32<<10), mcp.DefaultMaxLineLength+1)
	input := &mcpProcessInput{WriteCloser: stdin, command: t.command}
	transport := &mcp.IOTransport{Reader: io.NopCloser(&mcpFrameReader{scanner: scanner}), Writer: input}
	conn, err := transport.Connect(ctx)
	if err != nil {
		_ = input.Close()
		return nil, err
	}
	return &mcpStdioConnection{
		Connection: conn, notifications: t.notifications, closed: closed,
		writing: make(chan struct{}, 1), abort: abort,
	}, nil
}

// The SDK stops its stream decoder on malformed JSON. Discard ordinary
// stdout log lines before forwarding JSON-RPC frames to that decoder.
type mcpFrameReader struct {
	scanner *bufio.Scanner
	pending []byte
}

func (r *mcpFrameReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.pending) == 0 {
		if !r.scanner.Scan() {
			if err := r.scanner.Err(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		line := bytes.TrimSpace(r.scanner.Bytes())
		if isMCPFrame(line) {
			r.pending = append(line, '\n')
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func isMCPFrame(line []byte) bool {
	if len(line) == 0 {
		return false
	}
	switch line[0] {
	case '{':
		var frame struct {
			Version string `json:"jsonrpc"`
		}
		return json.Unmarshal(line, &frame) == nil && frame.Version == "2.0"
	case '[':
		return json.Valid(line)
	default:
		return false
	}
}

type mcpProcessInput struct {
	io.WriteCloser
	command *exec.Cmd
}

func (p *mcpProcessInput) Close() error {
	stdinErr := p.WriteCloser.Close()
	exited := make(chan error, 1)
	go func() { exited <- p.command.Wait() }()
	wait := func() (error, bool) {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case err := <-exited:
			return errors.Join(stdinErr, err), true
		case <-timer.C:
			return nil, false
		}
	}
	if err, ok := wait(); ok {
		return err
	}
	process := p.command.Process
	if err := process.Signal(syscall.SIGTERM); err == nil {
		if err, ok := wait(); ok {
			return err
		}
	}
	if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return errors.Join(stdinErr, err)
	}
	if err, ok := wait(); ok {
		return err
	}
	return errors.Join(stdinErr, errors.New("unresponsive MCP subprocess"))
}

type mcpStdioConnection struct {
	mcp.Connection
	notifications         mcpNotifications
	closed                *atomic.Bool
	writing               chan struct{}
	abort                 func()
	requestedSubscription atomic.Pointer[jsonrpc.ID]
	subscriptionID        jsonrpc.ID
}

func (c *mcpStdioConnection) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		msg, err := c.Connection.Read(ctx)
		if err != nil {
			if ctx.Err() == nil {
				c.closed.Store(true)
			}
			return msg, err
		}
		if req, ok := msg.(*jsonrpc.Request); ok && !c.acceptNotification(req) {
			continue
		}
		adaptMCPMessage(msg, c.notifications)
		return msg, nil
	}
}

func (c *mcpStdioConnection) acceptNotification(req *jsonrpc.Request) bool {
	if req.Method == mcpListenAck && !req.IsCall() {
		id := c.requestedSubscription.Load()
		if id == nil || !matchesMCPSubscription(req, *id) {
			return false
		}
		c.subscriptionID = *id
	}
	return !c.subscriptionID.IsValid() || !mcpCatalogNotification(req) || matchesMCPSubscription(req, c.subscriptionID)
}

func (c *mcpStdioConnection) Write(ctx context.Context, msg jsonrpc.Message) error {
	// A queued writer can time out without interrupting the active writer.
	select {
	case c.writing <- struct{}{}:
		defer func() { <-c.writing }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed.Load() {
		return mcp.ErrConnectionClosed
	}
	if req, ok := msg.(*jsonrpc.Request); ok && req.Method == mcpListen && req.IsCall() {
		// Record the ID before writing so an immediate acknowledgement can match.
		id := req.ID
		c.requestedSubscription.Store(&id)
	}
	// The SDK cannot cancel a blocked pipe write or resume a partial frame.
	stop := context.AfterFunc(ctx, c.abort)
	err := c.Connection.Write(ctx, msg)
	if !stop() {
		c.closed.Store(true)
		return ctx.Err()
	}
	if err != nil && ctx.Err() == nil {
		c.closed.Store(true)
	}
	return err
}

func (c *mcpStdioConnection) Close() error {
	c.closed.Store(true)
	return c.Connection.Close()
}

func isMCPStdioClosed(err error) bool {
	return errors.Is(err, mcp.ErrConnectionClosed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE)
}
