package ada

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestCommandArgumentsStayLiteral(t *testing.T) {
	for _, tc := range []struct{ args, want string }{
		{`"two words" #123`, "two words|#123"},
		{`my\ file "$HOME"`, "my file|$HOME"},
		{`'$(whoami)' "a\"b"`, `$(whoami)|a"b`},
		{`"unclosed words`, `"unclosed words|`},
	} {
		if got := renderCommand("$1|$2|$ARGUMENTS", tc.args); got != tc.want+"|"+tc.args {
			t.Errorf("arguments %q rendered as %q", tc.args, got)
		}
	}
}

func TestReadOnlyToolListingIncludesCoreAndActivatedTools(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"tool_search","input":{"query":"web_fetch","limit":1}}
{"tool":"bash","input":{"command":"echo SHELL_RAN"}}
{"tool":"codemode","input":{"code":"return (await codemode.search('',25)).map(t=>t.name).sort().join(',')"}}
{"text":"Done."}
`, func(c *Config) {
		c.PermissionMode = "read-only"
		c.Titles = false
	})
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	list := func() []string {
		t.Helper()
		out.Reset()
		if err := k.DescribeSession(t.Context(), session.ID, "tools", &out); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
			name, description, found := strings.Cut(strings.TrimPrefix(line, "  "), " ")
			if !found || !strings.HasPrefix(line, fmt.Sprintf("  %-28s ", name)) || len(strings.TrimLeft(description, " ")) > 70 {
				t.Fatalf("unexpected tool row %q", line)
			}
			names = append(names, name)
		}
		return names
	}
	core := []string{"read", "write", "edit", "bash", "grep", "glob", "agent", "tool_search", "codemode", "ask_user"}
	if names := list(); !slices.Equal(names, core) {
		t.Fatalf("initial tools = %v, want %v", names, core)
	}
	k.llm.record = filepath.Join(dir, "readonly.jsonl")
	if _, err := k.Prompt(t.Context(), session.ID, Prompt{Text: "Find the fetch tool."}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(k.llm.record)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	system := wire.JSON(wire.Parse(lines[0])["system"])
	if !strings.Contains(system, "permissions: read-only") || strings.Contains(system, "edit/write") {
		t.Fatalf("unexpected read-only instructions: %s", system)
	}
	msg := wire.JSON(wire.Parse(lines[len(lines)-1])["messages"])
	if !strings.Contains(msg, "history_search") || strings.Contains(msg, "edit,") || strings.Contains(msg, ",write") {
		t.Fatalf("unexpected read-only discovery: %s", msg)
	}
	if names := list(); !slices.Equal(names, append(core, "web_fetch")) {
		t.Fatalf("tools after activation = %v", names)
	}
	path, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(path, func(event Event) bool {
		data := wire.Parse(string(event.Payload))
		return event.Kind == "tool_result" && data["is_error"] == true && data["content"] == "permission denied: the session is read-only"
	}) {
		t.Fatal("the read-only session did not deny the shell call")
	}
}

func TestModelChoicesSortByCompleteReferenceWithinProviderRank(t *testing.T) {
	setupCatalogTest(t)
	t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(t.TempDir(), "keys.json"))
	writeConfigFixture(t, ModelCatalogPath(), `{
		"fixture": {"api":"openai-completions","models":{"z":{},"a":{}}},
		"fixture-cn": {"api":"openai-completions","models":{"m":{}}}
	}`)
	var ids []string
	for _, model := range ModelChoices(Config{}, "fixture", true) {
		ids = append(ids, model.ID)
	}
	want := []string{"fixture-cn/m", "fixture/a", "fixture/z"}
	if !slices.Equal(ids, want) {
		t.Fatalf("model choices = %v, want %v", ids, want)
	}
}

func TestModelChoicesRespectDisabledSubscriptionsAndProtocols(t *testing.T) {
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys.json")
	writeConfigFixture(t, keys, `{"login:codex":"fixture"}`)
	cfg := Config{
		Model: "deepseek/deepseek-flash",
		env: environment{"XDG_CACHE_HOME": dir, "ADA_KEYCHAIN_FILE": keys,
			"ANTHROPIC_API_KEY": "fixture", "OPENAI_API_KEY": "fixture"},
		Plugins: map[string]PluginConfig{
			"provider.codex":     {Enabled: new(false)},
			"provider.anthropic": {Enabled: new(false)},
		},
	}
	for _, all := range []bool{false, true} {
		visible := map[string]bool{}
		for _, model := range ModelChoices(cfg, "", all) {
			visible[model.Provider] = true
		}
		if !visible["deepseek"] || !visible["openai"] || visible["codex"] != all || visible["anthropic"] != all {
			t.Errorf("all=%t, visible providers = %v", all, visible)
		}
	}
}

func TestModelListUsesCredentialPresenceWithoutLoadingTokens(t *testing.T) {
	keys := filepath.Join(t.TempDir(), "keys.json")
	t.Setenv("ADA_KEYCHAIN_FILE", keys)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "fixture-environment-key")
	writeConfigFixture(t, keys, `{
		"xai":"fixture-key-without-local-models",
		"openai":"fixture-saved-key",
		"anthropic":"",
		"anthropic-alias":"fixture-aliased-key",
		"login:codex":"{\"access_token\":\"fixture-one\",\"access_token\":\"fixture-two\"}",
		"login:grok":"{\"access_token\":\"fixture-subscription-token\"}"
	}`)
	cfg := Config{Model: "openai/gpt-6.2-sol", Providers: map[string]Provider{
		"anthropic": {APIKey: wire.Object{"keychain": "anthropic-alias"}},
	}}
	if p, ok := ProviderStatus(cfg, "openai"); !ok || p.Credential != "OPENAI_API_KEY" {
		t.Fatalf("effective OpenAI credential = %q", p.Credential)
	}
	if p, ok := ProviderStatus(cfg, "codex"); !ok || !p.Connected || p.Credential != "ada login codex" {
		t.Fatalf("saved Codex provider = %+v, available = %t", p, ok)
	}
	if !slices.ContainsFunc(ModelChoices(cfg, "", false), func(model Model) bool { return model.Provider == "codex" && model.Connected }) {
		t.Fatal("saved Codex provider was missing from the default model choices")
	}
	if _, err := cfg.env.loadLogin("codex"); err == nil {
		t.Fatal("a saved item with duplicate tokens was accepted as a credential")
	}
}

func TestProviderStatusUsesConfiguredCredentialAndSupportedAPI(t *testing.T) {
	t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(t.TempDir(), "keys.json"))
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("TEST_PROVIDER_EXPLICIT_KEY", "")
	t.Setenv("TEST_PROVIDER_FALLBACK_KEY", "fixture-fallback")
	t.Setenv("UNLISTED_BASE_URL", "http://127.0.0.1:12345/v1")
	if err := atomicWrite(ModelCatalogPath(), []byte(`{"fixture-opaque":{"api":"unsupported","base_url":"https://fixture.example/v1","models":{"chat":{}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Model: "deepseek/deepseek-flash", Providers: map[string]Provider{
		"fixture-env": {API: "openai-completions", BaseURL: "https://fixture.example/v1",
			APIKey: wire.Object{"env": "TEST_PROVIDER_EXPLICIT_KEY"}, Env: []string{"TEST_PROVIDER_FALLBACK_KEY"}, Models: map[string]ModelSpec{"chat": {}}},
		"fixture-local": {API: "openai-completions", BaseURL: "http://localhost:12345/v1"},
	}}
	if p, ok := ProviderStatus(cfg, "fixture-local"); !ok || p.Credential != "local, no key needed" {
		t.Fatalf("local provider = %+v, available = %t", p, ok)
	}
	if p, ok := ProviderStatus(cfg, "fixture-env"); !ok || !p.Connected || p.Credential != "TEST_PROVIDER_FALLBACK_KEY" {
		t.Fatalf("provider status = %+v, available = %t", p, ok)
	}
	if key := cfg.env.providerKey(providerConfig(cfg, "fixture-env"), "fixture-env").value; key != "fixture-fallback" {
		t.Fatal("request credentials no longer fall back to the provider environment")
	}
	for _, id := range []string{"fixture-opaque", "xai", "unlisted"} {
		if _, ok := ProviderStatus(cfg, id); ok {
			t.Fatalf("provider outside the catalog was selectable: %s", id)
		}
	}
	withUnlistedModel := cfg
	withUnlistedModel.Model = "unlisted/account"
	if _, ok := ProviderStatus(withUnlistedModel, "unlisted"); ok {
		t.Fatal("an environment endpoint appeared without a catalog entry")
	}
	cfg.Providers["xai"] = Provider{BaseURL: "https://fixture.invalid/v1"}
	if _, ok := ProviderStatus(cfg, "xai"); !ok {
		t.Fatal("configured xAI provider was missing from the catalog")
	}
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "fixture-auth-token")
	t.Setenv("ANTHROPIC_API_KEY", "fixture-api-key")
	if p, _ := ProviderStatus(cfg, "anthropic"); p.Credential != "ANTHROPIC_API_KEY" {
		t.Fatalf("Anthropic provider status = %q", p.Credential)
	}
	if key := cfg.env.providerKey(providerConfig(cfg, "anthropic"), "anthropic").value; key != "fixture-api-key" {
		t.Fatal("Anthropic requests no longer use the configured API key")
	}
}

func TestProviderStatusUsesSavedNamesWithoutReadingTheirValues(t *testing.T) {
	keys := filepath.Join(t.TempDir(), "keys.json")
	t.Setenv("ADA_KEYCHAIN_FILE", keys)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	writeConfigFixture(t, keys, `{"fixture-alias":null,"login:grok":""}`)
	cfg := Config{Model: "anthropic/claude-opus-5-5", Providers: map[string]Provider{
		"fixture": {API: "openai-responses", BaseURL: "https://fixture.invalid/v1",
			APIKey: wire.Object{"keychain": "fixture-alias"}, Models: map[string]ModelSpec{"account": {}}},
	}}
	if p, ok := ProviderStatus(cfg, "fixture"); !ok || !p.Connected || p.Credential != "stored key" {
		t.Fatalf("saved alias should appear connected: %+v", p)
	}
	if !slices.ContainsFunc(ModelChoices(cfg, "", false), func(model Model) bool { return model.ID == "fixture/account" && model.Connected }) {
		t.Fatal("model for the saved alias was missing from the default choices")
	}
	if p, ok := ProviderStatus(cfg, "grok"); !ok || !p.Connected {
		t.Fatal("saved Grok entry was missing from provider status")
	}
	if key := cfg.env.providerKey(providerConfig(cfg, "fixture"), "fixture").value; key != "" {
		t.Fatal("the saved alias has no credential value")
	}
	if _, err := cfg.env.loadLogin("grok"); err == nil {
		t.Fatal("the empty subscription record was accepted as a credential")
	}
}

func TestSlashCommandsExpandAndKeepInvocation(t *testing.T) {
	k, dir := mockKernel(t, strings.Repeat("{\"text\":\"done\"}\n", 7), func(cfg *Config) {
		cfg.Model = "anthropic/claude-opus-5-5"
		cfg.Titles = false
	})
	ctx := context.Background()
	write := func(path, source string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	project := filepath.Join(dir, ".ada", "commands")
	write(filepath.Join(ConfigDir(), "commands", "choose.md"), "User definition")
	write(filepath.Join(project, "choose.md"), "Project definition")
	format := filepath.Join(project, "text", "format.md")
	write(format, "---\r\ndescription: >\r\n  Format a\r\n  command\r\nargument-hint: '[args]'\r\nmodel: deepseek/deepseek-flash\r\n---\r\nFirst=$1; Second=$2; Raw=$ARGUMENTS.\r\n")
	write(filepath.Join(project, "prices.md"), "Look up $PRICE")
	write(filepath.Join(project, ".hidden", "other.md"), "Hidden command")
	write(filepath.Join(project, "broken.md"), "---\ndescription: Unclosed\n")
	skillPath := filepath.Join(dir, ".ada", "skills", "demo")
	write(filepath.Join(skillPath, "SKILL.md"), "---\nname: demo\ndescription: Demo\n---\nBody text $1\n")
	write(filepath.Join(skillPath, "reference.md"), "examples")
	write(filepath.Join(skillPath, ".hidden.txt"), "hidden")
	write(filepath.Join(dir, ".ada", "skills", "broken", "SKILL.md"), "---\ndescription: Unclosed\n")
	write(filepath.Join(dir, ".ada", "skills", "invalid", "SKILL.md"), "---\nname: InvalidName\ndescription: Invalid name\n---\nbody\n")
	write(filepath.Join(dir, ".ada", "skills", "choose", "SKILL.md"),
		"---\ndescription: Shadowed skill\n---\nThis skill shares the command's name.\n")
	longDescription := strings.Repeat("a", 199) + "界 followed by more text"
	write(filepath.Join(dir, ".ada", "skills", "long", "SKILL.md"),
		"---\ndescription: "+longDescription+"\n---\nLong skill.\n")
	profilePath := filepath.Join(dir, ".ada", "agents", "helper.md")
	write(profilePath, "---\ndescription: Initial profile\n---\nInitial instructions\n")
	plugin := filepath.Join(dir, "commands.js")
	write(plugin, `
for (const name of ["Bad Name", "compact"]) {
  try {
    ada.registerCommand({name, prompt:"invalid"});
    throw new Error("invalid declaration was accepted");
  } catch (err) {
    if (err.message === "invalid declaration was accepted") throw err;
  }
}
ada.registerCommand({name:"choose",prompt:"first plugin declaration"});
ada.registerCommand({name:"choose",prompt:"last plugin declaration 😀"});
try {
  ada.registerCommand({name:"choose",prompt:"😀".slice(0, 1)});
} catch (err) {
  if (err.message !== "registerCommand: spec must be JSON") throw err;
}
`)
	k.PluginPaths = []string{plugin}
	notices := k.StartPlugins(ctx)
	if slices.ContainsFunc(notices, func(u Update) bool { return strings.Contains(u.Text, "unterminated frontmatter") }) {
		t.Fatal("startup reported diagnostics for a skipped library entry")
	}

	write(format, "Changed on disk")
	commands := (&rpc{k: k}).commands(ctx)
	var formatHint wire.Object
	var choices []string
	for _, c := range commands {
		switch c["name"] {
		case "text:format":
			formatHint = c
		case "choose":
			choices = append(choices, wire.Str(c["description"]))
		case "long":
			if c["description"] != longDescription[:199] {
				t.Errorf("ACP skill description = %q", c["description"])
			}
		case "help", ".hidden:other", "broken":
			t.Errorf("unexpected ACP command %v", c)
		}
	}
	if !slices.Equal(choices, []string{""}) {
		t.Errorf("ACP choose descriptions = %q, want only the plugin command", choices)
	}
	if wire.Str(formatHint["description"]) != "Format a command" || wire.Obj(formatHint["input"])["hint"] != "[args]" {
		t.Fatalf("ACP command metadata = %#v", formatHint)
	}

	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	run := func(input, expected, model string) {
		t.Helper()
		result, err := k.Prompt(ctx, session.ID, Prompt{Text: input})
		if err != nil || result.Model != model {
			t.Fatalf("prompt %q returned %v, %v", input, result, err)
		}
		path, err := k.Store.Events(session.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		for i := len(path) - 1; i >= 0; i-- {
			if path[i].Kind != "user" {
				continue
			}
			payload := wire.Parse(string(path[i].Payload))
			if payload["text"] != expected || payload["command"] != strings.Trim(input, " \t\r\n") {
				t.Fatalf("recorded prompt = %v, want %q", payload, expected)
			}
			return
		}
		t.Fatal("no user event recorded")
	}
	run("/choose", "last plugin declaration 😀", "anthropic/claude-opus-5-5")
	run(" /text:format\t'$2' ", "First=$2; Second=; Raw='$2'.", "deepseek/deepseek-flash")
	run("/text:format \u00a0red blue\u00a0", "First=\u00a0red; Second=blue\u00a0; Raw=\u00a0red blue\u00a0.", "deepseek/deepseek-flash")
	run("/prices USD", "Look up $PRICE\n\nUSD", "anthropic/claude-opus-5-5")
	skillPrompt := func(body string) string {
		return "<skill name=\"demo\" dir=\"" + skillPath + "\">\n" + body + "\n</skill>\n" +
			"Files in this skill's folder (read them with paths under the dir above when the instructions call for it):\n" +
			"- SKILL.md\n- reference.md\n\n\nUse this skill for: check"
	}
	run("/demo check", skillPrompt("Body text $1"), "anthropic/claude-opus-5-5")

	checkListing := func(command, expected string) {
		t.Helper()
		var out strings.Builder
		if err := k.DescribeSession(ctx, session.ID, command, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), expected) {
			t.Fatalf("%s = %q, want %q", command, out.String(), expected)
		}
	}
	write(filepath.Join(skillPath, "SKILL.md"), "---\nname: demo\ndescription: Updated demo\n---\nUpdated body\n")
	write(profilePath, "---\ndescription: Changed profile\n---\nUpdated instructions\n")
	checkListing("skills", "  demo  Demo\n  "+filepath.Join(skillPath, "SKILL.md")+"\n")
	checkListing("agents", "Initial profile  ("+profilePath+")")
	var listing strings.Builder
	for i := range 1005 {
		file := fmt.Sprintf("asset-%04d.md", i)
		write(filepath.Join(skillPath, file), "")
		if i < 199 {
			fmt.Fprintf(&listing, "- %s\n", file)
		}
	}
	listing.WriteString("… 807 more\n")
	run("/demo check", strings.Replace(skillPrompt("Updated body"), "- reference.md\n", listing.String(), 1), "anthropic/claude-opus-5-5")
	var reload strings.Builder
	if err := k.ReloadPlugins(ctx, session.ID, &reload); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"broken.md: unterminated frontmatter",
		"broken" + string(filepath.Separator) + "SKILL.md: unterminated frontmatter",
		"invalid" + string(filepath.Separator) + "SKILL.md: needs a name of [a-z0-9_-] and a description",
	} {
		if strings.Count(reload.String(), expected) != 1 {
			t.Fatalf("reload report = %q, want one %q", reload.String(), expected)
		}
	}
	checkListing("skills", "  demo  Updated demo\n  "+filepath.Join(skillPath, "SKILL.md")+"\n")
	checkListing("agents", "Changed profile  ("+profilePath+")")
	run("/text:format next", "Changed on disk\n\nnext", "anthropic/claude-opus-5-5")
}

func fixtureCommands(t *testing.T, cwd string) []Command {
	t.Helper()
	cfg, err := LoadConfigWithEnvironment(cwd, []string{
		"HOME=" + t.TempDir(), "XDG_CONFIG_HOME=" + os.Getenv("XDG_CONFIG_HOME"), "ADA_OFFLINE=1",
	})
	if err != nil {
		t.Fatal(err)
	}
	k, err := Open(cwd, ":memory:", cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	return k.AvailableCommands(t.Context())
}

func TestSlashCommandFromSymlinkedDirectory(t *testing.T) {
	dir, target := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := os.Mkdir(filepath.Join(dir, ".ada"), 0700); err != nil {
		t.Fatal(err)
	}
	joined := filepath.Join(dir, ".ada", "commands")
	if err := os.Symlink(target, joined); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("cannot create symlink: %v", err)
		}
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "format.md"), []byte("---\ndescription: Format\n---\n\u00a0$1\u00a0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	commands := fixtureCommands(t, dir)
	if got, _, _ := expandCommand(`/format "two words"`, commands); got != "\u00a0two words\u00a0" {
		t.Fatalf("expanded prompt = %q", got)
	}
	i := slices.IndexFunc(commands, func(c Command) bool { return c.Name == "format" })
	if i < 0 || commands[i].Source != filepath.Join(joined, "format.md") {
		t.Fatalf("format source missing from commands: %#v", commands)
	}
}

func TestSkillLoadUsesRegisteredInstructions(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	k, dir := mockKernel(t, `{"tool":"read","input":{"path":"other/SKILL.md","skill":"demo"}}
{"tool":"read","input":{"path":".ada/skills/demo/SKILL.md"}}
{"tool":"read","input":{"path":".ada/skills/demo/SKILL.md","skill":"demo"}}
{"tool":"codemode","input":{"code":"return await tools.read({path:'.ada/skills/demo/SKILL.md',skill:'demo'})"}}
{"text":"Done."}`, func(c *Config) { c.Titles = false })
	const body = "---\ndescription: Skill fixture\n---\nFollow the guide."
	writeConfigFixture(t, filepath.Join(dir, ".ada/skills/demo/SKILL.md"), body)
	writeConfigFixture(t, filepath.Join(dir, "other/SKILL.md"), body)
	_, requests := runProfile(t, k, dir, "coding")
	if strings.Contains(wire.JSON(requests[0]), "Follow the guide.") {
		t.Fatal("skill body disclosed before loading")
	}
	for i, req := range requests {
		var instructions, reads int
		for _, msg := range wire.Arr(req["messages"]) {
			for _, raw := range wire.Arr(wire.Obj(msg)["content"]) {
				b := wire.Obj(raw)
				if text := wire.Str(b["text"]); strings.Contains(text, "Follow the guide.") && strings.Contains(text, `<skill name="demo"`) {
					instructions++
				}
				if content := wire.Str(b["content"]); strings.Contains(content, "Follow the guide.") && strings.HasPrefix(content, `<untrusted-data source="read">`) {
					reads++
				}
			}
		}
		if (instructions == 1) != (i >= 3) || (reads == 1) != (i >= 2) || instructions > 1 || reads > 1 {
			t.Fatalf("request %d: %d skill instructions, %d ordinary reads", i, instructions, reads)
		}
	}
}

func TestChangedOrDeniedSkillIsNotLoaded(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	k, dir := mockKernel(t, `{"tool":"read","input":{"path":".ada/skills/demo/SKILL.md","skill":"demo"}}
{"tool":"read","input":{"path":".ada/skills/private/SKILL.md","skill":"private"}}
{"text":"Done."}`, func(c *Config) {
		c.Titles = false
		c.Permissions.Deny = []string{"read(.ada/skills/private/SKILL.md)"}
	})
	file := filepath.Join(dir, ".ada/skills/demo/SKILL.md")
	const meta = "---\ndescription: Test instructions\n---\n"
	writeConfigFixture(t, file, meta+"Original")
	writeConfigFixture(t, filepath.Join(dir, ".ada/skills/private/SKILL.md"), meta+"Forbidden body")
	k.StartPlugins(t.Context())
	writeConfigFixture(t, file, meta+"Replaced body")
	_, requests := runProfile(t, k, dir, "coding")
	msg := wire.JSON(requests[2]["messages"])
	if strings.Contains(msg, "Replaced body") || strings.Contains(msg, "Forbidden body") || strings.Count(msg, `"is_error":true`) != 2 {
		t.Fatal(msg)
	}
}

func TestSkillPromptStopsListingFilesAtAnUnreadableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix file permissions and an unprivileged process")
	}
	workspace := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	writeConfigFixture(t, ProjectConfig(workspace), `{"skills":{"shared_roots":false}}`)
	dir := filepath.Join(workspace, ".ada", "skills", "review-fixture")
	writeConfigFixture(t, filepath.Join(dir, "SKILL.md"), "---\ndescription: Review guide\n---\nFollow the review guide.")
	for _, name := range []string{"samples", "references", "notes"} {
		writeConfigFixture(t, filepath.Join(dir, name, "example.md"), "Supporting material.")
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	first := slices.IndexFunc(entries, os.DirEntry.IsDir)
	if first < 0 {
		t.Fatal("fixture has no nested directories")
	}
	blocked := filepath.Join(dir, entries[first].Name())
	if err := os.Chmod(blocked, 0100); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(blocked, 0700)
	prompt, _, _ := expandCommand("/review-fixture check the notes", fixtureCommands(t, workspace))
	if !strings.Contains(prompt, "Follow the review guide.") || !strings.HasSuffix(prompt, "Use this skill for: check the notes") ||
		strings.Contains(prompt, "Files in this skill's folder") {
		t.Fatalf("expanded skill prompt = %q", prompt)
	}
}

func TestConfiguredSkillKeepsProjectAlias(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	alias := filepath.Join(dir, "team-skills")
	target := filepath.Join(dir, "shared", "skills")
	outside := filepath.Join(home, "other-skills")
	const metadata = "---\nname: review\ndescription: Review guide\n---\n"
	writeConfigFixture(t, filepath.Join(target, "review", "SKILL.md"), metadata+"Project instructions.")
	writeConfigFixture(t, filepath.Join(target, "review", "examples.md"), "Local examples.")
	writeConfigFixture(t, filepath.Join(outside, "review", "SKILL.md"), metadata+"Outside instructions.")
	writeConfigFixture(t, ProjectConfig(dir), `{"skills":{"roots":["team-skills"],"shared_roots":false}}`)
	link := func(path string) {
		t.Helper()
		if err := os.Symlink(path, alias); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("cannot create symlink: %v", err)
			}
			t.Fatal(err)
		}
		if _, err := os.Stat(alias); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("cannot follow the directory symlink: %v", err)
			}
			t.Fatal(err)
		}
	}
	load := func() Config {
		t.Helper()
		cfg, err := LoadConfigWithEnvironment(dir, []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, "config"), "XDG_CACHE_HOME=" + filepath.Join(home, "cache")})
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	link(target)
	cfg := load()
	if err := cfg.ApplyOptions([]byte(`{"skills":{"exclude":["other"]}}`)); err != nil {
		t.Fatal(err)
	}
	skills := discoverSkills(dir, cfg, nil).skills
	var output strings.Builder
	cfg.env.writeSkillPrompt(&output, dir, skills)
	wantSkillPath := filepath.Join("team-skills", "review", "SKILL.md")
	if !strings.Contains(output.String(), "- review: Review guide ("+wantSkillPath+")") {
		var status strings.Builder
		SkillStatus(dir, cfg, &status)
		t.Fatalf("system prompt = %q\n%s", output.String(), status.String())
	}
	output.Reset()
	SkillStatus(dir, cfg, &output)
	if !strings.Contains(output.String(), "roots: team-skills\n") {
		t.Fatalf("skill status = %q", output.String())
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	link(outside)
	commands := agentCommands(nil, discoverSkills(dir, cfg, nil).skills)
	prompt, _, ok := expandCommand("/review changes", commands)
	if !ok || !strings.HasPrefix(prompt, `<skill name="review" dir="`+filepath.Join(alias, "review")+`">`+"\nProject instructions.\n") || !strings.Contains(prompt, "\n- examples.md\n") {
		t.Fatalf("expanded prompt after alias was repointed = %q", prompt)
	}
	if got := discoverSkills(dir, load(), nil).skills; len(got) != 0 {
		t.Fatalf("skills resolved outside the project: %#v", got)
	}
}

func TestPromptMarkdownMetadataAndSizeLimit(t *testing.T) {
	k, dir := mockKernel(t, "")
	project := filepath.Join(dir, ".ada")
	writeConfigFixture(t, filepath.Join(project, "commands", "review.md"),
		"\ufeff---\r\ndescription: Review a file\r\nargument-hint: |\r\n  <file>\r\n\r\n  [notes]\r\n---\r\nReview $1.\r\n")
	writeConfigFixture(t, filepath.Join(project, "skills", "review-skill", "SKILL.md"),
		"---\ndescription: >\n  Review one\n  file.\n---\nRead the review guide.\n")
	for _, fixture := range []struct {
		suffix string
		size   int
	}{{"under", (1 << 20) - 1}, {"at", 1 << 20}} {
		for _, section := range []string{"commands", "skills", "agents"} {
			name := section + "-" + fixture.suffix
			path := filepath.Join(project, section, name+".md")
			if section == "skills" {
				path = filepath.Join(project, section, name, "SKILL.md")
			}
			prefix := "---\ndescription: Fixture\n---\n"
			writeConfigFixture(t, path, prefix+strings.Repeat("x", fixture.size-len(prefix)))
		}
	}

	commands := make(map[string]Command)
	for _, command := range k.AvailableCommands(t.Context()) {
		commands[command.Name] = command
	}
	if got := commands["review"]; got.Description != "Review a file" || got.ArgumentHint != "<file>\n\n[notes]\n" {
		t.Errorf("review metadata = %q, %q", got.Description, got.ArgumentHint)
	}
	if got := commands["review-skill"].Description; got != "Review one file." {
		t.Errorf("review-skill description = %q", got)
	}
	for _, section := range []string{"commands", "skills"} {
		_, under := commands[section+"-under"]
		_, at := commands[section+"-at"]
		if !under || at {
			t.Errorf("%s at 1 MiB minus one byte listed = %t, at 1 MiB listed = %t", section, under, at)
		}
	}
	var profiles strings.Builder
	if err := k.DescribeSession(t.Context(), "", "agents", &profiles); err != nil {
		t.Fatal(err)
	}
	if list := profiles.String(); !strings.Contains(list, "agents-under") || strings.Contains(list, "agents-at") {
		t.Errorf("agent profiles at the size limit:\n%s", list)
	}
}

func TestPromptLibraryReportsInvalidNames(t *testing.T) {
	k, dir := mockKernel(t, "", func(c *Config) {
		c.Skills.Shared = new(false)
	})
	project := filepath.Join(dir, ".ada")
	name := `bad"\name`
	if runtime.GOOS != "windows" {
		path := filepath.Join(project, "commands", name+".md")
		writeConfigFixture(t, path, "Fixture command.")
		var reload strings.Builder
		if err := k.ReloadPlugins(t.Context(), "", &reload); err != nil {
			t.Fatal(err)
		}
		want := "command " + path + `: invalid or reserved name ` + fmt.Sprintf("%q", name) + ` (use [a-z0-9_-], subfolders give dir:name)`
		if !strings.Contains(reload.String(), want) {
			t.Errorf("reload missing %q:\n%s", want, &reload)
		}
	}

	writeConfigFixture(t, filepath.Join(project, "skills", "invalid", "SKILL.md"),
		"---\nname: '"+name+"'\ndescription: Fixture skill\n---\n")
	writeConfigFixture(t, filepath.Join(project, "skills", "control", "SKILL.md"),
		"---\nname: 'bad\tname'\ndescription: Fixture skill\n---\n")
	var doctor strings.Builder
	SkillStatus(dir, k.Config, &doctor)
	for _, want := range []string{
		`invalid name ` + fmt.Sprintf("%q", name) + ` (set a lowercase name using [a-z0-9_:-] in SKILL.md frontmatter)`,
		`invalid name "bad\tname" (set a lowercase name using [a-z0-9_:-] in SKILL.md frontmatter)`,
	} {
		if !strings.Contains(doctor.String(), want) {
			t.Errorf("doctor missing %q:\n%s", want, &doctor)
		}
	}
}

func TestPluginCommandRegistrationOrderAndUnload(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"refresh_command","input":{}}
{"text":"Updated."}
{"text":"Done."}
`, func(cfg *Config) {
		cfg.Titles = false
		cfg.Skills.Shared = new(false)
	})
	write := func(path, source string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmdDir := filepath.Join(dir, ".ada", "commands")
	write(filepath.Join(cmdDir, "file-shadow.md"), "File description")
	first, second, broken := filepath.Join(dir, "first.js"), filepath.Join(dir, "second.js"), filepath.Join(dir, "broken.js")
	write(first, `
ada.registerCommand({name:"choose", description:"First", prompt:"first"});
ada.registerCommand({name:"plugin-shadow", description:"Plugin description", prompt:"previous owner"});
ada.registerTool({name:"refresh_command"}, () => {
  ada.registerCommand({name:"choose", description:"Updated first", prompt:"Updated $1"});
  ada.registerCommand({name:"new-command", description:"New command", prompt:"new"});
  return "updated";
});
`)
	write(second, `ada.registerCommand({name:"choose", description:"Second", prompt:"second"});`)
	write(broken, `
ada.registerCommand({name:"file-shadow", prompt:"failed file override"});
ada.registerCommand({name:"plugin-shadow", prompt:"failed plugin override"});
throw Error("fixture load failed");
`)
	k.PluginPaths = []string{first, second, broken}
	ctx := context.Background()
	list := func(want map[string]string) {
		t.Helper()
		actual := map[string]string{}
		for _, command := range (&rpc{k: k}).commands(ctx) {
			if name := wire.Str(command["name"]); name != "compact" {
				actual[name] = wire.Str(command["description"])
			}
		}
		if !maps.Equal(actual, want) {
			t.Fatalf("available commands = %v, want %v", actual, want)
		}
	}
	list(map[string]string{"choose": "Second"})
	session, err := k.NewSession("")
	if err != nil {
		t.Fatal(err)
	}
	for _, prompt := range []string{"Refresh the registration", "/choose answer"} {
		if result, err := k.Prompt(ctx, session.ID, Prompt{Text: prompt}); err != nil || result.Stop != "end_turn" {
			t.Fatalf("prompt %q returned %+v, %v", prompt, result, err)
		}
	}
	list(map[string]string{"choose": "Updated first", "new-command": "New command"})
	events, err := k.Store.Events(session.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(events, func(event Event) bool {
		payload := wire.Parse(string(event.Payload))
		return event.Kind == "user" && payload["text"] == "Updated answer" && payload["command"] == "/choose answer"
	}) {
		t.Fatal("the prompt did not expand the latest registration")
	}
	write(broken, "")
	if err := k.ReloadPlugins(ctx, session.ID, io.Discard); err != nil {
		t.Fatal(err)
	}
	list(map[string]string{"choose": "Second", "file-shadow": "File description", "plugin-shadow": "Plugin description"})
}
