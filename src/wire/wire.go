package wire

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

type Object = map[string]any

type Block struct {
	ExecutionID    string       `json:"-"`
	Signature      string       `json:"signature,omitempty"`
	ModelSource    *string      `json:"-"`
	Opaque         Object       `json:"-"`
	Type           string       `json:"type"`
	Text           string       `json:"text,omitempty"`
	Citations      []any        `json:"citations,omitempty"`
	Thinking       string       `json:"thinking,omitempty"`
	ID             string       `json:"id,omitempty"`
	Name           string       `json:"name,omitempty"`
	Title          string       `json:"title,omitempty"`
	Input          Object       `json:"input,omitempty"`
	ToolID         string       `json:"tool_use_id,omitempty"`
	Content        string       `json:"content,omitempty"`
	Images         []Attachment `json:"images,omitempty"`
	Attachments    []Attachment `json:"attachments,omitempty"`
	IsError        bool         `json:"is_error,omitempty"`
	Source         Object       `json:"source,omitempty"`
	pluginInput    Object
	providerFields Object
	nonObjectInput *any
}

type blockJSON Block

func (b Block) MarshalJSON() ([]byte, error) {
	if raw := b.nativeContent(); raw != nil {
		return EncodeJSON(raw)
	}
	value, err := (blockPayload{blockJSON: blockJSON(b)}).value()
	if err != nil {
		return nil, err
	}
	return EncodeJSON(value)
}

// Checkpoint and provider payloads share the same rules for required empty fields.
func (out blockPayload) value() (any, error) {
	b := Block(out.blockJSON)
	var value any = out
	switch {
	case b.Type == "tool_use" && (len(b.Input) == 0 || b.Name == ""):
		value = struct {
			blockPayload
			Name  string `json:"name"`
			Input any    `json:"input"`
		}{out, b.Name, b.ToolInput()}
	case b.Type == "text" && b.Text == "":
		value = struct {
			blockPayload
			Text string `json:"text"`
		}{blockPayload: out}
	case b.Type == "thinking" && b.Thinking == "":
		value = struct {
			blockPayload
			Thinking string `json:"thinking"`
		}{blockPayload: out}
	}
	if len(b.providerFields) == 0 {
		return value, nil
	}
	encoded, err := EncodeJSON(value)
	if err != nil {
		return nil, err
	}
	fields := maps.Clone(b.providerFields)
	if err := UnmarshalExact(encoded, &fields); err != nil {
		return nil, err
	}
	return fields, nil
}

func (b Block) nativeContent() Object {
	if b.pluginInput != nil {
		return b.pluginInput
	}
	if b.Opaque != nil && b.Opaque["type"] == b.Type {
		return b.Opaque
	}
	return nil
}

func (b *Block) UnmarshalJSON(data []byte) error {
	var decoded struct {
		blockJSON
		Input   json.RawMessage `json:"input"`
		Content json.RawMessage `json:"content"`
	}
	if err := UnmarshalExact(data, &decoded); err != nil {
		return err
	}
	block := Block(decoded.blockJSON)
	if decoded.Input != nil {
		if block.Type == "tool_use" {
			var value any
			if err := UnmarshalExact(decoded.Input, &value); err != nil {
				return err
			}
			block.SetToolInput(value)
		} else if err := UnmarshalExact(decoded.Input, &block.Input); err != nil {
			return err
		}
	}
	switch block.Type {
	case "text", "thinking", "tool_use":
		var fields Object
		if err := UnmarshalExact(data, &fields); err != nil {
			return err
		}
		block.retainProviderFields(fields)
	case "tool_result":
		if decoded.Content != nil {
			if err := json.Unmarshal(decoded.Content, &block.Content); err != nil {
				return err
			}
		}
	case "", "image", "document", "audio":
	default:
		if err := UnmarshalExact(data, &block.Opaque); err != nil {
			return err
		}
	}

	*b = block
	return nil
}

func (b *Block) retainProviderFields(raw Object) {
	for key, value := range raw {
		switch key {
		// Keep canonical fields in Block so edits to text and tool input take effect.
		case "type", "text", "thinking", "signature", "citations", "id", "name", "input", "title",
			"tool_use_id", "content", "images", "attachments", "is_error", "source", "opaque":
			continue
		}
		if b.providerFields == nil {
			b.providerFields = make(Object)
		}
		b.providerFields[key] = value
	}
}

func (b *Block) SetToolInput(value any) {
	if input, ok := value.(Object); ok {
		b.Input, b.nonObjectInput = argumentObject(input), nil
		return
	}
	b.Input, b.nonObjectInput = nil, &value
}

func (b Block) ToolInput() any {
	if b.Input == nil && b.nonObjectInput != nil {
		return *b.nonObjectInput
	}
	return argumentObject(b.Input)
}

type Message struct {
	Model         string   `json:"-"`
	Source        string   `json:"_src,omitempty"`
	Role          string   `json:"role"`
	Content       []Block  `json:"content"`
	ToolAdditions []string `json:"_tool_additions,omitempty"`
}

type Tool struct {
	Deferred    bool   `json:"deferred,omitempty"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Schema      Object `json:"input_schema"`
}
type Request struct {
	Decision              Object
	Compaction            bool
	AllowReasoning        bool
	FastTier              string
	ModelRef              string
	ModelAPI              string
	Session               string
	CacheKey              string
	PromptCache           string
	InputEstimate         int
	Model, System, Effort string
	MaxTokens             int
	Stream, Fast          bool
	Messages              []Message
	Tools                 []Tool
	// Keep hook fields that provider request builders don't represent.
	ReplayMessages []any
}
type Response struct {
	AddCache      bool              `json:"addCache,omitempty"`
	Answers       map[string]string `json:"answers,omitempty"`
	CacheRead     int
	CacheWrite    int
	Cost          float64
	Fast          bool              `json:"fast,omitempty"`
	RequestBytes  int               `json:"-"`
	Source        string            `json:"-"`
	ID            string            `json:"id,omitempty"`
	Model         string            `json:"model,omitempty"`
	Content       []Block           `json:"content"`
	Stop          string            `json:"stop_reason"`
	InputTokens   int               `json:"tokens_in"`
	OutputTokens  int               `json:"tokens_out"`
	InvalidInputs map[string]string `json:"invalid_inputs,omitempty"`
}

func (m Message) modelMatcher(api, ref string) func(Block) bool {
	target := api + "|" + ref
	source := m.Source
	if source == "" && m.Model == ref {
		source = target
	}
	return func(block Block) bool {
		if block.ModelSource != nil {
			return ref != "" && *block.ModelSource == target
		}
		return ref != "" && source == target
	}
}

func Obj(v any) Object { o, _ := v.(map[string]any); return o }
func Arr(v any) []any  { a, _ := v.([]any); return a }
func Str(v any) string { s, _ := v.(string); return s }
func Float(v any) (float64, bool) {
	if n, ok := v.(json.Number); ok {
		if value, err := n.Float64(); err == nil {
			return value, true
		}
		return 0, false
	}
	n, ok := v.(float64)
	return n, ok
}

func Int(v any) int { return int(IntOr(v, 0)) }

func IntOr(v any, fallback int64) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case json.Number:
		if integer, err := n.Int64(); err == nil {
			return integer
		}
		// An oversized integer stays an integer. Only decimals and exponents use float conversion.
		if !strings.ContainsAny(n.String(), ".eE") {
			return fallback
		}
	}
	n, ok := Float(v)
	if !ok || math.IsInf(n, 0) || math.IsNaN(n) {
		return fallback
	}
	return int64(min(max(n, -9e18), 9e18))
}
func argumentObject(input Object) Object {
	if input == nil {
		return Object{}
	}
	return input
}

func JSON(v any) string {
	var buf strings.Builder
	if writeJSON(&buf, v) != nil {
		return ""
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// EscapedJSON uses the same control escapes for outbound messages and their token estimates.
func EscapedJSON(v any) string {
	return EscapeJSONControls(JSON(v))
}

// NormalizeJSONNumbers matches Ada's number spelling. It copies containers when clone is true.
func NormalizeJSONNumbers(value any, clone bool) any {
	switch value := value.(type) {
	case []any:
		if clone {
			value = slices.Clone(value)
		}
		for i, item := range value {
			value[i] = NormalizeJSONNumbers(item, clone)
		}
		return value
	case map[string]any:
		if clone {
			value = maps.Clone(value)
		}
		for key, item := range value {
			value[key] = NormalizeJSONNumbers(item, clone)
		}
		return value
	case json.Number:
		text := value.String()
		// Ada keeps integer tokens and numbers outside the finite range.
		// Parsed floats are written in decimal notation.
		if text != "-0" && !strings.ContainsAny(text, ".eE") {
			return value
		}
		f, err := value.Float64()
		if err != nil {
			return value
		}
		if f == math.Trunc(f) && math.Abs(f) < 1e15 {
			return json.Number(strconv.FormatInt(int64(f), 10) + ".0")
		}
		return json.Number(strconv.FormatFloat(f, 'f', -1, 64))
	}
	return value
}

var jsonControlEscapes = strings.NewReplacer(`\\`, `\\`, `\b`, `\u0008`, `\f`, `\u000c`, "\x7f", `\u007f`)

// EscapeJSONControls uses Ada's spelling for control characters in encoded JSON.
func EscapeJSONControls(encoded string) string {
	if !strings.Contains(encoded, `\b`) && !strings.Contains(encoded, `\f`) && !strings.ContainsRune(encoded, '\x7f') {
		return encoded
	}
	return jsonControlEscapes.Replace(encoded)
}

// EncodeJSON returns JSON without HTML escapes or a trailing newline.
func EncodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeJSON(&buf, v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func Parse(s string) Object {
	var out Object
	if json.Unmarshal([]byte(s), &out) != nil || out == nil {
		return Object{}
	}
	return out
}

// ParseExact reads JSON without rounding numbers in tool arguments or provider data.
func ParseExact(data []byte) Object {
	var out Object
	if UnmarshalExact(data, &out) != nil || out == nil {
		return Object{}
	}
	return out
}

// ReadObjectFields visits fields in source order, including repeated names.
// The raw bytes are valid until the next callback. Non-objects have no fields.
func ReadObjectFields(data []byte, readField func(string, json.RawMessage) error) error {
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte{'{'}) {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	if _, err := decoder.Token(); err != nil {
		return err
	}
	var value json.RawMessage
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		if err := readField(key.(string), value); err != nil {
			return err
		}
	}
	_, err := decoder.Token()
	return err
}

// UnmarshalExact keeps number literals when decoding into interface values.
func UnmarshalExact(data []byte, dest any) error {
	decoder := NewExactDecoder(bytes.NewReader(data))
	if err := decoder.Decode(dest); err != nil {
		return err
	}
	if len(bytes.Trim(data[decoder.InputOffset():], " \r\n\t")) != 0 {
		return json.Unmarshal(data, dest)
	}
	return nil
}

// NewExactDecoder keeps JSON number literals until the caller needs a numeric Go type.
func NewExactDecoder(reader io.Reader) *json.Decoder {
	decoder := json.NewDecoder(reader)
	decoder.UseNumber()
	return decoder
}

// ValidJSONDocument checks JSON text, including Unicode escapes and unique object keys.
func ValidJSONDocument(data []byte) bool {
	if !ValidJSONText(data) {
		return false
	}
	decoder := NewExactDecoder(bytes.NewReader(data))
	return readJSONValue(decoder)
}

// ValidJSONText checks JSON syntax and Unicode encoding.
func ValidJSONText(data []byte) bool {
	return utf8.Valid(data) && json.Valid(data) && pairedJSONSurrogates(data)
}

func readJSONValue(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delimiter, composite := token.(json.Delim)
	if !composite {
		return true
	}
	var names map[string]struct{}
	if delimiter == '{' {
		names = map[string]struct{}{}
	}
	for decoder.More() {
		if names != nil {
			key, err := decoder.Token()
			if err != nil {
				return false
			}
			name := key.(string)
			if _, exists := names[name]; exists {
				return false
			}
			names[name] = struct{}{}
		}
		if !readJSONValue(decoder) {
			return false
		}
	}
	_, err = decoder.Token()
	return err == nil
}

// The standard decoder replaces a lone UTF-16 surrogate with U+FFFD.
func pairedJSONSurrogates(data []byte) bool {
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		i++
		if data[i] != 'u' {
			continue
		}
		unit, _ := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		i += 4
		switch {
		case unit >= 0xd800 && unit <= 0xdbff:
			if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
				return false
			}
			low, _ := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
			if low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		case unit >= 0xdc00 && unit <= 0xdfff:
			return false
		}
	}
	return true
}
