package ada

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func (k *Kernel) Doctor(ctx context.Context, dbPath string, out io.Writer) error {
	c := k.Config
	_ = c.applyCatalog()
	ref := mockFallbackRef
	fallback := c.usesMockFallback(c.Model)
	if !fallback {
		var ok bool
		ref, ok = resolveModel(c, c.Model)
		if !ok {
			return fmt.Errorf("unknown model %q (try `ada models`, or use provider/model)", c.Model)
		}
		c.Model = ref
	}
	provider, model := SplitModel(ref)
	p, meta := c.modelEndpoint(provider, model, fallback)
	binary, _ := c.env.sandboxHelper()
	var sqlite string
	if err := k.Store.db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&sqlite); err != nil {
		return err
	}
	moejs := ""
	if build, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range build.Deps {
			if dep.Path == "github.com/MoeForge/moejs" {
				moejs = dep.Version
				break
			}
		}
	}
	shell, _, _ := c.env.shellLine("")
	network := "off"
	if c.Network {
		network = "on"
	}
	sandbox := SandboxDescription()
	effort := cmp.Or(meta.ReasoningEffort(c.Effort), "n/a")
	credential, logins := k.doctorCredentials(c, p, provider, meta)
	endpoint := c.env.redact(k.llm.secrets.redact(p.BaseURL))
	fmt.Fprintf(out, "ada         %s\nbinary      %s\nmoejs       %s\nsqlite      %s\nstore       %s\nshell       %s\n", Version, binary, moejs, sqlite, dbPath, shell)
	fmt.Fprintf(out, "sandbox     %s (mode %s, network %s)\npermission  %s\n", sandbox, c.Sandbox, network, c.PermissionMode)
	fmt.Fprintf(out, "model       %s · %s · effort %s\nendpoint    %s\n", c.Model, p.API, effort, endpoint)
	fmt.Fprintf(out, "credential  %s\n", credential)

	var keys []string
	count := 0
	ids := providerIDs(c)
	for _, id := range ids {
		count += len(providerConfig(c, id).Models)
	}
	for _, id := range []string{"anthropic", "openai", "google", "opencode", "openrouter", "xai", "groq", "deepseek", "mistral"} {
		for _, env := range providerEnvs(providerConfig(c, id)) {
			if c.env.get(env) != "" {
				keys = append(keys, id+"("+env+")")
				break
			}
		}
	}
	where := "built-in only; `ada models --refresh` for the full catalog"
	if age, ok := c.env.modelCatalogAge(); ok {
		where = "catalog cache, " + doctorCatalogAge(age) + " old"
	}
	fmt.Fprintf(out, "catalog     %d models in %d providers (%s)\n", count, len(ids), where)
	if len(keys) == 0 {
		keys = []string{"none in env"}
	}
	if len(logins) == 0 {
		logins = []string{"none (`ada login codex|grok`)"}
	}
	fmt.Fprintf(out, "keys found  %s\nlogins      %s\n", strings.Join(keys, " "), strings.Join(logins, " "))
	fmt.Fprintf(out, "secrets     %d value(s) tracked for redaction\n", k.llm.secrets.count(c.env))

	SkillStatus(k.CWD, c, out)
	mcpServers, err := k.mcpConfig.forProject(k.CWD)
	if err != nil {
		fmt.Fprintln(out, "plugins     not started: "+Redact(err.Error()))
		return nil
	}
	s := Scope{
		Session: Session{CWD: k.CWD}, Config: c, replay: k.llm.replay != nil, state: &scopeState{tools: map[string]wire.Tool{}},
	}
	k.loadPlugins(ctx, &s)
	fmt.Fprintf(out, "plugins     %d loaded\n", len(s.plugins()))
	for _, plugin := range s.plugins() {
		fmt.Fprintf(out, "            %s (%s)\n", plugin.Name, Redact(plugin.Path))
	}
	fmt.Fprintf(out, "mcp         %d server(s) configured\n", len(mcpServers))
	for _, server := range mcpServers {
		fmt.Fprintf(out, "            %s: %s\n", server.name, Redact(server.Config.Command))
	}
	return nil
}

func (k *Kernel) doctorCredentials(c Config, p Provider, provider string, model ModelSpec) (string, []string) {
	reader := c.env.readSecrets()
	saved := reader.storedSecretSet(subscriptionKeyNames())
	var credential string
	var logins []string
	for _, id := range subscriptionNames {
		listed := saved["login:"+id]
		var login Login
		var err error
		if provider == id || (!listed && runtime.GOOS == "darwin" && !reader.fileOnly) {
			var found bool
			login, found, err = reader.subscriptionRecord(id)
			listed = listed || found
		}
		interaction := errors.Is(err, errKeychainInteraction)
		switch {
		case interaction:
			logins = append(logins, id+" ("+errKeychainInteraction.Error()+")")
		case listed:
			logins = append(logins, id)
		}
		if provider != id {
			continue
		}
		switch {
		case interaction:
			credential = "unavailable: " + loginError(id, err).Error()
		case err != nil:
			credential = "missing: " + loginError(id, err).Error()
		default:
			k.llm.secrets.addLogin(id, login)
			credential = "ada login " + id
		}
	}
	if credential != "" {
		return credential, logins
	}
	if key := c.env.resolveProviderKey(p, provider, reader.get); key.value != "" {
		k.llm.secrets.addProvider(provider, key)
		if key.source == "stored key" {
			return "keychain", logins
		}
		return key.source, logins
	}
	if key := keylessModelCredential(p, provider, model); key.value != "" {
		return key.source, logins
	}
	return "missing: " + missingModelCredential(p, provider).Error(), logins
}

func doctorCatalogAge(age time.Duration) string {
	seconds := int64(max(0, age) / time.Second)
	switch {
	case seconds >= 86400:
		return fmt.Sprintf("%dd%dh", seconds/86400, seconds%86400/3600)
	case seconds >= 3600:
		return fmt.Sprintf("%dh%dm", seconds/3600, seconds%3600/60)
	case seconds >= 60:
		return fmt.Sprintf("%dm%ds", seconds/60, seconds%60)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}
