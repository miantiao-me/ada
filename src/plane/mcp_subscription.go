package plane

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

const mcpListen = "subscriptions/listen"
const mcpListenAck = "notifications/subscriptions/acknowledged"

func mcpCatalogNotification(req *jsonrpc.Request) bool {
	if req.IsCall() {
		return false
	}
	switch req.Method {
	case "notifications/tools/list_changed", "notifications/resources/list_changed", "notifications/resources/updated", "notifications/prompts/list_changed":
		return true
	}
	return false
}

func matchesMCPSubscription(req *jsonrpc.Request, id jsonrpc.ID) bool {
	var params struct {
		Meta struct {
			ID json.RawMessage `json:"io.modelcontextprotocol/subscriptionId"`
		} `json:"_meta"`
	}
	expected, ok := id.Raw().(int64)
	if !ok || json.Unmarshal(req.Params, &params) != nil {
		return false
	}
	wireID := string(params.Meta.ID)
	if n, err := strconv.ParseInt(wireID, 10, 64); err == nil {
		return n == expected
	}
	// Ada truncates JSON numbers with a fractional or exponent component.
	if strings.ContainsAny(wireID, ".eE") {
		n, err := strconv.ParseFloat(wireID, 64)
		return err == nil && math.Trunc(n) == float64(expected)
	}
	return false
}
