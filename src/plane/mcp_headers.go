package plane

import (
	"context"
	"encoding/base64"
	"errors"
	"maps"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/net/http/httpguts"
)

type routingHeadersKey struct{}
type routingMismatch struct{ error }

func IsHeaderMismatch(err error) bool {
	rpcErr, ok := errors.AsType[*jsonrpc.Error](err)
	return ok && rpcErr.Code == mcp.CodeHeaderMismatch
}

func CallRoutedTool(ctx context.Context, c *mcp.ClientSession, params *mcp.CallToolParams, schema wire.Object) (*mcp.CallToolResult, error) {
	headers := make(http.Header)
	collectRoutingHeaders(headers, schema, wire.Obj(params.Arguments))
	result, err := c.CallTool(context.WithValue(ctx, routingHeadersKey{}, headers), params)
	if mismatch, ok := errors.AsType[routingMismatch](err); ok {
		err = mismatch.error
	}
	return result, err
}

func routeToolOnce(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		// The kernel refreshes the persisted catalog and owns the retry for this call.
		if method == "tools/call" && ctx.Value(routingHeadersKey{}) != nil && IsHeaderMismatch(err) {
			return result, routingMismatch{err}
		}
		return result, err
	}
}

func applyRoutingHeaders(req *http.Request) {
	headers, ok := req.Context().Value(routingHeadersKey{}).(http.Header)
	if !ok || req.Header.Get("Mcp-Method") != "tools/call" {
		return
	}
	for key := range req.Header {
		if strings.HasPrefix(key, "Mcp-Param-") {
			delete(req.Header, key)
		}
	}
	maps.Copy(req.Header, headers)
}

func collectRoutingHeaders(headers http.Header, schema, args wire.Object) {
	for name, child := range wire.Obj(schema["properties"]) {
		value := args[name]
		if value == nil {
			continue
		}
		property := wire.Obj(child)
		header := wire.Str(property["x-mcp-header"])
		if httpguts.ValidHeaderFieldName(header) {
			if text, ok := routingHeaderText(wire.Str(property["type"]), value); ok {
				headers.Set("Mcp-Param-"+header, encodeRoutingHeader(text))
			}
		}
		if nested := wire.Obj(value); nested != nil {
			collectRoutingHeaders(headers, property, nested)
		}
	}
}

func routingHeaderText(kind string, value any) (string, bool) {
	switch kind {
	case "string":
		text, ok := value.(string)
		return text, ok
	case "boolean":
		flag, ok := value.(bool)
		return strconv.FormatBool(flag), ok
	case "integer":
		const maxSafeInteger = 1<<53 - 1
		if n, ok := wire.Float(value); ok && math.Trunc(n) == n && n >= -maxSafeInteger && n <= maxSafeInteger {
			return strconv.FormatInt(int64(n), 10), true
		}
	}
	return "", false
}

func encodeRoutingHeader(value string) string {
	encode := func() string { return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?=" }
	if strings.Trim(value, " \t") != value || strings.HasPrefix(value, "=?base64?") && strings.HasSuffix(value, "?=") {
		return encode()
	}
	for i := range len(value) {
		if b := value[i]; b != '\t' && (b < 0x20 || b > 0x7e) {
			return encode()
		}
	}
	return value
}
