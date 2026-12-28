package ada

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

type Diagnostic struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion,omitempty"`
}

type Diagnostics struct {
	Version string       `json:"version"`
	Status  string       `json:"status"`
	Checks  []Diagnostic `json:"checks"`
}

func (d Diagnostics) WriteText(out io.Writer) error {
	for _, check := range d.Checks {
		if _, err := fmt.Fprintln(out, check.Message); err != nil {
			return err
		}
	}
	return nil
}

func (k *Kernel) Doctor(ctx context.Context, dbPath string, out io.Writer) error {
	d, _ := k.Diagnose(ctx, dbPath, nil, false)
	return d.WriteText(out)
}

func (k *Kernel) Diagnose(ctx context.Context, dbPath string, areas []string, deep bool) (Diagnostics, error) {
	all := []string{"runtime", "sessions", "sandbox", "models", "skills", "plugins", "mcp"}
	if len(areas) == 0 {
		areas = all
	}
	report := Diagnostics{Version: Version, Status: "ok"}
	for _, name := range areas {
		if !slices.Contains(all, name) {
			return Diagnostics{}, fmt.Errorf("unknown doctor area %q (choose %s)", name, strings.Join(all, ", "))
		}
	}
	for _, name := range all {
		if !slices.Contains(areas, name) {
			continue
		}
		d := Diagnostic{Name: name, Status: "ok"}
		var out strings.Builder
		if err := k.checkArea(ctx, &d, dbPath, deep, &out); err != nil {
			d.Status = "error"
			fmt.Fprintf(&out, "%-11s %s\n", name, err)
		}
		if d.Status != "ok" && d.Suggestion == "" {
			d.Suggestion = map[string]string{
				"sessions": "Check the database path and file permissions.",
				"sandbox":  "Check sandbox availability and the configured mode.",
				"models":   "Check the selected model with ada models.",
				"skills":   "Check SKILL.md and the listed skill directories.",
				"plugins":  "Check the configured plugin paths and startup errors.",
				"mcp":      "Check mcp.json, server commands and required credentials.",
			}[name]
		}
		d.Suggestion = k.Config.Redact(d.Suggestion)
		d.Message = k.Config.Redact(strings.TrimSuffix(out.String(), "\n"))
		if d.Status == "error" || report.Status == "ok" {
			report.Status = d.Status
		}
		report.Checks = append(report.Checks, d)
	}
	return report, nil
}

// A standard API version helps diagnose provider routing. Custom paths can contain credentials.
var modelVersionPath = regexp.MustCompile(`^/v[0-9]+(alpha|beta)?/?$`)

func diagnosticModelURL(value string) string {
	if value == "" {
		return ""
	}
	if u, err := url.Parse(value); err == nil && modelVersionPath.MatchString(u.EscapedPath()) {
		return diagnosticURL(value) + u.Path
	}
	return diagnosticURL(value)
}

func (k *Kernel) checkArea(ctx context.Context, d *Diagnostic, dbPath string, deep bool, out io.Writer) error {
	c := k.Config
	switch d.Name {
	case "runtime":
		binary, _ := c.env.sandboxHelper()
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

		fmt.Fprintf(out, "ada         %s\nbinary      %s\nmoejs       %s\nshell       %s\n", Version, binary, moejs, shell)
	case "sessions":
		store := k.Store
		if store.ephemeral && dbPath != "" && dbPath != ":memory:" {
			var err error
			store, err = OpenStore(dbPath)
			if err != nil {
				return err
			}
			defer store.Close()
		}
		var sqlite string
		if err := store.db.QueryRowContext(ctx, "SELECT sqlite_version()").Scan(&sqlite); err != nil {
			return err
		}

		fmt.Fprintf(out, "sqlite      %s\nstore       %s\n", sqlite, dbPath)
		if deep {
			var result string
			if err := store.db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
				return err
			}
			if result != "ok" {
				return errors.New(result)
			}
		}
	case "sandbox":
		network := "off"
		if c.Network {
			network = "on"
		}
		sandbox := SandboxDescription()

		fmt.Fprintf(out, "sandbox     %s (mode %s, network %s)\npermission  %s\n", sandbox, c.Sandbox, network, c.PermissionMode)

		_, err := c.sandboxPolicy()
		return err
	case "models":
		if deep && !c.HasMockScript() {
			if _, err := c.SetModel(ctx, c.Model); err != nil {
				return err
			}
		}
		_ = c.applyCatalog()
		ref := mockFallbackRef
		fallback := c.usesMockFallback(c.Model)
		if !fallback {
			if err := c.CheckLocalModel(); err != nil {
				return err
			}
			ref = c.Model
		}
		provider, model := SplitModel(ref)
		p, meta := c.modelEndpoint(provider, model, fallback)

		effort := cmp.Or(meta.ReasoningEffort(c.Effort), "n/a")
		credential, logins := k.doctorCredentials(c, &p, provider, meta)
		endpoint := c.env.redact(k.llm.secrets.redact(diagnosticModelURL(p.BaseURL)))

		fmt.Fprintf(out, "model       %s · %s · effort %s\nendpoint    %s\n", c.Model, p.API, effort, endpoint)
		fmt.Fprintf(out, "credential  %s\n", credential)

		var keys []string
		count := 0
		ids := providerIDs(c)
		for _, id := range ids {
			count += len(providerConfig(c, id).Models)
		}
		for _, id := range defaults.Diagnostics {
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
			logins = []string{"none (`ada login " + strings.Join(subscriptionNames, "|") + "`)"}
		}
		fmt.Fprintf(out, "keys found  %s\nlogins      %s\n", strings.Join(keys, " "), strings.Join(logins, " "))
		fmt.Fprintf(out, "secrets     %d value(s) tracked for redaction\n", k.llm.secrets.count(c.env))

		if strings.HasPrefix(credential, "missing:") {
			d.Status = "warning"
			if deep {
				d.Status = "error"
			}
			d.Suggestion = strings.TrimPrefix(credential, "missing: ")
		}
	case "skills":
		if SkillStatus(k.CWD, c, out) > 0 {
			d.Status = "warning"
		}
	case "plugins":
		if !deep {
			count := 0
			if !k.DisablePlugins {
				for _, file := range k.pluginFiles(k.CWD) {
					if file.enabled(c.Plugins[plane.PluginName(file.path)]) {
						count++
					}
				}
			}
			fmt.Fprintf(out, "plugins     %d configured\n", count)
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

		if set := s.pluginSet(); set != nil && set.failed > 0 {
			return fmt.Errorf("%d failed to load", set.failed)
		}
	case "mcp":
		mcpServers, err := k.mcpConfig.forProject(k.CWD)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "mcp         %d server(s) configured\n", len(mcpServers))
		for _, server := range mcpServers {
			target := server.Config.Command
			if server.Config.URL != "" {
				target = diagnosticURL(server.Config.URL)
			}
			fmt.Fprintf(out, "            %s: %s\n", server.name, c.Redact(target))
		}

		if deep {
			s := Scope{Session: Session{CWD: k.CWD}, Config: c}
			var failures []error
			for _, server := range mcpServers {
				probe, cancel := context.WithTimeout(ctx, mcpReadTimeout)
				_, err := k.refreshMCPTools(probe, s, server)
				cancel()
				if err != nil {
					message := c.env.mcpRedactor(server.name, server.rpcServer)(err.Error())
					if server.Config.URL != "" {
						// HTTP errors may include the request URL or echo arbitrary server content.
						message = "HTTP connection or initialization failed"
						if errors.Is(err, context.DeadlineExceeded) {
							message = "HTTP request timed out"
						}
					}
					failures = append(failures, fmt.Errorf("%s: %s", server.name, message))
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			return errors.Join(failures...)
		}
	}
	return nil
}

func (k *Kernel) doctorCredentials(c Config, p *Provider, provider string, model ModelSpec) (string, []string) {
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
			if IsGatewayLogin(id) {
				p.BaseURL = login.BaseURL
			}
			k.llm.secrets.addLogin(id, login)
			credential = "ada login " + id
		}
	}
	if credential != "" {
		return credential, logins
	}
	if key := c.env.resolveProviderKey(*p, provider, reader.get); key.value != "" {
		k.llm.secrets.addProvider(provider, key)
		if key.source == "stored key" {
			return "keychain", logins
		}
		return key.source, logins
	}
	if key := keylessModelCredential(*p, provider, model); key.value != "" {
		return key.source, logins
	}
	return "missing: " + missingModelCredential(*p, provider).Error(), logins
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
