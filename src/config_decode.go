package ada

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

func (c *Config) decodeDocument(data []byte, trusted bool, ruleBase string) error {
	fields := configObject(data)
	if fields == nil {
		return errors.New("config must be an object")
	}
	if raw := fields["permissions"]; raw != nil {
		if err := c.Permissions.decodeConfig(raw, ruleBase); err != nil {
			return err
		}
	}
	if raw := fields["hooks"]; raw != nil {
		if err := json.Unmarshal(raw, &c.Hooks); err != nil {
			return err
		}
	}
	if raw := fields["plugins"]; raw != nil {
		if err := c.decodePlugins(raw, trusted); err != nil {
			return err
		}
	}
	if raw := fields["skills"]; raw != nil {
		if err := c.Skills.decodeConfig(raw); err != nil {
			return err
		}
	}
	if raw := fields["web_fetch"]; raw != nil {
		if err := c.WebFetch.decodeConfig(raw, trusted); err != nil {
			return err
		}
	}
	if raw := fields["web_search"]; raw != nil {
		if err := c.WebSearch.decodeConfig(raw); err != nil {
			return err
		}
	}
	if model := configString(fields["model"]); model != "" {
		c.Model = model
		c.Routes.Main = ""
	}
	if trusted {
		if raw := fields["max_retries"]; raw != nil {
			var n int
			if string(raw) == "null" || json.Unmarshal(raw, &n) != nil || n < 0 || n >= maxModelAttempts {
				return errors.New("max_retries must be between 0 and 7")
			}
			c.MaxRetries = &n
		}
		if raw := fields["model_routes"]; raw != nil {
			if err := json.Unmarshal(raw, &c.Routes); err != nil {
				return fmt.Errorf("model_routes: %w", err)
			}
			for i, ref := range c.Routes.Fallback {
				if strings.TrimSpace(ref) == "" {
					return fmt.Errorf("model_routes.fallback[%d] needs a model ID", i)
				}
			}
			if c.Routes.Main != "" {
				c.Model = c.Routes.Main
			}
		}
		if raw := fields["task"]; raw != nil {
			if err := json.Unmarshal(raw, &c.Task); err != nil {
				return fmt.Errorf("task: %w", err)
			}
		}
		if raw := fields["cache_reads"]; raw != nil {
			if err := json.Unmarshal(raw, &c.CacheReads); err != nil {
				return err
			}
		}
	}
	if fields["provider"] != nil {
		return errors.New("use model with a provider/model ID instead of provider")
	}
	if raw := fields["providers"]; raw != nil {
		if err := c.decodeProviders(raw, trusted); err != nil {
			return err
		}
	}
	c.Effort = cmp.Or(configString(fields["effort"]), c.Effort)
	if raw := fields["fast"]; raw != nil {
		if string(raw) != "true" && string(raw) != "false" {
			return errors.New("fast must be true or false")
		}
		c.Fast = new(string(raw) == "true")
	}
	switch value := configString(fields["prompt_cache"]); value {
	case "":
	case "5m", "1h", "off":
		c.PromptCache = value
	default:
		return fmt.Errorf("prompt_cache must be 5m, 1h or off (got %q)", value)
	}
	c.MaxTokens = configLimit(fields["max_tokens"], c.MaxTokens, math.MaxUint32)
	c.MaxSteps = configLimit(fields["max_steps"], c.MaxSteps, math.MaxUint32)
	c.CompactThreshold = configLimit(fields["compact_threshold"], c.CompactThreshold, math.MaxInt64)
	c.BashTimeout = configLimit(fields["bash_timeout_ms"], c.BashTimeout, math.MaxUint32)
	c.MCPDiscoveryTimeout = configLimit(fields["mcp_discovery_timeout_ms"], c.MCPDiscoveryTimeout, math.MaxUint32)
	c.MCPToolTimeout = configLimit(fields["mcp_tool_timeout_ms"], c.MCPToolTimeout, math.MaxUint32)
	c.HostToolTimeout = configLimit(fields["host_tool_timeout_ms"], c.HostToolTimeout, math.MaxUint32)
	c.CodemodeMemory = configLimit(fields["codemode_mem_mb"], c.CodemodeMemory, math.MaxUint32)
	c.CodemodeTimeout = configLimit(fields["codemode_timeout_ms"], c.CodemodeTimeout, math.MaxUint32)
	c.PluginMemory = configLimit(fields["plugin_mem_mb"], c.PluginMemory, math.MaxUint32)
	c.SubagentParallel = configLimit(fields["subagent_max_parallel"], c.SubagentParallel, math.MaxUint32)
	c.SubagentDepth = configLimit(fields["subagent_max_depth"], c.SubagentDepth, math.MaxUint8)
	if raw := fields["network"]; raw != nil {
		c.Network = string(raw) == "true"
	}
	if raw := fields["budget_usd"]; raw != nil {
		var err error
		if !strings.ContainsAny(string(raw), ".eE") {
			var n int64
			n, err = strconv.ParseInt(string(raw), 10, 64)
			c.BudgetUSD = float64(n)
		} else {
			c.BudgetUSD, err = strconv.ParseFloat(string(raw), 64)
		}
		if err != nil {
			return errors.New("budget_usd must be a number")
		}
	}
	switch raw := fields["subagents"]; {
	case raw == nil:
	case string(raw) == "true", string(raw) == "false":
		c.Subagents = string(raw) == "true"
	case configString(raw) == "explicit":
		c.Subagents = "explicit"
	default:
		return errors.New("subagents must be true, false or \"explicit\"")
	}
	if raw := fields["auto_update"]; raw != nil {
		c.AutoUpdate = string(raw) == "true"
	}
	switch raw := fields["titles"]; configKind(raw) {
	case 0:
	case 't', 'f':
		if model, ok := c.Titles.(string); ok {
			c.titleModel = model
		}
		c.Titles = string(raw) == "true"
	case '"':
		c.Titles = configString(raw)
	default:
		return errors.New("titles must be true, false or a \"provider/model\"")
	}
	if value := configString(fields["permission_mode"]); value != "" {
		mode := ParsePermissionMode(value)
		if mode == "" {
			return fmt.Errorf("unknown permission_mode %q", value)
		}
		c.PermissionMode = mode
	}
	if raw := fields["auto_mode"]; raw != nil && trusted {
		if err := c.AutoReview.decodeConfig(raw); err != nil {
			return err
		}
	}
	if value := configString(fields["sandbox"]); value != "" {
		mode := ParseSandboxMode(value)
		if mode == "" {
			return fmt.Errorf("unknown sandbox mode %q", value)
		}
		c.Sandbox = mode
	}
	if trusted {
		for _, raw := range configArray(fields["workspaces"]) {
			if path := configString(raw); path != "" {
				c.WriteRoots = append(c.WriteRoots, path)
			}
		}
	}
	for _, raw := range configArray(fields["write_roots"]) {
		if configKind(raw) == '"' {
			c.WriteRoots = append(c.WriteRoots, configString(raw))
		}
	}
	return nil
}

func configKind(raw json.RawMessage) byte {
	if len(raw) == 0 {
		return 0
	}
	return raw[0]
}

// ValidJSONDocument checks JSON text, including Unicode escapes and unique object keys.
func ValidJSONDocument(data []byte) bool {
	return wire.ValidJSONDocument(data)
}

func configObject(data []byte) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil
	}
	return fields
}

func configString(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

func configArray(raw json.RawMessage) []json.RawMessage {
	var list []json.RawMessage
	_ = json.Unmarshal(raw, &list)
	return list
}

func configStrings(items []json.RawMessage) []string {
	if len(items) == 0 {
		return nil
	}
	values := make([]string, 0, len(items))
	for _, raw := range items {
		if configKind(raw) == '"' {
			values = append(values, configString(raw))
		}
	}
	return values
}

func configInt(raw json.RawMessage, fallback int64) int64 {
	return wire.IntOr(json.Number(raw), fallback)
}

func configFloat(raw json.RawMessage) float64 {
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		return 0
	}
	return f
}

func configLimit[T int | int64](raw json.RawMessage, fallback T, upper int64) T {
	n := configInt(raw, 0)
	if n > 0 && n <= upper && int64(T(n)) == n {
		return T(n)
	}
	return fallback
}
