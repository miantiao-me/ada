package plane

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpCallStreamKey struct{}

func mcpCallStreamErrors(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method == mcpListen || strings.HasPrefix(method, "notifications/") {
			return next(ctx, method, req)
		}
		var ended atomic.Pointer[string]
		result, err := next(context.WithValue(ctx, mcpCallStreamKey{}, &ended), method, req)
		if message := ended.Load(); message != nil && err != nil && ctx.Err() == nil {
			return result, mcpOperationError{message: *message, cause: err}
		}
		return result, err
	}
}

func adaptMCPEventStream(req *http.Request, resp *http.Response, notifications mcpNotifications) *http.Response {
	scan := bufio.NewScanner(resp.Body)
	scan.Buffer(make([]byte, 32<<10), mcp.DefaultMaxLineLength)
	stream := &mcpEventStream{ReadCloser: resp.Body, scan: scan, ctx: req.Context(), notifications: notifications}
	if ended, ok := req.Context().Value(mcpCallStreamKey{}).(*atomic.Pointer[string]); ok {
		if id := mcpPostCallID(req); id.IsValid() {
			stream.callID, stream.ended = id, ended
		}
	} else if req.Header.Get("Mcp-Method") == mcpListen {
		stream.callID = mcpPostCallID(req)
		stream.subscription = stream.callID.IsValid()
	}
	resp.Body = stream
	resp.ContentLength = -1
	return resp
}

func mcpPostCallID(req *http.Request) jsonrpc.ID {
	if req.Method != http.MethodPost || req.GetBody == nil {
		return jsonrpc.ID{}
	}
	body, err := req.GetBody()
	if err != nil {
		return jsonrpc.ID{}
	}
	defer body.Close()
	var envelope struct {
		ID     any    `json:"id"`
		Method string `json:"method"`
	}
	decoder := json.NewDecoder(body)
	decoder.UseNumber()
	if decoder.Decode(&envelope) != nil || envelope.Method == "" {
		return jsonrpc.ID{}
	}
	id, _ := jsonrpc.MakeID(envelope.ID)
	return id
}

type mcpEventStream struct {
	io.ReadCloser
	scan          *bufio.Scanner
	buf           bytes.Buffer
	ctx           context.Context
	notifications mcpNotifications
	callID        jsonrpc.ID
	ended         *atomic.Pointer[string]
	subscription  bool
	finished      bool
}

func (r *mcpEventStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for r.buf.Len() == 0 {
		if r.finished {
			return 0, io.EOF
		}
		event, err := r.nextEvent()
		if err != nil {
			r.finished = true
			if r.ended == nil {
				return 0, err
			}
			if r.ctx.Err() == nil {
				message := "the event stream ended without a response"
				if err != io.EOF {
					message = wire.NetworkErrorMessage(err)
				}
				r.ended.Store(&message)
			}
			return 0, io.EOF
		}
		if r.callID.IsValid() {
			// Ada consumes one POST stream per RPC. Keep the SSE transport
			// event IDs off this stream so the SDK does not resume it with GET.
			r.writeCallEvent(event.data)
		} else {
			r.writeServerEvent(event)
		}
	}
	return r.buf.Read(p)
}

type mcpEvent struct {
	name   string
	data   []byte
	fields string
}

func (r *mcpEventStream) nextEvent() (mcpEvent, error) {
	var event mcpEvent
	var data, fields strings.Builder
	scanned := false
	for r.scan.Scan() {
		scanned = true
		line := r.scan.Text()
		if line == "" {
			break
		}
		name, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		if name == "data" {
			data.WriteString(value)
			data.WriteByte('\n')
		} else if !r.callID.IsValid() {
			if name == "event" {
				event.name = value
			}
			fields.WriteString(line)
			fields.WriteByte('\n')
		}
		if data.Len()+fields.Len() > mcp.DefaultMaxLineLength {
			return event, errors.New("MCP event exceeds the maximum event size")
		}
	}
	if err := r.scan.Err(); err != nil && (r.ended == nil || !errors.Is(err, io.ErrUnexpectedEOF)) {
		return event, err
	}
	if !scanned {
		return event, io.EOF
	}
	event.data = []byte(strings.TrimSuffix(data.String(), "\n"))
	event.fields = fields.String()
	return event, nil
}

func (r *mcpEventStream) writeCallEvent(data []byte) {
	if len(data) == 0 || r.ctx.Err() != nil {
		return
	}
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		if r.subscription {
			return
		}
		var batch []json.RawMessage
		if json.Unmarshal(data, &batch) == nil {
			for _, raw := range batch {
				r.writeCallMessage(raw)
				if r.finished {
					break
				}
			}
		}
		return
	}
	r.writeCallMessage(data)
}

func (r *mcpEventStream) writeCallMessage(raw []byte) {
	msg, err := jsonrpc.DecodeMessage(raw)
	if err != nil {
		return
	}
	if response, ok := msg.(*jsonrpc.Response); ok {
		if response.ID != r.callID {
			return
		}
		r.finished = true
	}
	if req, ok := msg.(*jsonrpc.Request); ok && r.subscription && mcpCatalogNotification(req) && !matchesMCPSubscription(req, r.callID) {
		return
	}
	adaptMCPMessage(msg, r.notifications)
	if data, err := jsonrpc.EncodeMessage(msg); err == nil {
		r.buf.WriteString("data: ")
		r.buf.Write(data)
		r.buf.WriteString("\n\n")
	}
}

func (r *mcpEventStream) writeServerEvent(event mcpEvent) {
	r.buf.WriteString(event.fields)
	if len(event.data) > 0 {
		if (event.name == "" || event.name == "message") && r.ctx.Err() == nil {
			if msg, err := jsonrpc.DecodeMessage(event.data); err == nil {
				adaptMCPMessage(msg, r.notifications)
				if encoded, err := jsonrpc.EncodeMessage(msg); err == nil {
					event.data = encoded
				}
				if _, response := msg.(*jsonrpc.Response); response {
					// The SDK drains the body after taking its RPC response.
					r.notifications = mcpNotifications{}
				}
			} else {
				r.notifications = mcpNotifications{}
			}
		}
		for _, line := range strings.Split(string(event.data), "\n") {
			fmt.Fprintf(&r.buf, "data: %s\n", line)
		}
	}
	r.buf.WriteByte('\n')
}
