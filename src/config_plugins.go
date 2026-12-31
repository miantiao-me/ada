package ada

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

type PluginConfig struct {
	Enabled *bool                   `json:"enabled"`
	Options map[string]any          `json:"options"`
	Net     []string                `json:"net"`
	Secrets map[string]PluginSecret `json:"secrets"`
	name    string
}

type PluginSecret struct{ Env, Keychain, Prefix string }

func (v *PluginSecret) UnmarshalJSON(data []byte) error {
	fields := configObject(data)
	ref := PluginSecret{
		Env:      configString(fields["env"]),
		Keychain: configString(fields["keychain"]),
		Prefix:   configString(fields["prefix"]),
	}
	if (ref.Env == "") == (ref.Keychain == "") {
		return errors.New("plaintext secrets are not allowed; use an env or keychain reference")
	}
	*v = ref
	return nil
}

func (c *Config) decodePlugins(data json.RawMessage, trusted bool) error {
	var entries orderedObject[json.RawMessage]
	if err := json.Unmarshal(data, &entries); err != nil || entries.values == nil {
		return errors.New("plugins must be an object keyed by plugin name")
	}
	c.Plugins = make(map[string]PluginConfig, len(entries.order))
	for _, name := range entries.order {
		fields := configObject(entries.values[name])
		if fields == nil {
			return fmt.Errorf("plugins.%s must be an object", name)
		}
		var plugin PluginConfig
		switch enabled := string(fields["enabled"]); enabled {
		case "":
		case "true", "false":
			plugin.Enabled = new(enabled == "true")
		default:
			return fmt.Errorf("plugins.%s.enabled must be true or false", name)
		}
		if raw := fields["options"]; raw != nil {
			if err := wire.UnmarshalExact(raw, &plugin.Options); err != nil || plugin.Options == nil {
				return fmt.Errorf("plugins.%s.options must be an object", name)
			}
			normalizePluginOptionNumbers(plugin.Options)
		}
		if raw := fields["secrets"]; raw != nil {
			var secrets orderedObject[json.RawMessage]
			if err := json.Unmarshal(raw, &secrets); err != nil || secrets.values == nil {
				return fmt.Errorf("plugins.%s.secrets must be an object", name)
			}
			if trusted && len(secrets.order) != 0 {
				plugin.Secrets = make(map[string]PluginSecret, len(secrets.order))
			}
			for _, key := range secrets.order {
				var ref PluginSecret
				if err := json.Unmarshal(secrets.values[key], &ref); err != nil {
					return fmt.Errorf("plugins.%s.secrets.%s must be {\"env\": \"VAR\"} or {\"keychain\": \"name\"} (stored with ada secret set); plaintext secrets are not allowed", name, key)
				}
				for _, ch := range key {
					if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("_.-", ch)) {
						return fmt.Errorf("plugins.%s.secrets: invalid name %q (use [A-Za-z0-9_.-])", name, key)
					}
				}
				if trusted {
					plugin.Secrets[key] = ref
				}
			}
		}
		if raw := fields["net"]; raw != nil {
			if configKind(raw) != '[' {
				return fmt.Errorf("plugins.%s.net must be a list of hosts", name)
			}
			for _, host := range configArray(raw) {
				if configKind(host) != '"' {
					return fmt.Errorf("plugins.%s.net must be a list of hosts", name)
				}
				if trusted {
					plugin.Net = append(plugin.Net, configString(host))
				}
			}
		}
		c.Plugins[name] = plugin
	}
	return nil
}

func normalizePluginOptionNumbers(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			v[key] = normalizePluginOptionNumbers(child)
		}
	case []any:
		for index, child := range v {
			v[index] = normalizePluginOptionNumbers(child)
		}
	case json.Number:
		// Ada's config JSON writer emits positive zero for negatives that parse as zero.
		if strings.HasPrefix(v.String(), "-") {
			if number, err := v.Float64(); err == nil && number == 0 {
				return json.Number("0")
			}
		}
	}
	return value
}

func mergePluginConfigs(base, overlays map[string]PluginConfig) map[string]PluginConfig {
	if len(overlays) == 0 {
		return base
	}
	merged := make(map[string]PluginConfig, len(base)+len(overlays))
	maps.Copy(merged, base)
	for name, overlay := range overlays {
		prior := base[name]
		overlay.Enabled = cmp.Or(overlay.Enabled, prior.Enabled)
		overlay.Options = mergeConfigMap(prior.Options, overlay.Options)
		overlay.Net = slices.Concat(prior.Net, overlay.Net)
		overlay.Secrets = mergeConfigMap(prior.Secrets, overlay.Secrets)
		merged[name] = overlay
	}
	return merged
}

func mergeConfigMap[K comparable, V any](base, overlay map[K]V) map[K]V {
	if len(overlay) == 0 {
		return base
	}
	out := make(map[K]V, len(base)+len(overlay))
	maps.Copy(out, base)
	maps.Copy(out, overlay)
	return out
}
