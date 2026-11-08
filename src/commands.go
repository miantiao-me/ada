package ada

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

type Command struct {
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	ArgumentHint string   `json:"argument_hint"`
	Source       string   `json:"source"`
	Prompt       string   `json:"-"`
	Model        string   `json:"-"`
	Aliases      []string `json:"-"`
	skill        *Skill
}

var builtInCommands = []Command{
	{Name: "help", Description: "Show commands and input help", Source: "built-in"},
	{Name: "new", Aliases: []string{"clear"}, Description: "Start a fresh session", Source: "built-in"},
	{Name: "resume", Description: "Resume a saved session", ArgumentHint: "<session>", Source: "built-in"},
	{Name: "provider", Description: "Check credentials or sign in to a provider", ArgumentHint: "[provider]", Source: "built-in"},
	{Name: "login", Description: "Sign in with a ChatGPT or SuperGrok subscription", ArgumentHint: "[codex|grok]", Source: "built-in"},
	{Name: "logout", Description: "Sign out of a subscription, or remove a provider's stored key", ArgumentHint: "[provider]", Source: "built-in"},
	{Name: "usage", Description: "Show your subscription's usage limits", ArgumentHint: "[codex]", Source: "built-in"},
	{Name: "model", Description: "Show or set the session model", ArgumentHint: "[provider/model]", Source: "built-in"},
	{Name: "effort", Description: "Set the reasoning effort for the current model", ArgumentHint: "[level]", Source: "built-in"},
	{Name: "fast", Description: "Toggle fast mode: faster output at premium pricing, where the model has it", ArgumentHint: "[on|off]", Source: "built-in"},
	{Name: "mode", Description: "Set the permission mode", ArgumentHint: "[ask|auto|yolo|read-only]", Source: "built-in"},
	{Name: "status", Aliases: []string{"session"}, Description: "Show the session, model, permissions and sandbox", Source: "built-in"},
	{Name: "tree", Description: "Show this session's event tree", Source: "built-in"},
	{Name: "rewind", Description: "Move the head back; the next message branches from there", ArgumentHint: "<event>", Source: "built-in"},
	{Name: "tools", Description: "List the tools the model can see right now", Source: "built-in"},
	{Name: "plugins", Description: "List loaded plugins", Source: "built-in"},
	{Name: "agents", Description: "List sub-agent types and this session's sub-agents, or stop running ones", ArgumentHint: "[stop <id|all>]", Source: "built-in"},
	{Name: "reload", Description: "Hot-reload plugins, agent profiles, commands and skills", Source: "built-in"},
	{Name: "shells", Description: "List background shells, or stop one", ArgumentHint: "[kill <id>]", Source: "built-in"},
	{Name: "skills", Description: "List installed skills (run one with /<name>)", Source: "built-in"},
	{Name: "exit", Aliases: []string{"quit"}, Description: "Exit ada", Source: "built-in"},
}

var compactCommand = Command{Name: "compact", Description: "Summarize the conversation now to free context (optional focus instructions)", ArgumentHint: "[instructions]", Source: "builtin"}

func fileCommands(cwd string) []Command {
	cfg, _ := LoadConfig(cwd)
	s := Scope{Session: Session{CWD: cwd}, Config: cfg}
	return agentCommands(s.loadFileCommands(nil), DiscoverSkills(cwd, cfg))
}

func Commands(cwd string) []Command {
	return clientCommands(fileCommands(cwd))
}

func clientCommands(agent []Command) []Command {
	return append(slices.Clone(builtInCommands), agent...)
}

func (s Scope) loadFileCommands(emit func(Update)) []Command {
	commands := map[string]Command{}
	report := func(path, reason string) {
		if emit != nil {
			emit(Update{Kind: "error", Text: Redact("command " + path + ": " + reason), IsError: true})
		}
	}
	userCommands := joinPathSpelling(s.Config.env.configDir(), "commands")
	projectCommands := filepath.Join(".ada", "commands")
	for _, root := range []struct{ path, source string }{
		{userCommands, userCommands},
		{joinPathSpelling(s.workspacePath(), projectCommands), joinPathSpelling(s.workspaceDirectory(), projectCommands)},
	} {
		target, err := ResolveExistingPath(root.source)
		if err != nil {
			continue
		}
		_ = filepath.WalkDir(target, func(file string, entry os.DirEntry, err error) error {
			if err != nil || file == target {
				return nil
			}
			rel, _ := filepath.Rel(target, file)
			path := joinPathSpelling(root.path, rel)
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(entry.Name(), ".") || strings.Count(rel, "/") > 4 {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if entry.IsDir() || filepath.Ext(path) != ".md" {
				return nil
			}
			info, err := os.Stat(file)
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			data, err := readFileLimited(file, promptMarkdownLimit)
			if err != nil {
				return nil
			}
			name := strings.ReplaceAll(strings.TrimSuffix(rel, ".md"), "/", ":")
			if !plane.ValidCommandName(name) || name == compactCommand.Name {
				report(path, fmt.Sprintf("invalid or reserved name %s (use [a-z0-9_-], subfolders give dir:name)", quotePromptName(name)))
				return nil
			}
			meta, body, err := frontmatter(string(data))
			if err != nil {
				report(path, err.Error())
				return nil
			}
			description, ok := meta["description"]
			if !ok {
				description = firstLine(body, 80)
			}
			commands[name] = Command{
				Name: name, Description: description, ArgumentHint: meta["argument-hint"],
				Source: path, Prompt: body, Model: meta["model"],
			}
			return nil
		})
	}
	out := make([]Command, 0, len(commands))
	for _, command := range commands {
		out = append(out, command)
	}
	return out
}

func agentCommands(commands []Command, skills []Skill) []Command {
	out := append([]Command{compactCommand}, commands...)
	slices.SortFunc(out[1:], func(a, b Command) int { return strings.Compare(a.Name, b.Name) })
	for _, skill := range skills {
		out = append(out, Command{Name: skill.Name, Description: skill.Description, ArgumentHint: "[task]", Source: skill.Path, skill: &skill})
	}
	return out
}

func (s Scope) commands() []Command {
	if set := s.pluginSet(); set != nil {
		return agentCommands(set.commandSnapshot(), set.skills)
	}
	return agentCommands(nil, nil)
}

type registeredCommand struct {
	command Command
	owner   *plane.Isolate
}

func (set *pluginSet) registerCommand(owner *plane.Isolate, spec wire.Object) {
	command := Command{
		Name: wire.Str(spec["name"]), Description: wire.Str(spec["description"]),
		ArgumentHint: wire.Str(spec["argument_hint"]), Prompt: wire.Str(spec["prompt"]),
		Model: wire.Str(spec["model"]), Source: "plugin:" + owner.Name,
	}
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	set.commands[command.Name] = registeredCommand{command: command, owner: owner}
}

func (set *pluginSet) commandSnapshot() []Command {
	set.registryMu.Lock()
	defer set.registryMu.Unlock()
	commands := make([]Command, 0, len(set.commands))
	for _, entry := range set.commands {
		if entry.owner == nil || entry.owner.PluginAlive() {
			commands = append(commands, entry.command)
		}
	}
	return commands
}

func (k *Kernel) availableAgentCommands(ctx context.Context) []Command {
	var s Scope
	k.loadPlugins(ctx, &s)
	return s.commands()
}

func (k *Kernel) AvailableCommands(ctx context.Context) []Command {
	return clientCommands(k.availableAgentCommands(ctx))
}

func ExpandCommand(cwd, text string) string {
	expanded, _, _ := expandCommand(text, fileCommands(cwd))
	return expanded
}

func expandCommand(text string, commands []Command) (expanded, model string, found bool) {
	name, args, ok := splitAgentCommand(text)
	if ok {
		for _, command := range commands {
			if command.Name != name || name == compactCommand.Name {
				continue
			}
			if command.skill != nil {
				return command.skill.render(args), "", true
			}
			return renderCommand(command.Prompt, args), command.Model, true
		}
	}
	return text, "", false
}

func splitAgentCommand(text string) (name, args string, ok bool) {
	const whitespace = " \t\r\n"
	text, ok = strings.CutPrefix(strings.Trim(text, whitespace), "/")
	if !ok || text == "" || strings.ContainsRune("/"+whitespace, rune(text[0])) {
		return "", "", false
	}
	if end := strings.IndexAny(text, whitespace); end >= 0 {
		return text[:end], strings.Trim(text[end:], whitespace), true
	}
	return text, "", true
}

func renderCommand(template, args string) string {
	words := commandWords(args)
	var out strings.Builder
	used := false
	for {
		prefix, next, ok := strings.Cut(template, "$")
		out.WriteString(prefix)
		if !ok {
			break
		}
		if rest, ok := strings.CutPrefix(next, "ARGUMENTS"); ok {
			out.WriteString(args)
			template = rest
			used = true
		} else if len(next) > 0 && next[0] >= '1' && next[0] <= '9' {
			index := int(next[0] - '1')
			if index < len(words) {
				out.WriteString(words[index])
			}
			template = next[1:]
			used = true
		} else {
			out.WriteByte('$')
			template = next
		}
	}
	if !used && args != "" {
		out.WriteString("\n\n")
		out.WriteString(args)
	}
	return out.String()
}

func commandWords(input string) []string {
	const space = " \t\r\n\v\f"
	var words []string
	for input = strings.TrimLeft(input, space); input != ""; input = strings.TrimLeft(input, space) {
		if input[0] == '"' || input[0] == '\'' {
			word, rest, _ := strings.Cut(input[1:], input[:1])
			words = append(words, word)
			input = rest
		} else if end := strings.IndexAny(input, space); end >= 0 {
			words = append(words, input[:end])
			input = input[end:]
		} else {
			words = append(words, input)
			break
		}
	}
	return words
}

type Model struct {
	ID, Provider     string
	Connected        bool
	Spec             ModelSpec
	CredentialStatus string
}

type ProviderInfo struct {
	ID, Name, Credential string
	Connected            bool
	CredentialError      error
	provider             Provider
}

func providerRank(id string) int {
	switch id {
	case "anthropic":
		return 0
	case "openai":
		return 1
	case "google":
		return 2
	case "opencode", "codex", "grok":
		return 3
	case "openrouter":
		return 4
	case "xai", "mistral", "deepseek", "groq":
		return 5
	case "ollama", "lmstudio":
		return 6
	default:
		return 10
	}
}

func providerInfo(env environment, id string, p Provider, secrets secretReader, saved map[string]bool) ProviderInfo {
	info := ProviderInfo{ID: id, Name: p.Name, provider: p}
	if info.Name == "" {
		info.Name = id
	}
	if _, ok := subscriptions[id]; ok {
		var err error
		info.Connected = saved["login:"+id]
		if !info.Connected && runtime.GOOS == "darwin" && !secrets.fileOnly {
			// The macOS keychain has no account inventory.
			_, info.Connected, err = secrets.subscriptionRecord(id)
		}
		switch {
		case info.Connected:
			info.Credential = "ada login " + id
		case errors.Is(err, errKeychainInteraction):
			info.Credential = err.Error()
			info.CredentialError = loginError(id, err)
		default:
			info.Credential = SubscriptionPlans(id) + " plan · enter to sign in"
		}
		return info
	}
	if variable := wire.Str(wire.Obj(p.APIKey)["env"]); variable != "" {
		info.Connected = env.get(variable) != ""
		info.Credential = variable
		if !info.Connected {
			info.Credential = "config expects $" + variable
		}
		return info
	}
	stored := func(name string) bool {
		if saved[name] {
			return true
		}
		if runtime.GOOS != "darwin" || secrets.fileOnly {
			return false
		}
		value, err := secrets.get(name)
		return err == nil && value != ""
	}
	if source := providerCredentialSource(env, id, p, stored); source != "" {
		info.Connected = true
		info.Credential = source
	} else if id == "opencode" {
		info.Credential = "free models work without a key"
	} else if localModelURL(p.BaseURL) {
		info.Connected = true
		info.Credential = "local, no key needed"
	}
	return info
}

func providerCredentialSource(env environment, id string, p Provider, stored func(string) bool) string {
	if wire.Str(p.APIKey) != "" {
		return "config"
	}
	if alias := wire.Str(wire.Obj(p.APIKey)["keychain"]); alias != "" && stored(alias) {
		return "stored key"
	}
	if id == "anthropic" && env.get("ANTHROPIC_AUTH_TOKEN") != "" {
		return "ANTHROPIC_AUTH_TOKEN"
	}
	for _, variable := range providerEnvs(p) {
		if env.get(variable) != "" {
			return variable
		}
	}
	if stored(id) {
		return "stored key"
	}
	return ""
}

func ProviderStatus(c Config, id string) (ProviderInfo, bool) {
	_ = c.applyCatalog()
	if !providerInCatalog(c, id) {
		return ProviderInfo{}, false
	}
	p := providerStatuses(c, []string{id})[0]
	return p, supportedWireAPI(p.provider.API)
}

// ProviderSelectionStatus checks the named macOS key when a provider is selected explicitly.
func ProviderSelectionStatus(c Config, id string) (ProviderInfo, bool) {
	p, ok := ProviderStatus(c, id)
	if ok && runtime.GOOS == "darwin" && strings.HasPrefix(p.Credential, "config expects $") {
		if key, err := c.env.getSecret(id); err == nil && key != "" {
			p.Connected, p.Credential = true, "stored key"
		}
	}
	return p, ok
}

func providerIDs(c Config) []string {
	all := make(map[string]bool, len(providers)+len(c.Providers)+len(c.catalog))
	for name := range providers {
		all[name] = true
	}
	for name := range c.catalog {
		all[name] = true
	}
	for name := range c.Providers {
		all[name] = true
	}
	return slices.Sorted(maps.Keys(all))
}

func providerInCatalog(c Config, id string) bool {
	_, bundled := providers[id]
	_, cached := c.catalog[id]
	_, configured := c.Providers[id]
	return bundled || cached || configured
}

func providerStatuses(c Config, ids []string) []ProviderInfo {
	out := make([]ProviderInfo, len(ids))
	keys := make([]string, 0, len(ids))
	for i, id := range ids {
		p := providerConfig(c, id)
		out[i].provider = p
		if _, subscribed := subscriptions[id]; subscribed {
			keys = append(keys, "login:"+id)
			continue
		}
		ref := wire.Obj(p.APIKey)
		if wire.Str(p.APIKey) == "" && wire.Str(ref["env"]) == "" {
			keys = append(keys, id)
			if alias := wire.Str(ref["keychain"]); alias != "" {
				keys = append(keys, alias)
			}
		}
	}
	secrets := c.env.readSecrets()
	saved := secrets.storedSecretSet(keys)
	secrets.checkKeychain(keys)
	for i, id := range ids {
		out[i] = providerInfo(c.env, id, out[i].provider, secrets, saved)
	}
	return out
}

func ModelChoices(c Config, query string, all bool) []Model {
	_ = c.applyCatalog()
	query = ASCIILower(query)
	c.Model = canonicalModelRef(c, c.Model)
	selectedProvider, _ := SplitModel(c.Model)
	out := []Model{}
	for _, p := range providerStatuses(c, providerIDs(c)) {
		if !all && query == "" && !p.Connected && p.ID != selectedProvider {
			continue
		}
		var credentialStatus string
		if !p.Connected {
			if _, subscribed := subscriptions[p.ID]; subscribed {
				credentialStatus = "not signed in"
				if p.CredentialError != nil {
					credentialStatus = p.Credential
				}
			} else {
				credentialStatus = "no key"
			}
		}
		for name := range p.provider.Models {
			spec := p.provider.modelSpec(p.ID, name)
			ref := p.ID + "/" + name
			if query != "" && !strings.Contains(ASCIILower(ref), query) && !strings.Contains(ASCIILower(spec.Name), query) {
				continue
			}
			if !supportedWireAPI(spec.API) {
				continue
			}
			_, spec.Fast.Tier = modelFastMode(p.ID, spec.API, spec.Fast.Tier)
			out = append(out, Model{ID: ref, Provider: p.ID, Connected: p.Connected, Spec: spec, CredentialStatus: credentialStatus})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := providerRank(out[i].Provider), providerRank(out[j].Provider)
		return a < b || a == b && out[i].ID < out[j].ID
	})
	return out
}
