package plane

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestPluginModelRequestKeepsTokenLimits(t *testing.T) {
	for _, tt := range []struct {
		tokens    string
		reasoning bool
		want      int
	}{
		{"100000000000000000000", true, 16384},
		{"9223372036854775808", false, 4096},
		{"9223372036854775807", true, 1 << 20},
		{"1e+40", true, 1 << 20},
		{"-1", true, 1},
		{"4096.9", true, 4096},
	} {
		t.Run(tt.tokens, func(t *testing.T) {
			input := wire.Object{"prompt": "Check the entry.", "max_tokens": json.Number(tt.tokens)}
			request, err := PluginModelRequest(input, tt.reasoning)
			if err != nil {
				t.Fatal(err)
			}
			if request.MaxTokens != tt.want {
				t.Errorf("max_tokens = %d, want %d", request.MaxTokens, tt.want)
			}
		})
	}
}

func TestPluginModelRequestKeepsAnthropicContentBlocks(t *testing.T) {
	const prefix = `"type":"text","text":"shared prefix","cache_control":{"type":"ephemeral","ttl":"1h"}`
	const document = `{"type":"document","source":{"type":"text","media_type":"text/plain","data":"fixture text"},"context":"cite this","citations":{"enabled":true}}`
	const result = `"content":[{"type":"text","text":"before"},` + document + `,{"type":"text","text":"after"}]`

	var input wire.Object
	if err := json.Unmarshal([]byte(`{"messages":[
		{"role":"user","content":[{`+prefix+`,"_fixture":"private"},`+document+`]},
		{"role":"assistant","content":[{"type":"tool_use","id":"call.fixture","name":"read_fixture","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"call.fixture","is_error":false,`+result+`}]}
	]}`), &input); err != nil {
		t.Fatal(err)
	}
	request, err := PluginModelRequest(input, true)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := wire.EncodeProvider(t.Context(), wire.ProviderRequest{API: "anthropic", Request: request})
	if err != nil {
		t.Fatal(err)
	}
	messages := plan.Body["messages"]
	var got, want []wire.Object
	if err := json.Unmarshal([]byte(wire.JSON(messages)), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`[
		{"role":"user","content":[{`+prefix+`},`+document+`]},
		{"role":"assistant","content":[{"type":"tool_use","id":"call_fixture","name":"read_fixture","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_fixture","is_error":false,`+result+`}]}
	]`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("messages = %s\nwant       %s", wire.JSON(got), wire.JSON(want))
	}
}
