package ada

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/miantiao-me/ada/plugins"
)

var DefaultModel = defaults.Model

const (
	defaultModelContext   = 128000
	defaultModelMaxOutput = 16384
	maxConfigFileBytes    = (4 << 20) - 1
)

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
