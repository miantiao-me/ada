package wire

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

type Object = map[string]any

type Block struct {
	Signature       string       `json:"signature,omitempty"`
	ModelSource     *string      `json:"-"`
	Opaque          Object       `json:"-"`
	ItemID          string       `json:"_openai_id,omitempty"`
	GeminiID        string       `json:"_gemini_id,omitempty"`
	GeminiSignature string       `json:"_gemini_sig,omitempty"`
	Type            string       `json:"type"`
	Text            string       `json:"text,omitempty"`
	Citations       []any        `json:"citations,omitempty"`
	Thinking        string       `json:"thinking,omitempty"`
	ReasoningField  string       `json:"_reasoning_field,omitempty"`
	ID              string       `json:"id,omitempty"`
	Name            string       `json:"name,omitempty"`
	Title           string       `json:"title,omitempty"`
	Input           Object       `json:"input,omitempty"`
	ToolID          string       `json:"tool_use_id,omitempty"`
	Content         any          `json:"content,omitempty"`
	Images          []Attachment `json:"images,omitempty"`
	Attachments     []Attachment `json:"attachments,omitempty"`
	IsError         bool         `json:"is_error,omitempty"`
	Source          Object       `json:"source,omitempty"`
	pluginInput     Object
	providerFields  Object
	nonObjectInput  *any
}

type blockJSON Block

type blockWire struct {
	blockJSON
	OpenAIItem   Object          `json:"_openai_item,omitempty"`
	LegacyOpaque json.RawMessage `json:"opaque,omitempty"`
}

func (b Block) MarshalJSON() ([]byte, error) {
	if raw := b.nativeAnthropicContent(); raw != nil {
		return EncodeJSON(raw)
	}
	out := blockWire{blockJSON: blockJSON(b), OpenAIItem: b.Opaque}
	var value any = out
	switch {
	case b.Type == "tool_use" && (len(b.Input) == 0 || b.Name == ""):
		value = struct {
			blockWire
			Name  string `json:"name"`
			Input any    `json:"input"`
		}{out, b.Name, b.ToolInput()}
	// A text or reasoning block can carry only provider metadata. Keep the
	// empty string with the block so a checkpoint has the native shape.
	case b.Type == "text" && b.Text == "":
		value = struct {
			blockWire
			Text string `json:"text"`
		}{blockWire: out}
	case b.Type == "thinking" && b.Thinking == "":
		value = struct {
			blockWire
			Thinking string `json:"thinking"`
		}{blockWire: out}
	}
	encoded, err := EncodeJSON(value)
	if err != nil || len(b.providerFields) == 0 {
		return encoded, err
	}
	fields := maps.Clone(b.providerFields)
	if err := UnmarshalExact(encoded, &fields); err != nil {
		return nil, err
	}
	return EncodeJSON(fields)
}

func (b Block) nativeAnthropicContent() Object {
	if b.pluginInput != nil {
		return b.pluginInput
	}
	if b.Opaque != nil && (anthropicOpaque(b.Type) || b.Opaque["type"] == b.Type) {
		return b.Opaque
	}
	return nil
}

func (b *Block) UnmarshalJSON(data []byte) error {
	var decoded struct {
		blockWire
		Input json.RawMessage `json:"input"`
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
	block.Opaque = decoded.OpenAIItem
	if block.Opaque == nil {
		block.Opaque = UnwrapLegacyOpaque(block.Type, decoded.LegacyOpaque)
	}
	if block.Opaque == nil {
		switch block.Type {
		case "text", "thinking", "tool_use":
			var fields Object
			if err := UnmarshalExact(data, &fields); err != nil {
				return err
			}
			block.retainProviderFields(fields)
		case "", "tool_result", "image", "document", "audio":
		default:
			if err := UnmarshalExact(data, &block.Opaque); err != nil {
				return err
			}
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
			"tool_use_id", "content", "images", "attachments", "is_error", "source", "opaque",
			"_openai_item", "_openai_id", "_gemini_id", "_gemini_sig", "_reasoning_field":
			continue
		}
		if b.providerFields == nil {
			b.providerFields = make(Object)
		}
		b.providerFields[key] = value
	}
}

// UnwrapLegacyOpaque recognizes older Ada wrappers without interpreting native provider metadata.
func UnwrapLegacyOpaque(kind string, data json.RawMessage) Object {
	if len(data) == 0 {
		return nil
	}
	wrapped := ParseExact(data)
	if typ := Str(wrapped["type"]); typ != "" &&
		(typ == kind || kind == "thinking" && typ == "reasoning") {
		return wrapped
	}
	return nil
}

// Preserve a valid JSON value so dispatch and before_tool can handle a non-object argument.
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
	Compaction            bool
	AllowReasoning        bool
	SkipReasoningEffort   bool
	FastTier              string
	ModelRef              string
	ModelAPI              string
	Session               string
	CacheKey              string
	PromptCache           string
	OpenAIChat            bool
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
	CacheRead     int
	CacheWrite    int
	Cost          float64
	Fast          bool              `json:"-"`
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
	if model, legacy := strings.CutPrefix(source, "ada|"); legacy && model == ref {
		// Older sessions recorded just the model. Replay native state only
		// when its saved fields identify the adapter that produced it.
		source = LegacyAssistantAPI(m.Content) + "|" + model
	}
	return func(block Block) bool {
		if block.ModelSource != nil {
			return ref != "" && *block.ModelSource == target
		}
		return ref != "" && source == target
	}
}

// LegacyAssistantAPI identifies the adapter when the saved native fields agree.
func LegacyAssistantAPI(blocks []Block) string {
	var responses, completions, gemini, anthropic bool
	for _, b := range blocks {
		responses = responses || b.ItemID != "" || b.Opaque["type"] == "reasoning"
		completions = completions || b.ReasoningField != ""
		gemini = gemini || b.GeminiID != "" || b.GeminiSignature != "" || (b.Type != "thinking" && b.Signature != "")
		anthropic = anthropic || anthropicOpaque(b.Type)
	}
	var api string
	for _, source := range []struct {
		identified bool
		api        string
	}{
		{responses, "openai-responses"},
		{completions, "openai-completions"},
		{gemini, "google-generative-ai"},
		{anthropic, "anthropic-messages"},
	} {
		if source.identified {
			if api != "" {
				return ""
			}
			api = source.api
		}
	}
	return api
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
	data, _ := EncodeJSON(v)
	return string(data)
}

// EscapedJSON uses the same control escapes for outbound messages and their token estimates.
func EscapedJSON(v any) string {
	return EscapeJSONControls(JSON(v))
}

// NormalizeJSONNumbers matches Oi's number spelling. It copies containers when clone is true.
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
		// Oi keeps integer tokens and numbers outside the finite range.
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

// EscapeJSONControls uses Oi's spelling for control characters in encoded JSON.
func EscapeJSONControls(encoded string) string {
	if !strings.Contains(encoded, `\b`) && !strings.Contains(encoded, `\f`) && !strings.ContainsRune(encoded, '\x7f') {
		return encoded
	}
	return jsonControlEscapes.Replace(encoded)
}

// EncodeJSON returns JSON without HTML escapes or a trailing newline.
func EncodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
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

func documentName(b Block) string {
	return filepath.Base(cmp.Or(b.Title, b.Name, Str(b.Source["name"]), "document.pdf"))
}

func imageURL(b Block) string {
	return "data:" + Str(b.Source["media_type"]) + ";base64," + Str(b.Source["data"])
}

func cleanToolID(id string) string {
	clean := []byte(id)
	for i, c := range clean {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			clean[i] = '_'
		}
	}
	return string(clean)
}

func toolID(id string, limit int) string {
	if id == "" {
		return "call_empty"
	}
	id = cleanToolID(id)
	if len(id) <= limit {
		return id
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return fmt.Sprintf("%s_%08x", id[:limit-9], h.Sum32())
}
