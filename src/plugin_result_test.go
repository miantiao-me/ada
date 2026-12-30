package ada

import (
	"encoding/json"
	"testing"
)

func TestPluginToolJSONResultPreservesInvalidUnicode(t *testing.T) {
	for _, raw := range []string{
		"\"\xff\"",
		"{\"content\":\"\xff\",\"is_error\":true}",
		`{"content":"ok","extra":{"\uD800":1},"is_error":true}`,
		`{"content":"\uD800\u0041","is_error":true}`,
	} {
		if got := jsResult(json.RawMessage(raw)); got.Content != raw || got.IsError {
			t.Errorf("raw %q decoded to %q with error flag %t", raw, got.Content, got.IsError)
		}
	}
	raw := `{"content":"first","content":["\ud83c\udf55",9007199254740993],"is_error":true}`
	if got := jsResult(json.RawMessage(raw)); got.Content != `["🍕",9007199254740993]` || !got.IsError {
		t.Errorf("valid duplicate keys and escaped Unicode returned %+v", got)
	}
}
