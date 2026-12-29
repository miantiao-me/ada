package wire

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strings"

	"github.com/miantiao-me/ada/plugins"
)

type ProviderRequest struct {
	Request
	API, Provider, BaseURL, RootKey, GatewayTier, ModelPath string
	CacheControl, EffortLevels, Bearer                      bool
}

type HTTPPlan struct {
	Path, KeyHeader, OutputLimit string
	Headers                      map[string]string
	Body                         Object
}

type BadRequest struct {
	Missing, UnsupportedOutputLimit bool
}

// An unrecognized rejection must keep the original HTTP error and never trigger a retry.
func ClassifyBadRequest(api, message, code, param string) BadRequest {
	vm, err := plugins.Lookup(api).New()
	if err != nil {
		return BadRequest{}
	}
	raw, err := vm.Call("badRequest", JSON(Object{"message": message, "code": code, "param": param}))
	var result BadRequest
	if err != nil || json.Unmarshal([]byte(raw), &result) != nil {
		return BadRequest{}
	}
	return result
}

// JS numbers cannot represent arbitrary external identifiers. During protocol
// conversion keep large literals as unique references and restore only those.
var longNumber = regexp.MustCompile("[0-9]{16}")

type exactNumbers []string

func (n *exactNumbers) protect(raw string) string {
	if !longNumber.MatchString(raw) {
		return raw
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	var out strings.Builder
	start := 0
	for {
		token, err := d.Token()
		if err != nil {
			break
		}
		value, ok := token.(json.Number)
		if !ok || !longNumber.MatchString(value.String()) {
			continue
		}
		end := int(d.InputOffset())
		if _, err := value.Int64(); err != nil {
			continue
		}
		ref := "\"ada-number-" + rand.Text() + "\""
		out.WriteString(raw[start : end-len(value)])
		out.WriteString(ref)
		start = end
		*n = append(*n, ref, value.String())
	}
	if start == 0 {
		return raw
	}
	out.WriteString(raw[start:])
	return out.String()
}

func (n exactNumbers) restore(raw string) string {
	if len(n) == 0 {
		return raw
	}
	return strings.NewReplacer(n...).Replace(raw)
}

// Media is opaque to the adapters. Keep large payloads out of the JS heap and
// resolve their per-request references only in the decoded HTTP body.
type mediaRefs map[string]string

func (refs *mediaRefs) detach(b Block) Block {
	data := Str(b.Source["data"])
	if len(data) < 4096 || b.nativeContent() != nil {
		return b
	}
	if *refs == nil {
		*refs = make(mediaRefs)
	}
	key := "ada-media-" + rand.Text()
	(*refs)[key] = data
	b.Source = maps.Clone(b.Source)
	b.Source["data"] = key
	return b
}

func (refs mediaRefs) restore(v any) any {
	switch item := v.(type) {
	case Object:
		for k, child := range item {
			item[k] = refs.restore(child)
		}
	case []any:
		for i, child := range item {
			item[i] = refs.restore(child)
		}
	case string:
		// Some APIs wrap the bytes in a data URL.
		if i := strings.LastIndex(item, "ada-media-"); i >= 0 {
			if data, ok := refs[item[i:]]; ok {
				return item[:i] + data
			}
		}
	}
	return v
}

// Bridge-only fields are omitted when serializing a stored block.
type blockPayload struct {
	blockJSON
	Same bool   `json:"_same,omitempty"`
	Args string `json:"_args,omitempty"`
	*resultPayload
}

type resultPayload struct {
	Text        string  `json:"_text"`
	Media       []Block `json:"_media"`
	Attachments bool    `json:"_attachments"`
}

func (refs *mediaRefs) providerBlock(b Block, same bool) (any, error) {
	raw := b.nativeContent()
	var args string
	var result *resultPayload
	switch b.Type {
	case "tool_use":
		args = EscapedJSON(b.ToolInput())
	case "tool_result":
		text, media := b.ToolResultContent()
		if media == nil {
			media = []Block{}
		}
		for i, part := range media {
			media[i] = refs.detach(part)
		}
		result = &resultPayload{text, media, len(b.Attachments) > 0 || len(Arr(raw["attachments"])) > 0}
		b.Images, b.Attachments, b.Content = nil, nil, nil
	}
	if raw != nil {
		// A hook can return provider-specific fields. Never modify its message.
		fields := maps.Clone(raw)
		fields["_same"], fields["_native"] = same, b.pluginInput != nil
		if args != "" {
			fields["_args"] = args
		}
		if result != nil {
			fields["_text"], fields["_media"], fields["_attachments"] = result.Text, result.Media, result.Attachments
		}
		return fields, nil
	}
	b = refs.detach(b)
	value, err := (blockPayload{blockJSON(b), same, args, result}).value()
	if fields, ok := value.(Object); ok {
		fields["_same"], fields["_native"] = same, false
	}
	return value, err
}

func EncodeProvider(ctx context.Context, r ProviderRequest) (HTTPPlan, error) {
	var plan HTTPPlan
	p := plugins.Protocol(ctx, r.API)
	if p == nil {
		return plan, fmt.Errorf("unknown model protocol: %s", r.API)
	}
	vm, err := p.Encoder(r.Provider)
	if err != nil {
		return plan, err
	}
	if r.ModelAPI == "" {
		r.ModelAPI = p.API
	}
	var refs mediaRefs
	type message struct {
		Role      string   `json:"role"`
		Content   []any    `json:"content"`
		Additions []string `json:"_tool_additions,omitempty"`
	}
	messages := make([]message, 0, len(r.Messages))
	for _, m := range r.Messages {
		same := m.modelMatcher(r.ModelAPI, r.ModelRef)
		blocks := make([]any, 0, len(m.Content))
		for _, b := range m.Content {
			value, err := refs.providerBlock(b, same(b))
			if err != nil {
				return plan, err
			}
			blocks = append(blocks, value)
		}
		messages = append(messages, message{m.Role, blocks, m.ToolAdditions})
	}
	r.Messages = nil
	r.ReplayMessages = nil
	data := struct {
		ProviderRequest
		Messages []message
	}{r, messages}
	var numbers exactNumbers
	raw, err := vm.Run(ctx, "encode", numbers.protect(JSON(data)))
	if err != nil {
		return plan, err
	}
	if err = UnmarshalExact([]byte(numbers.restore(raw)), &plan); err != nil {
		return plan, err
	}
	if len(refs) > 0 {
		refs.restore(plan.Body)
	}
	if !strings.HasPrefix(plan.Path, "/") || plan.Body == nil {
		return plan, fmt.Errorf("invalid request from provider %s", r.API)
	}
	return plan, nil
}
