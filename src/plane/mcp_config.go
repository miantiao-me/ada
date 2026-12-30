package plane

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

type ServerConfig struct {
	OAuth        OAuthConfig          `json:"oauth"`
	Command      string               `json:"command"`
	Args         []string             `json:"args"`
	URL          string               `json:"url"`
	Headers      map[string]SecretRef `json:"headers"`
	Env          map[string]SecretRef `json:"env"`
	headersOrder []string
	envOrder     []string
}

func (c ServerConfig) HeaderKeys() []string {
	if c.headersOrder != nil {
		return c.headersOrder
	}
	return slices.Sorted(maps.Keys(c.Headers))
}

func (c ServerConfig) EnvKeys() []string {
	if c.envOrder != nil {
		return c.envOrder
	}
	return slices.Sorted(maps.Keys(c.Env))
}

type OAuthConfig struct {
	Configured        bool       `json:"-"`
	ClientID          string     `json:"client_id"`
	Issuer            string     `json:"issuer"`
	ClientMetadataURL string     `json:"client_metadata_url"`
	Scopes            []string   `json:"scopes"`
	RedirectPort      int        `json:"redirect_port,omitempty"`
	ClientSecret      *SecretRef `json:"client_secret,omitempty"`
}

type SecretRef struct {
	Env, Keychain, Prefix string
	Literal               *string `json:"literal,omitempty"`
}

const mcpSecretRefHint = `use {"keychain": "<name>"} (stored with ada secret set) or {"env": "<VAR>"}`

func (c *OAuthConfig) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("oauth must be an object")
	}
	*c = OAuthConfig{
		Configured:        true,
		ClientID:          mcpConfigString(fields["client_id"]),
		ClientMetadataURL: mcpConfigString(fields["client_metadata_url"]),
		Issuer:            mcpConfigString(fields["issuer"]),
	}
	if c.ClientMetadataURL != "" {
		u, err := url.Parse(c.ClientMetadataURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || strings.TrimRight(u.Path, "/") == "" || strings.Contains(c.ClientMetadataURL, "#") {
			return errors.New("oauth.client_metadata_url must be an https:// URL with a path component")
		}
	}
	if secret := fields["client_secret"]; len(secret) > 0 {
		if secret[0] != '{' {
			return errors.New("oauth.client_secret holds a plaintext credential; " + mcpSecretRefHint)
		}
		ref := mcpConfigRef(secret)
		if ref.Env == "" && ref.Keychain == "" {
			return errors.New(`oauth.client_secret: expected {"env": ...} or {"keychain": ...}`)
		}
		if c.ClientID == "" {
			return errors.New("oauth.client_secret needs oauth.client_id")
		}
		ref.Prefix = ""
		c.ClientSecret = &ref
	}
	if scopes := fields["scopes"]; len(scopes) > 0 {
		switch scopes[0] {
		case '"':
			c.Scopes = strings.Fields(mcpConfigString(scopes))
		case '[':
			c.Scopes = mcpConfigStrings(scopes)
		default:
			return errors.New("oauth.scopes must be a string or an array of strings")
		}
	}
	var port float64
	if err := json.Unmarshal(fields["redirect_port"], &port); err == nil {
		port = math.Trunc(port)
		if port < 0 || port > 65535 {
			return errors.New("oauth.redirect_port must be a port number")
		}
		c.RedirectPort = int(port)
	}
	return nil
}

func looksLikeCredential(name, value string) bool {
	value = strings.TrimSpace(value)
	scheme, _, ok := strings.Cut(value, " ")
	return ok && (strings.EqualFold(scheme, "bearer") || strings.EqualFold(scheme, "basic")) || LooksLikeSecret(name, value)
}

// LooksLikeSecret checks environment entries and literal MCP settings.
func LooksLikeSecret(name, value string) bool {
	key := strings.ToUpper(name)
	for _, s := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "AUTH", "COOKIE", "SESSION"} {
		if strings.Contains(key, s) {
			return true
		}
	}
	if len(value) >= 16 {
		for _, p := range []string{"sk-", "sk_", "ghp_", "gho_", "ghs_", "github_pat_", "xox", "AKIA", "glpat-", "AIza", "eyJ"} {
			if strings.HasPrefix(value, p) {
				return true
			}
		}
	}
	return len(value) >= 32 && !strings.ContainsAny(value, " /\\") &&
		strings.ContainsAny(value, "abcdefghijklmnopqrstuvwxyz") &&
		strings.ContainsAny(value, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") &&
		strings.ContainsAny(value, "0123456789")
}

func (c *ServerConfig) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || data[0] != '{' {
		return errors.New("command or url is required")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*c = ServerConfig{Command: mcpConfigString(fields["command"]), URL: mcpConfigString(fields["url"])}
	switch {
	case cmp.Or(mcpConfigString(fields["transport"]), mcpConfigString(fields["type"])) == "sse":
		return errors.New("the legacy HTTP+SSE transport is not supported; use the server's streamable HTTP endpoint")
	case c.Command != "" && c.URL != "":
		return errors.New("use either command (stdio) or url (HTTP), not both")
	case c.Command == "" && c.URL == "":
		return errors.New("command or url is required")
	case c.Command != "":
		if fields["headers"] != nil {
			return errors.New("headers apply to HTTP servers (url); stdio servers take env")
		}
		if fields["oauth"] != nil {
			return errors.New("oauth applies to HTTP servers (url)")
		}
		c.Args = mcpConfigStrings(fields["args"])
		var err error
		c.Env, c.envOrder, err = mcpConfigRefs(fields["env"], "env")
		return err
	default:
		if err := ValidateMCPURL(c.URL); err != nil {
			return err
		}
		if fields["env"] != nil {
			return errors.New("env applies to stdio servers; HTTP servers take headers")
		}
		var err error
		c.Headers, c.headersOrder, err = mcpConfigRefs(fields["headers"], "header")
		oauth := fields["oauth"]
		if err != nil || oauth == nil {
			return err
		}
		if oauth[0] != '{' {
			return errors.New("oauth must be an object")
		}
		return json.Unmarshal(oauth, &c.OAuth)
	}
}

func ValidateMCPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("url must be an http(s) URL")
	}
	if u.Scheme == "http" && !strings.EqualFold(u.Hostname(), "localhost") {
		if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
			return errors.New("remote MCP servers must use https (plain http is allowed for localhost only)")
		}
	}
	return nil
}

func mcpConfigString(raw json.RawMessage) string {
	var value string
	if len(raw) != 0 && raw[0] == '"' {
		_ = json.Unmarshal(raw, &value)
	}
	return value
}

func mcpConfigStrings(data json.RawMessage) []string {
	var values []json.RawMessage
	if err := json.Unmarshal(data, &values); err != nil {
		return nil
	}
	var result []string
	for _, value := range values {
		if value[0] == '"' {
			result = append(result, mcpConfigString(value))
		}
	}
	return result
}

func mcpConfigRef(data json.RawMessage) SecretRef {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(data, &fields)
	return SecretRef{
		Env:      mcpConfigString(fields["env"]),
		Keychain: mcpConfigString(fields["keychain"]),
		Prefix:   mcpConfigString(fields["prefix"]),
	}
}

func mcpConfigRefs(data json.RawMessage, label string) (map[string]SecretRef, []string, error) {
	if data == nil {
		return nil, nil, nil
	}
	if data[0] != '{' {
		return nil, nil, fmt.Errorf("%s must be an object", label)
	}
	refs := map[string]SecretRef{}
	var order []string
	err := wire.ReadObjectFields(data, func(name string, value json.RawMessage) error {
		var ref SecretRef
		switch value[0] {
		case '"':
			literal := mcpConfigString(value)
			if looksLikeCredential(name, literal) {
				return fmt.Errorf("%s %s holds a plaintext credential; %s", label, name, mcpSecretRefHint)
			}
			ref.Literal = &literal
		case '{':
			ref = mcpConfigRef(value)
			if ref.Env == "" && ref.Keychain == "" {
				return fmt.Errorf(`%s %s: expected {"env": ...} or {"keychain": ...}`, label, name)
			}
		default:
			return fmt.Errorf("%s %s: unsupported value", label, name)
		}
		if _, exists := refs[name]; !exists {
			order = append(order, name)
		}
		refs[name] = ref
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return refs, order, nil
}
