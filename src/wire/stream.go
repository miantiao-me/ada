package wire

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

type Emit func(kind, text string)

var errIncompleteResponseStream = errors.New("stream ended before the response completed")

type retryableStreamError struct{ error }

func (e retryableStreamError) Unwrap() error { return e.error }

// ModelNotFoundError reports an explicit model rejection before any output.
type ModelNotFoundError struct{ error }

// RetryableStreamError reports whether the stream failed before producing output
// and the failure can be retried.
func RetryableStreamError(err error) bool {
	var retryable retryableStreamError
	return errors.As(err, &retryable)
}

func Decode(api string, reader io.Reader, stream bool, emit Emit) (Response, error) {
	d := decoder{blocks: map[int]*decodedBlock{}, emit: emit}
	if stream {
		if emit != nil {
			d.batchDeltas = true
			reader = eventStreamReader{Reader: reader, decoder: &d}
			defer d.flushDeltas()
		}
		if err := d.decodeStream(api, reader); err != nil {
			return d.result, err
		}
	} else {
		var frame json.RawMessage
		if err := json.NewDecoder(reader).Decode(&frame); err != nil {
			if api == "responses" && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
				return Response{}, d.streamError(errIncompleteResponseStream, true)
			}
			return Response{}, err
		}
		if !ValidJSONDocument(frame) {
			return Response{}, errors.New("invalid provider JSON")
		}
		var o Object
		if err := UnmarshalExact(frame, &o); err != nil {
			return Response{}, err
		}
		if err := d.handle(api, o, false); err != nil {
			return Response{}, d.providerError(err)
		}
	}
	if api == "gemini" {
		if err := d.finishGemini(); err != nil {
			return d.result, err
		}
	}
	keys := make([]int, 0, len(d.blocks))
	for i := range d.blocks {
		keys = append(keys, i)
	}
	sort.Ints(keys)
	d.result.Content = make([]Block, 0, len(keys))
	inferStop := api != "anthropic" || !stream
	for _, i := range keys {
		b := d.blocks[i]
		if b.Type == "tool_use" {
			if inferStop && (d.result.Stop == "" || d.result.Stop == "end_turn") {
				d.result.Stop = "tool_use"
			}
			if api == "completions" {
				if b.Name == "" {
					continue
				}
				if b.ID == "" {
					b.ID = fmt.Sprintf("call_%d", i)
				}
			}
			raw := b.arguments.String()
			if strings.Trim(raw, " \t\r\n") != "" {
				b.Input = parseToolArguments(raw)
				if b.Input == nil {
					if b.ID == "" {
						b.ID = fmt.Sprintf("call_%d", i)
					}
					d.invalidToolInput(b.ID, raw)
				}
			}
			b.Input = argumentObject(b.Input)
		}
		d.result.Content = append(d.result.Content, b.Block)
	}
	if api == "responses" && d.result.Stop == "" && d.responseStatus == "incomplete" {
		switch d.responseReason {
		case "max_output_tokens":
			d.result.Stop = "max_tokens"
		case "content_filter":
			d.result.Stop = "refusal"
		}
	}
	if inferStop && d.result.Stop == "" {
		d.result.Stop = "end_turn"
	}
	return d.result, nil
}

func (d *decoder) decodeStream(api string, reader io.Reader) error {
	body := bufio.NewReaderSize(reader, 64*1024)
	var frame, event, partialLine []byte
	var providerErr error
	hasData := false
	flush := func() {
		data, label := frame, event
		frame, event = frame[:0], event[:0]
		hasData = false
		if len(data) == 0 {
			return
		}
		if api == "completions" && bytes.Equal(bytes.Trim(data, " \t\r\n"), []byte("[DONE]")) {
			d.done = true
			return
		}
		var obj Object
		if !ValidJSONDocument(data) || UnmarshalExact(data, &obj) != nil || obj == nil {
			// Gateways can send heartbeat data between valid model events.
			return
		}
		if api == "responses" && Str(obj["type"]) == "" && len(label) != 0 {
			obj["type"] = string(label)
		}
		if err := d.handle(api, obj, true); err != nil {
			providerErr = err
		}
	}

	firstLine := true
	for {
		line, err := body.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			partialLine = append(partialLine, line...)
			continue
		}
		if len(partialLine) != 0 {
			line = append(partialLine, line...)
			partialLine = line[:0]
		}
		if err == nil {
			line = bytes.TrimRight(line, "\r\n")
		}
		if firstLine {
			line = bytes.TrimPrefix(line, []byte("\ufeff"))
			firstLine = false
		}
		if len(line) != 0 {
			field, value, _ := bytes.Cut(line, []byte(":"))
			switch string(field) {
			case "data":
				if hasData {
					frame = append(frame, '\n')
				}
				frame = append(frame, bytes.TrimPrefix(value, []byte(" "))...)
				hasData = true
			case "event":
				event = append(event[:0], bytes.TrimPrefix(value, []byte(" "))...)
			}
		} else if err == nil {
			flush()
		}
		if err != nil {
			// A terminal event still completes the turn when the gateway closes
			// the connection before satisfying the HTTP body framing.
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return d.streamError(err, true)
			}
			break
		}
	}
	flush()
	if providerErr != nil {
		return d.providerError(providerErr)
	}
	if !d.done {
		return d.streamError(errIncompleteResponseStream, true)
	}
	return nil
}

type eventStreamReader struct {
	io.Reader
	decoder *decoder
}

func (r eventStreamReader) Read(p []byte) (int, error) {
	// Deliver the events from the previous body read before waiting on the provider.
	r.decoder.flushDeltas()
	return r.Reader.Read(p[:min(len(p), 16*1024)])
}

func parseToolArguments(raw string) Object {
	data := []byte(raw)
	var parsed any
	if !ValidJSONDocument(data) || UnmarshalExact(data, &parsed) != nil {
		return nil
	}
	if encoded, ok := parsed.(string); ok {
		data = []byte(encoded)
		var inner Object
		if ValidJSONDocument(data) && UnmarshalExact(data, &inner) == nil {
			return inner
		}
		return nil
	}
	return Obj(parsed)
}

type decodedBlock struct {
	Block
	text, thinking, arguments strings.Builder
}

type decoder struct {
	blocks              map[int]*decodedBlock
	responseItems       map[int]*responseItem
	responseStatus      string
	responseReason      string
	modelNotFound       bool
	result              Response
	emit                Emit
	batchDeltas         bool
	deltaKind           string
	deltas              strings.Builder
	done                bool
	gotOutput           bool
	retryableFailure    bool
	nextCompletionsCall int
	geminiCalls         int
	geminiFinishReason  string
	anthropicBlocks     map[int]*anthropicBlock
	anthropicMaxIndex   int
}

func (d *decoder) invalidToolInput(id, raw string) {
	if d.result.InvalidInputs == nil {
		d.result.InvalidInputs = map[string]string{}
	}
	d.result.InvalidInputs[id] = raw
}

func (d *decoder) streamError(err error, retryable bool) error {
	if !d.gotOutput && retryable {
		return retryableStreamError{err}
	}
	return err
}

func (d *decoder) providerError(err error) error {
	if d.modelNotFound && !d.gotOutput {
		return ModelNotFoundError{err}
	}
	return d.streamError(err, d.retryableFailure)
}

func (d *decoder) block(i int, t string) *decodedBlock {
	if d.blocks[i] == nil {
		d.blocks[i] = &decodedBlock{Block: Block{Type: t}}
	}
	return d.blocks[i]
}

func (d *decoder) text(i int, kind, text string) {
	if text == "" {
		return
	}
	d.gotOutput = true
	b := d.block(i, kind)
	if kind == "thinking" {
		b.thinking.WriteString(text)
		b.Thinking = b.thinking.String()
	} else {
		b.text.WriteString(text)
		b.Text = b.text.String()
	}
	d.emitDelta(kind, text)
}

func (d *decoder) emitDelta(kind, text string) {
	if d.emit == nil || text == "" {
		return
	}
	if !d.batchDeltas {
		d.emit(kind, text)
		return
	}
	if d.deltaKind != kind {
		d.flushDeltas()
		d.deltaKind = kind
	}
	d.deltas.WriteString(text)
	if d.deltas.Len() >= 1024 {
		d.flushDeltas()
	}
}

func (d *decoder) flushDeltas() {
	if d.deltas.Len() == 0 {
		return
	}
	d.emit(d.deltaKind, d.deltas.String())
	d.deltas.Reset()
}

func (d *decoder) toolStart() {
	d.gotOutput = true
	d.flushDeltas()
}

func (d *decoder) tool(i int, id, name, arg string, input Object) {
	b := d.block(i, "tool_use")
	b.ID = cmp.Or(b.ID, id)
	b.Name = cmp.Or(b.Name, name)
	if input != nil {
		b.Input = input
	}
	b.arguments.WriteString(arg)
}

func (d *decoder) model(id string) {
	if d.result.Model == "" {
		d.result.Model = id
	}
}

func (d *decoder) handle(api string, o Object, stream bool) error {
	typ := Str(o["type"])
	// These streams identify errors by event type. An error field alone
	// is a diagnostic only when decoding a standalone JSON response.
	if api == "anthropic" && (stream || typ == "error") {
		return d.handleAnthropic(o, stream)
	}
	if api == "responses" && (stream || typ == "error" || typ == "response.failed" || o["status"] == "failed") {
		return d.handleResponses(o, stream)
	}
	if v, present := o["error"]; v != nil || present && api == "gemini" {
		e := Obj(v)
		msg := Str(e["message"])
		switch api {
		case "responses":
			d.modelNotFound = e["code"] == "model_not_found"
		case "completions":
			return fmt.Errorf("provider error: %s", cmp.Or(msg, JSON(v)))
		case "gemini":
			status, ok := e["status"].(string)
			if !ok {
				status = "error"
			}
			return fmt.Errorf("%s: %s", status, msg)
		}
		if msg != "" {
			return errors.New(msg)
		}
		return fmt.Errorf("provider error: %s", JSON(v))
	}
	d.model(Str(o["model"]))
	switch api {
	case "anthropic":
		return d.handleAnthropic(o, stream)
	case "completions":
		d.handleCompletions(o, stream)
	case "responses":
		return d.handleResponses(o, stream)
	case "gemini":
		d.handleGemini(o)
	default:
		return fmt.Errorf("unknown wire API: %s", api)
	}
	return nil
}
