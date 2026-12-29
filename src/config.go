package ada

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/wire"
)

var DefaultModel = defaults.Model

const (
	defaultModelContext   = 128000
	defaultModelMaxOutput = 16384
	maxConfigFileBytes    = (4 << 20) - 1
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
					if plugin.Secrets == nil {
						plugin.Secrets = make(map[string]PluginSecret, len(secrets.order))
					}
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

type Config struct {
	MaxRetries          *int `json:"max_retries,omitempty"`
	SkipProviderScripts bool `json:"-"`
	extensions          map[string]*providerExtension
	protocols           map[string]*plugins.Provider
	routers             map[string]*plugins.Extension

	MCPDiscoveryTimeout int `json:"mcp_discovery_timeout_ms"`
	MCPToolTimeout      int `json:"mcp_tool_timeout_ms"`
	HostToolTimeout     int `json:"host_tool_timeout_ms"`

	Routes            ModelRoutes             `json:"model_routes"`
	Task              TaskOptions             `json:"task"`
	CacheReads        bool                    `json:"cache_reads"`
	AutoReview        AutoReview              `json:"auto_mode"`
	WebFetch          WebFetchConfig          `json:"web_fetch"`
	WebSearch         WebSearchConfig         `json:"web_search"`
	Titles            any                     `json:"titles"`
	PromptCache       string                  `json:"prompt_cache"`
	CompactThreshold  int                     `json:"compact_threshold"`
	Skills            SkillOptions            `json:"skills"`
	Hooks             ShellHooks              `json:"hooks,omitempty"`
	Model             string                  `json:"model"`
	Effort            string                  `json:"effort"`
	Fast              *bool                   `json:"fast,omitempty"`
	PermissionMode    string                  `json:"permission_mode"`
	Sandbox           string                  `json:"sandbox"`
	Network           bool                    `json:"network"`
	WriteRoots        []string                `json:"write_roots"`
	MaxSteps          int                     `json:"max_steps"`
	MaxTokens         int                     `json:"max_tokens"`
	BudgetUSD         float64                 `json:"budget_usd"`
	BashTimeout       int                     `json:"bash_timeout_ms"`
	AutoUpdate        bool                    `json:"auto_update"`
	Providers         map[string]Provider     `json:"providers"`
	Plugins           map[string]PluginConfig `json:"plugins"`
	Permissions       Rules                   `json:"permissions"`
	PluginMemory      int64                   `json:"plugin_mem_mb"`
	CodemodeMemory    int64                   `json:"codemode_mem_mb"`
	CodemodeTimeout   int                     `json:"codemode_timeout_ms"`
	SubagentDepth     int                     `json:"subagent_max_depth"`
	SubagentParallel  int                     `json:"subagent_max_parallel"`
	Subagents         any                     `json:"subagents"`
	titleModel        string
	env               environment
	secrets           *trackedSecrets
	catalog           map[string]Provider
	catalogOrder      []string
	catalogLoaded     bool
	liveCatalog       *liveCatalog
	providerOrder     []string
	ignoreProviders   bool
	mockFallbackModel *string

	resumePolicy       *taskPolicy
	workspaceWriteRoot string
	launchWorkspace    *string
	hostWorkspaceBase  string
}

func (c Config) configuredWriteRoots() []string {
	if c.workspaceWriteRoot != "" && len(c.WriteRoots) > 0 && c.WriteRoots[0] == c.workspaceWriteRoot {
		return c.WriteRoots[1:]
	}
	return c.WriteRoots
}

func (c *Config) setWorkspaceWriteRoot(cwd string) {
	c.WriteRoots = append([]string{cwd}, c.configuredWriteRoots()...)
	c.workspaceWriteRoot = cwd
}

// A nil environment uses the Go process environment. Embedded clients supply a snapshot.
type environment map[string]string

func (env environment) get(name string) string {
	if env == nil {
		return os.Getenv(name)
	}
	value, found := env[name]
	if !found && runtime.GOOS == "windows" {
		for key, v := range env {
			if strings.EqualFold(name, key) {
				return v
			}
		}
	}
	return value
}

func (env environment) entries() []string {
	if env == nil {
		return os.Environ()
	}
	entries := make([]string, 0, len(env))
	for key, value := range env {
		entries = append(entries, key+"="+value)
	}
	slices.Sort(entries)
	return entries
}

func (env environment) home() string {
	if runtime.GOOS == "windows" {
		return cmp.Or(env.get("USERPROFILE"), env.get("HOME"))
	}
	if env == nil {
		home, _ := os.UserHomeDir()
		return home
	}
	return env.get("HOME")
}

func (env environment) homeDir(name string, fallback ...string) string {
	root := env.get(name)
	if root == "" {
		root = env.home()
	} else {
		fallback = []string{"ada"}
	}
	if hasParentComponent(root) {
		if target, err := resolveWriteTarget(root); err == nil {
			root = target
		}
	}
	return filepath.Join(append([]string{root}, fallback...)...)
}

// Preserve the configured spelling so the filesystem follows symlinks before resolving "..".
func joinPathSpelling(dir, name string) string {
	if dir == "" || os.IsPathSeparator(dir[len(dir)-1]) {
		return dir + name
	}
	return dir + string(filepath.Separator) + name
}

func hasParentComponent(path string) bool {
	return strings.Contains("/"+filepath.ToSlash(path)+"/", "/../")
}

func (env environment) configDir() string {
	root := env.get("XDG_CONFIG_HOME")
	if root == "" {
		root = joinPathSpelling(env.home(), ".config")
	}
	return joinPathSpelling(root, "ada")
}

func (env environment) dataDir() string {
	return env.homeDir("XDG_DATA_HOME", ".local", "share", "ada")
}
func (env environment) cacheDir() string { return env.homeDir("XDG_CACHE_HOME", ".cache", "ada") }

func ConfigDir() string { return environment(nil).configDir() }
func DataDir() string   { return environment(nil).dataDir() }

func DefaultDB() string { return (Config{}).DefaultDB() }

func (c Config) DefaultDB() string {
	if path := c.env.get("ADA_DB"); path != "" {
		return path
	}
	return filepath.Join(c.env.dataDir(), "ada.db")
}

func (c Config) HasMockScript() bool { return c.env.get("ADA_MOCK_SCRIPT") != "" }

func decodeFile(path string, dst any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func ProjectConfig(cwd string) string {
	return joinPathSpelling(cwd, filepath.Join(".ada", "config.json"))
}

func (c Config) startupWorkspace(cwd string) string {
	if c.launchWorkspace != nil {
		return *c.launchWorkspace
	}
	return cwd
}

// Host workspace files and subprocesses use filesystem traversal of the supplied path.
// File tools still use the kernel's canonical workspace for permission checks.
func (c Config) workspaceDirectory(cwd, workspace string) string {
	if c.hostWorkspaceBase == "" {
		return cwd
	}
	return HostWorkspacePath(c.hostWorkspaceBase, workspace)
}

func LoadConfig(cwd string) (Config, error) {
	return loadConfig(cwd, nil)
}

// LoadCLIConfig reads settings before the command chooses when to open the model catalog.
func LoadCLIConfig(cwd string) (Config, error) {
	return readConfig(cwd, nil)
}

// PrepareCLIProviders validates provider definitions against the startup catalog.
func (c *Config) PrepareCLIProviders(lazyCatalog bool) error {
	if !c.SkipProviderScripts && c.extensions == nil {
		if err := c.loadProviderScripts(); err != nil {
			return err
		}
	}
	if !lazyCatalog {
		_ = c.applyCatalog()
	}
	return c.finalize()
}

// LoadConfigWithEnvironment uses the embedding host's environment at open time.
func LoadConfigWithEnvironment(cwd string, entries []string) (Config, error) {
	env := make(environment, len(entries))
	for _, entry := range entries {
		if name, value, ok := strings.Cut(entry, "="); ok {
			env[name] = value
		}
	}
	cfg, err := loadConfig(cwd, env)
	cfg.launchWorkspace = &cwd
	return cfg, err
}

var errInvalidConfigJSON = errors.New("invalid JSON")

func readConfigDocument(path string) ([]byte, error) {
	data, err := readFileLimited(path, maxConfigFileBytes)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, nil
	}
	if err != nil {
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if !ValidJSONDocument(data) {
		return nil, fmt.Errorf("%s: %w", path, errInvalidConfigJSON)
	}
	return data, nil
}

func readStartupConfig(path string) ([]byte, error) {
	data, err := readConfigDocument(path)
	// Optional config layers are validated only if the file could be read.
	if err != nil && !errors.Is(err, errInvalidConfigJSON) {
		return nil, nil
	}
	return data, err
}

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
	switch raw := fields["subagents"]; configKind(raw) {
	case 0:
	case 't', 'f':
		c.Subagents = string(raw) == "true"
	case '"':
		if configString(raw) != "explicit" {
			return errors.New("subagents must be true, false or \"explicit\"")
		}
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

func loadConfig(cwd string, env environment) (Config, error) {
	c, err := readConfig(cwd, env)
	if err == nil {
		err = c.PrepareCLIProviders(false)
	}
	return c, err
}

func readConfig(cwd string, env environment) (Config, error) {
	c := Config{
		env:    env,
		Titles: true, PromptCache: "5m", CompactThreshold: 400000, Model: DefaultModel, Effort: "high", PermissionMode: "auto", Sandbox: "off",
		Network: true, MaxSteps: 200, MaxTokens: 0, BashTimeout: 120000, AutoUpdate: true,
		MCPDiscoveryTimeout: 10_000, MCPToolTimeout: 120_000, HostToolTimeout: 120_000,
		PluginMemory: 128, CodemodeMemory: 64, CodemodeTimeout: 120_000,
		SubagentDepth: 1, SubagentParallel: 6,
	}
	user := joinPathSpelling(env.configDir(), "config.json")
	userData, err := readStartupConfig(user)
	if err != nil {
		return c, err
	}
	if userData != nil {
		if err := c.applyTrustedConfig(userData, ""); err != nil {
			return c, fmt.Errorf("%s: %w", user, err)
		}
	}
	trustedSkills := c.Skills
	c.Skills = SkillOptions{Exclude: slices.Clone(trustedSkills.Exclude)}
	trustedHooks := c.Hooks
	c.Hooks = nil
	trustedPlugins := c.Plugins
	c.Plugins = nil
	roots, rules := c.WriteRoots, c.Permissions
	network, sandbox, mode := c.Network, c.Sandbox, c.PermissionMode
	c.WriteRoots, c.Permissions = nil, Rules{}
	projectPath := ProjectConfig(cwd)
	projectData, err := readStartupConfig(projectPath)
	if err != nil {
		return c, err
	}
	if projectData != nil {
		if err := c.decodeDocument(projectData, false, ""); err != nil {
			return c, fmt.Errorf("%s: %w", projectPath, err)
		}
	}

	c.Plugins = mergePluginConfigs(trustedPlugins, c.Plugins)
	if c.Skills.Shared == nil || trustedSkills.Shared != nil && !*trustedSkills.Shared {
		c.Skills.Shared = trustedSkills.Shared
	}
	projectDir := filepath.Clean(cwd)
	projectPrefix := strings.TrimRight(projectDir, string(filepath.Separator)) + string(filepath.Separator)
	for _, root := range c.Skills.Roots {
		if cwd == "" || root == "" || filepath.IsAbs(root) || skillTildePath(root) {
			continue
		}
		path := filepath.Join(projectDir, root)
		if path != projectDir && !strings.HasPrefix(path, projectPrefix) {
			continue
		}
		p, err := c.env.resolvePath(cwd, root)
		if err != nil {
			if issue, ok := skillRootIssue(path, path, err, false); ok {
				c.Skills.issues = append(c.Skills.issues, issue)
			}
			continue
		}
		if !contained(cwd, p) {
			c.Skills.issues = append(c.Skills.issues, skillIssue{path, "skipped untrusted root outside project -> " + p + " (move external skill roots to ~/.config/ada/config.json or keep the target inside the project)"})
			continue
		}
		trustedSkills.Roots = append(trustedSkills.Roots, root)
		if path != p {
			if c.Skills.rootTargets == nil {
				c.Skills.rootTargets = make(map[string]string)
			}
			c.Skills.rootTargets[path] = p
		}
	}
	c.Skills.Roots = trustedSkills.Roots
	if trustedHooks == nil {
		trustedHooks = make(ShellHooks)
	}
	for event, hooks := range c.Hooks {
		for _, hook := range hooks {
			hook.Project = true
			trustedHooks[event] = append(trustedHooks[event], hook)
		}
	}
	c.Hooks = trustedHooks
	c.WriteRoots = roots
	if len(c.Permissions.Allow) != 0 && c.trustedProject(cwd) {
		for _, text := range c.Permissions.Allow {
			rule, _ := parsePermissionRule(text)
			if rule.tool != "hook" && (rule.pattern != "" || !rule.matchesTool("hook")) {
				rules.Allow = append(rules.Allow, text)
			}
		}
	}
	c.Permissions = Rules{Allow: rules.Allow, Deny: append(rules.Deny, c.Permissions.Deny...), Ask: append(rules.Ask, c.Permissions.Ask...)}
	c.restrictAccess(mode, sandbox, network)

	c.setWorkspaceWriteRoot(cwd)
	var projects map[string]json.RawMessage
	projectsPath := joinPathSpelling(env.configDir(), "projects.json")
	savedData, err := readStartupConfig(projectsPath)
	if err != nil {
		return c, err
	}
	if bytes.HasPrefix(bytes.TrimSpace(savedData), []byte{'{'}) {
		if err := json.Unmarshal(savedData, &projects); err != nil {
			return c, fmt.Errorf("%s: %w", projectsPath, err)
		}
	}
	if project := projects[cwd]; project != nil {
		if err := c.applyTrustedConfig(project, cwd); err != nil {
			return c, fmt.Errorf("%s: %w", projectsPath, err)
		}
	}
	if m := env.get("ADA_MODEL"); m != "" {
		c.Model = m
	}
	return c, nil
}

func (c *Config) restrictAccess(mode, sandbox string, network bool) {
	c.PermissionMode = stricterPermissionMode(c.PermissionMode, mode)
	c.Network = c.Network && network
	if sandbox == "require" || sandbox == "on" && c.Sandbox == "off" {
		c.Sandbox = sandbox
	}
}

// ApplyOptions applies the embedding application's trusted config on top of the loaded files.
func (c *Config) ApplyOptions(data []byte) error {
	if !ValidJSONDocument(data) {
		return errors.New("options_json is not valid JSON")
	}
	next := *c
	_ = next.applyCatalog()
	if err := next.applyTrustedConfig(data, ""); err != nil {
		return err
	}
	if err := next.finalize(); err != nil {
		return err
	}
	*c = next
	return nil
}

func (c *Config) applyTrustedConfig(data []byte, ruleBase string) error {
	next := *c
	next.Hooks, next.WriteRoots, next.Permissions = nil, nil, Rules{}
	next.Plugins = nil
	next.Providers = maps.Clone(c.Providers)
	next.Skills = SkillOptions{Exclude: slices.Clone(c.Skills.Exclude), issues: c.Skills.issues, rootTargets: c.Skills.rootTargets}
	next.AutoReview = AutoReview{Model: c.AutoReview.Model}
	if err := next.decodeDocument(data, true, ruleBase); err != nil {
		return err
	}
	hooks := maps.Clone(c.Hooks)
	if hooks == nil {
		hooks = make(ShellHooks)
	}
	for event, list := range next.Hooks {
		hooks[event] = slices.Concat(hooks[event], list)
	}
	next.Hooks = hooks
	next.WriteRoots = slices.Concat(c.WriteRoots, next.WriteRoots)
	next.Permissions = Rules{
		Allow: slices.Concat(c.Permissions.Allow, next.Permissions.Allow),
		Deny:  slices.Concat(c.Permissions.Deny, next.Permissions.Deny),
		Ask:   slices.Concat(c.Permissions.Ask, next.Permissions.Ask),
	}
	next.Plugins = mergePluginConfigs(c.Plugins, next.Plugins)
	next.Skills.Shared = cmp.Or(next.Skills.Shared, c.Skills.Shared)
	next.Skills.Roots = slices.Concat(c.Skills.Roots, next.Skills.Roots)
	next.AutoReview.Environment = slices.Concat(c.AutoReview.Environment, next.AutoReview.Environment)
	next.AutoReview.Allow = slices.Concat(c.AutoReview.Allow, next.AutoReview.Allow)
	next.AutoReview.Deny = slices.Concat(c.AutoReview.Deny, next.AutoReview.Deny)
	*c = next
	return nil
}

func mergePluginConfigs(base, overlays map[string]PluginConfig) map[string]PluginConfig {
	if len(overlays) == 0 {
		return base
	}
	merged := mergeConfigMap(base, overlays)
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

// ProviderConfigError describes a provider definition that could not open.
type ProviderConfigError string

func (e ProviderConfigError) Error() string { return string(e) }

func (c *Config) finalize() error {
	for _, name := range orderedKeys(c.Providers, c.providerOrder) {
		provider := c.Providers[name]
		if provider.API != "" && c.protocols[provider.API] == nil && registryAPI(provider.API) == "unsupported" {
			return ProviderConfigError(fmt.Sprintf("provider %s: unknown api %q (see ada models and the provider protocol list)", name, provider.API))
		}
		if providerConfig(*c, name).BaseURL == "" {
			return ProviderConfigError(fmt.Sprintf("provider %s: base_url is required", name))
		}
		if _, subscribed := subscriptions[name]; subscribed && provider.APIKey == false {
			return ProviderConfigError(fmt.Sprintf("provider %s: subscriptions require sign-in, use a separate provider ID for anonymous requests", name))
		}
		if _, plaintext := provider.APIKey.(string); plaintext {
			return ProviderConfigError(fmt.Sprintf(`provider %s: api_key must be {"env": "VAR"}, {"keychain": "name"} or false`, name))
		}
	}
	if ref := canonicalModelRef(*c, c.Model); ref != c.Model && supportedWireAPI(ModelDetails(*c, ref).API) {
		c.Model = ref
	}
	return nil
}

func (c Config) FastMode() bool { return c.Fast != nil && *c.Fast }

func SplitModel(ref string) (string, string) {
	p, m, ok := strings.Cut(ref, "/")
	if !ok {
		return defaults.Unqualified, ref
	}
	return p, m
}
