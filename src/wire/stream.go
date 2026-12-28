package wire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/miantiao-me/ada/plugins"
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
	return DecodeContext(context.Background(), api, reader, stream, emit)
}
func DecodeContext(ctx context.Context, api string, reader io.Reader, stream bool, emit Emit) (Response, error) {
	p := plugins.Protocol(ctx, api)
	vm, err := p.New()
	if err != nil {
		return Response{}, err
	}
	d := decoder{vm: vm, emit: emit}
	mode := "json"
	if stream {
		mode = "stream"
		if emit != nil {
			d.batchDeltas = true
			reader = eventStreamReader{Reader: reader, decoder: &d}
			defer d.flushDeltas()
		}
		err = d.decodeStream(p, reader)
	} else {
		var frame json.RawMessage
		err = json.NewDecoder(reader).Decode(&frame)
		if err != nil {
			if p.RequireComplete && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
				return Response{}, retryableStreamError{errIncompleteResponseStream}
			}
			return Response{}, err
		}
		if !ValidJSONDocument(frame) || len(frame) == 0 || frame[0] != '{' {
			return Response{}, errors.New("invalid provider JSON")
		}
		err = d.frame(mode, string(frame))
	}
	var state struct {
		Result Response
		Args   []struct {
			Index int
			Raw   string
		}
		Done, Started bool
		Failure       *struct {
			Message        string
			Retry, Missing bool
		}
	}
	raw, finishErr := vm.Call("finish", mode)
	if finishErr != nil {
		return Response{}, finishErr
	}
	if e := UnmarshalExact([]byte(d.numbers.restore(raw)), &state); e != nil {
		return Response{}, e
	}
	r := state.Result
	if r.AddCache {
		r.InputTokens += r.CacheRead + r.CacheWrite
	}
	if err != nil {
		r.Content = nil
		return r, streamError(err, !state.Started)
	}
	if f := state.Failure; f != nil {
		r.Content = nil
		problem := errors.New(f.Message)
		if f.Message == errIncompleteResponseStream.Error() {
			problem = errIncompleteResponseStream
		}
		if f.Missing && !state.Started {
			return r, ModelNotFoundError{problem}
		}
		return r, streamError(problem, !state.Started && f.Retry)
	}
	if stream && !state.Done {
		r.Content = nil
		return r, streamError(errIncompleteResponseStream, !state.Started)
	}
	for _, arg := range state.Args {
		if arg.Index < 0 || arg.Index >= len(r.Content) {
			return Response{}, errors.New("invalid tool argument index")
		}
		b := &r.Content[arg.Index]
		if strings.Trim(arg.Raw, " \t\r\n") == "" {
			continue
		}
		input := parseToolArguments(arg.Raw)
		if input == nil {
			if r.InvalidInputs == nil {
				r.InvalidInputs = map[string]string{}
			}
			r.InvalidInputs[b.ID] = arg.Raw
		}
		if b.Opaque != nil {
			b.Opaque["input"] = argumentObject(input)
		} else {
			b.Input = argumentObject(input)
		}
	}
	return r, nil
}

func (d *decoder) frame(op, raw string) error {
	data, err := d.vm.Call(op, d.numbers.protect(raw))
	if err != nil {
		return err
	}
	if d.emit == nil || data == "[]" {
		return nil
	}
	var deltas [][2]string
	if err = json.Unmarshal([]byte(data), &deltas); err != nil {
		return err
	}
	for _, delta := range deltas {
		if delta[0] == "tool" {
			d.flushDeltas()
		} else {
			d.emitDelta(delta[0], delta[1])
		}
	}
	return nil
}

func (d *decoder) decodeStream(p *plugins.Provider, reader io.Reader) error {
	body := bufio.NewReaderSize(reader, 64*1024)
	var frame, event, partialLine []byte
	var providerErr error
	hasData := false
	flush := func() {
		data, label := bytes.Trim(frame, " \t\r\n"), event
		frame, event = frame[:0], event[:0]
		hasData = false
		if len(data) == 0 || providerErr != nil {
			return
		}
		if p.End != "" && string(data) == p.End {
			providerErr = d.frame("done", "{}")
			return
		}
		if data[0] == '{' && ValidJSONDocument(data) {
			providerErr = d.frame("sse:"+string(label), string(data))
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
				return err
			}
			break
		}
	}
	flush()
	return providerErr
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

type decoder struct {
	vm          *plugins.Instance
	numbers     exactNumbers
	emit        Emit
	batchDeltas bool
	deltaKind   string
	deltas      strings.Builder
}

func streamError(err error, retryable bool) error {
	if retryable {
		return retryableStreamError{err}
	}
	return err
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
