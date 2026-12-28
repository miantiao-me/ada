package ada

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestConfigLayerReportsItsOwnErrors(t *testing.T) {
	for _, tc := range []struct {
		name, user, project, saved, file, message string
	}{
		{"invalid user is checked before project", `{"permission_mode":"invalid"}`, `{"permission_mode":"ask"}`, "", "user", `unknown permission_mode "invalid"`},
		{"invalid project is checked before applying restrictions", `{"permission_mode":"read-only"}`, `{"permission_mode":"invalid"}`, "", "project", `unknown permission_mode "invalid"`},
		{"invalid sandbox is checked before preserving the user's sandbox", `{"sandbox":"require"}`, `{"sandbox":"invalid"}`, "", "project", `unknown sandbox mode "invalid"`},
		{"invalid project is checked before saved settings", "{}", `{"prompt_cache":"invalid"}`, `{"prompt_cache":"off"}`, "project", `prompt_cache must be 5m, 1h or off (got "invalid")`},
		{"invalid saved settings", "{}", "{}", `{"sandbox":"invalid"}`, "saved", `unknown sandbox mode "invalid"`},
		{"non-object user document", "null", "{}", "", "user", "config must be an object"},
		{"malformed project JSON", "{}", "{invalid", "", "project", "invalid JSON"},
		{"duplicate config keys", `{"fast":true,"fast":false}`, "{}", "", "user", "invalid JSON"},
		{"duplicate escaped keys", "{}", `{"plugins":{"demo":{"options":{"a":1,"\u0061":2}}}}`, "", "project", "invalid JSON"},
		{"duplicate keys in a saved project", "{}", "{}", `{"max_steps":10,"max_steps":20}`, "saved", "invalid JSON"},
		{"lone UTF-16 surrogate", "{}", `{"description":"\ud800"}`, "", "project", "invalid JSON"},
		{"null plugin settings", `{"plugins":{"demo":null}}`, "{}", "", "user", "plugins.demo must be an object"},
		{"null plugin host", "{}", `{"plugins":{"demo":{"net":[null]}}}`, "", "project", "plugins.demo.net must be a list of hosts"},
		{"two references to one secret", "{}", `{"plugins":{"demo":{"secrets":{"token":{"env":"VAR","keychain":"demo"}}}}}`, "", "project",
			`plugins.demo.secrets.token must be {"env": "VAR"} or {"keychain": "name"} (stored with ada secret set); plaintext secrets are not allowed`},
		{"invalid secret name", `{"plugins":{"demo":{"secrets":{"a b":{"env":"VAR"}}}}}`, "{}", "", "user",
			`plugins.demo.secrets: invalid name "a b" (use [A-Za-z0-9_.-])`},
		{"null skill flag", `{"skills":{"shared_roots":null}}`, "{}", "", "user", "skills.shared_roots must be true or false"},
		{"first invalid hook in source order", `{"hooks":{"stop":null,"before_tool":null}}`, "{}", "", "user", "hooks.stop must be a list"},
		{"empty saved exclusion", "{}", "{}", `{"skills":{"exclude":[""]}}`, "saved", "skills.exclude must be a list of skill names"},
		{"invalid permission rule", "{}", `{"permissions":{"deny":["invalid rule"]}}`, "", "project", `invalid permission rule "invalid rule" (use tool or tool(pattern))`},
		{"null budget", `{"budget_usd":null}`, "{}", "", "user", "budget_usd must be a number"},
		{"null subagents", "{}", `{"subagents":null}`, "", "project", `subagents must be true, false or "explicit"`},
		{"null permission rule", `{"permissions":{"ask":[null]}}`, "{}", "", "user", `invalid permission rule "permission rules must be strings" (use tool or tool(pattern))`},
		{"null auto mode", "{}", "{}", `{"auto_mode":null}`, "saved", "auto_mode must be an object"},
		{"null auto policy line", "{}", "{}", `{"auto_mode":{"allow":[null]}}`, "saved", "auto_mode.allow must be a list of strings"},
		{"null private DNS flag", "{}", `{"web_fetch":{"allow_private_dns":null}}`, "", "project", `web_fetch must be {"allow_private_dns": true|false}`},
		{"SearXNG URL is not inherited", `{"web_search":{"provider":"searxng","url":"https://search.example.test"}}`,
			`{"web_search":{"provider":"searxng"}}`, "", "project", `web_search must be {"provider": brave|tavily|exa|searxng|duckduckgo, "url", "api_key": {"env"|"keychain": ...}} (searxng needs url)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configHome, cwd := t.TempDir(), t.TempDir()
			user := filepath.Join(configHome, "ada", "config.json")
			project := ProjectConfig(cwd)
			saved := filepath.Join(configHome, "ada", "projects.json")
			writeConfigFixture(t, user, tc.user)
			writeConfigFixture(t, project, tc.project)
			if tc.saved != "" {
				doc, err := json.Marshal(map[string]json.RawMessage{cwd: json.RawMessage(tc.saved)})
				if err != nil {
					t.Fatal(err)
				}
				writeConfigFixture(t, saved, string(doc))
			}
			path := map[string]string{"user": user, "project": project, "saved": saved}[tc.file]
			_, err := LoadConfigWithEnvironment(cwd, []string{"XDG_CONFIG_HOME=" + configHome})
			if err == nil || err.Error() != path+": "+tc.message {
				t.Fatalf("expected %s: %s, got %v", path, tc.message, err)
			}
		})
	}
}

func TestStartupLoadsConfigLayersBelowFourMiB(t *testing.T) {
	configHome, cwd := t.TempDir(), t.TempDir()
	fixture := `{"effort":"low"}`
	saved, err := json.Marshal(map[string]json.RawMessage{cwd: json.RawMessage(fixture)})
	if err != nil {
		t.Fatal(err)
	}
	for _, layer := range []struct {
		name, path, document string
	}{
		{"user", filepath.Join(configHome, "ada", "config.json"), fixture},
		{"workspace", ProjectConfig(cwd), fixture},
		{"saved workspace", filepath.Join(configHome, "ada", "projects.json"), string(saved)},
	} {
		t.Run(layer.name, func(t *testing.T) {
			t.Cleanup(func() { _ = os.Remove(layer.path) })
			for _, check := range []struct {
				size   int
				effort string
			}{
				{maxConfigFileBytes, "low"},
				{maxConfigFileBytes + 1, "high"},
			} {
				writeConfigFixture(t, layer.path, layer.document+strings.Repeat(" ", check.size-len(layer.document)))
				cfg, err := LoadConfigWithEnvironment(cwd, []string{"XDG_CONFIG_HOME=" + configHome})
				if err != nil || cfg.Effort != check.effort {
					t.Fatalf("%d-byte config: effort = %q, error = %v, want %q", check.size, cfg.Effort, err, check.effort)
				}
			}
		})
	}
}

func TestSavingSettingsPreservesConfigAtSizeLimit(t *testing.T) {
	configHome, cwd := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	path := filepath.Join(configHome, "ada", "config.json")
	const small = `{"effort":"low"}`
	large := small + strings.Repeat(" ", maxConfigFileBytes+1-len(small))
	for _, check := range []struct {
		name, document, value string
	}{
		{"existing file exceeds limit", large, "high"},
		{"updated file would exceed limit", small, strings.Repeat("a", maxConfigFileBytes)},
	} {
		t.Run(check.name, func(t *testing.T) {
			writeConfigFixture(t, path, check.document)
			if _, err := SaveSettingPath(cwd, "effort", check.value); !errors.Is(err, errFileTooBig) {
				t.Fatalf("save error = %v, want FileTooBig", err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != check.document {
				t.Fatalf("config changed after failed save, read error = %v", err)
			}
		})
	}
}

func TestUserConfigFollowsSymlinkBeforeParentComponent(t *testing.T) {
	dir := t.TempDir()
	workspace := filepath.Join(dir, "workspace")
	realHome := filepath.Join(dir, "target", "settings")
	anchor := filepath.Join(dir, "target", "anchor")
	if err := os.MkdirAll(anchor, 0700); err != nil {
		t.Fatal(err)
	}
	const otherSettings = `{"effort":"medium"}`
	otherConfig := filepath.Join(workspace, "settings", "ada", "config.json")
	writeConfigFixture(t, otherConfig, otherSettings)
	alias := filepath.Join(workspace, "alias")
	if err := os.Symlink(anchor, alias); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("cannot create directory symlink: %v", err)
		}
		t.Fatal(err)
	}
	sep := string(filepath.Separator)
	configHome := alias + sep + ".." + sep + "settings" + sep + "."
	t.Setenv("XDG_CONFIG_HOME", configHome)
	if _, err := SaveSettingPath(workspace, "effort", "low"); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(workspace)
	if err != nil || cfg.Effort != "low" {
		t.Fatalf("effort = %q, error = %v", cfg.Effort, err)
	}
	saved, err := os.ReadFile(filepath.Join(realHome, "ada", "config.json"))
	if err != nil || !strings.Contains(string(saved), `"effort": "low"`) {
		t.Fatalf("saved settings = %q, error = %v", saved, err)
	}
	untouched, err := os.ReadFile(otherConfig)
	if err != nil || string(untouched) != otherSettings {
		t.Fatalf("other settings = %q, error = %v", untouched, err)
	}
}

func TestExtensionSettingsRespectLayerTrust(t *testing.T) {
	configHome, cwd := t.TempDir(), t.TempDir()
	writeConfigFixture(t, filepath.Join(configHome, "ada", "config.json"), `{
		"plugins":{"demo":{"enabled":false, "options":{"base":true,"counter":1},
			"net":["base.example.test"], "secrets":{"token":{"env":"BASE_TEST_KEY","prefix":"Bearer "}}}},
		"skills":{"shared_roots":false, "exclude":["keep","keep","\ud83d\ude80"]}
	}`)
	writeConfigFixture(t, ProjectConfig(cwd), `{
		"plugins":{"demo":{"enabled":true, "options":{"counter":1e999},
			"net":["ignored.example.test"], "secrets":{"token":{"env":"IGNORED_TEST_KEY"}}}},
		"skills":{"shared_roots":true, "exclude":["keep","show"]}
	}`)
	cfg, err := LoadConfigWithEnvironment(cwd, []string{"XDG_CONFIG_HOME=" + configHome})
	if err != nil {
		t.Fatal(err)
	}
	plugin := cfg.Plugins["demo"]
	if plugin.Enabled == nil || !*plugin.Enabled || plugin.Options["base"] != true || plugin.Options["counter"] != json.Number("1e999") ||
		!slices.Equal(plugin.Net, []string{"base.example.test"}) || plugin.Secrets["token"] != (PluginSecret{Env: "BASE_TEST_KEY", Prefix: "Bearer "}) {
		t.Fatalf("plugin settings = %+v", plugin)
	}
	if cfg.Skills.Shared == nil || *cfg.Skills.Shared || !slices.Equal(cfg.Skills.Exclude, []string{"keep", "🚀", "show"}) {
		t.Fatalf("skill settings = %+v", cfg.Skills)
	}
	if err := cfg.ApplyOptions([]byte(`{"plugins":{"demo":{"secrets":{"token":{"keychain":"override-test-key"}}}},
		"skills":{"shared_roots":true, "exclude":["keep","extra"]}}`)); err != nil {
		t.Fatal(err)
	}
	if cfg.Plugins["demo"].Secrets["token"] != (PluginSecret{Keychain: "override-test-key"}) ||
		!*cfg.Skills.Shared || !slices.Equal(cfg.Skills.Exclude, []string{"keep", "🚀", "show", "extra"}) {
		t.Fatalf("trusted options did not apply: %+v, %+v", cfg.Plugins["demo"], cfg.Skills)
	}
}

func TestConfigFieldTypesAndSearchReplacement(t *testing.T) {
	configHome, cwd := t.TempDir(), t.TempDir()
	writeConfigFixture(t, filepath.Join(configHome, "ada", "config.json"), `{
		"model":"anthropic/claude-opus-5-5", "effort":"low", "fast":true,
		"codemode_timeout_ms":10000, "subagent_max_depth":2,
		"write_roots":[null,"scratch",73],
		"auto_mode":{"model":"anthropic/claude-sonnet-5-5","deny":["Keep the workspace private."]},
		"web_search":{"provider":"searxng","url":"https://search.example.test","api_key":{"env":"SEARCH_TEST_KEY"}}
	}`)
	writeConfigFixture(t, ProjectConfig(cwd), `{
		"Model":"unused/model", "effort":42, "fast":[], "network":null, "auto_update":{},
		"max_tokens":1200.99, "max_steps":2e1, "codemode_timeout_ms":4294967296,
		"subagent_max_depth":256, "auto_mode":"ignored in a repository",
		"web_search":{"provider":"duckduckgo"}
	}`)
	cfg, err := LoadConfigWithEnvironment(cwd, []string{"XDG_CONFIG_HOME=" + configHome})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "anthropic/claude-opus-5-5" || cfg.Effort != "low" || !cfg.FastMode() || cfg.Network || cfg.AutoUpdate {
		t.Fatalf("scalar settings changed unexpectedly: model=%q effort=%q fast=%v network=%v auto_update=%v",
			cfg.Model, cfg.Effort, cfg.FastMode(), cfg.Network, cfg.AutoUpdate)
	}
	if cfg.MaxTokens != 1200 || cfg.MaxSteps != 20 || cfg.CodemodeTimeout != 10000 || cfg.SubagentDepth != 2 {
		t.Fatalf("unexpected limits: max_tokens=%d max_steps=%d codemode_timeout_ms=%d subagent_max_depth=%d",
			cfg.MaxTokens, cfg.MaxSteps, cfg.CodemodeTimeout, cfg.SubagentDepth)
	}
	if len(cfg.WriteRoots) != 2 || cfg.WriteRoots[1] != "scratch" {
		t.Fatalf("write roots = %v", cfg.WriteRoots)
	}
	if cfg.AutoReview.Model != "anthropic/claude-sonnet-5-5" || len(cfg.AutoReview.Deny) != 1 {
		t.Fatalf("repository affected trusted review settings: %+v", cfg.AutoReview)
	}
	if cfg.WebSearch != (WebSearchConfig{Provider: "duckduckgo"}) {
		t.Fatalf("search settings inherited fields from a previous backend: %+v", cfg.WebSearch)
	}
}

func TestEmptySettingsAndNonpositiveLimitsKeepEarlierConfigValues(t *testing.T) {
	configHome, cwd := t.TempDir(), t.TempDir()
	writeConfigFixture(t, filepath.Join(configHome, "ada", "config.json"),
		`{"model":"anthropic/claude-opus-5-5","permission_mode":"yolo","sandbox":"require","effort":"low","prompt_cache":"off","max_steps":8,"max_tokens":24000}`)
	writeConfigFixture(t, ProjectConfig(cwd),
		`{"model":"","permission_mode":"","sandbox":"","effort":"","prompt_cache":"","max_steps":0,"max_tokens":-4}`)
	cfg, err := LoadConfigWithEnvironment(cwd, []string{"XDG_CONFIG_HOME=" + configHome})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "anthropic/claude-opus-5-5" || cfg.PermissionMode != "yolo" ||
		cfg.Sandbox != "require" || cfg.Effort != "low" || cfg.PromptCache != "off" ||
		cfg.MaxSteps != 8 || cfg.MaxTokens != 24000 {
		t.Fatalf("empty settings changed the effective config: %+v", cfg)
	}
}

func TestSaveSettingUsesValidConfigAndPreservesNumbers(t *testing.T) {
	configHome, cwd := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	path := filepath.Join(configHome, "ada", "config.json")
	writeConfigFixture(t, path, `{"plugin_setting":{"z":"<notes> & \b","n":9007199254740993,"f":1.00e2}}`)
	writeConfigFixture(t, ProjectConfig(cwd), `{"model":"one","model":"two"}`)
	used, err := SaveSettingPath(cwd, "model", "test/selected")
	if err != nil || used != path {
		t.Fatalf("saved to %q, error = %v", used, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"model\": \"test/selected\",\n  \"plugin_setting\": {\n    \"f\": 100.0,\n    \"n\": 9007199254740993,\n    \"z\": \"<notes> & \\u0008\"\n  }\n}\n"
	if string(data) != want {
		t.Fatalf("saved config = %s", data)
	}
	const duplicate = `{"model":"one","model":"two"}`
	writeConfigFixture(t, path, duplicate)
	if _, err := SaveSettingPath(cwd, "model", "test/selected"); !errors.Is(err, ErrSettingNotObject) {
		t.Fatalf("saving invalid config returned %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != duplicate {
		t.Fatalf("invalid target changed: %s, %v", data, err)
	}
}

func TestUnchangedSettingsKeepExistingFiles(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	config := filepath.Join(home, "ada", "config.json")
	projects := filepath.Join(home, "ada", "projects.json")
	keys := filepath.Join(home, "keys.json")
	writeConfigFixture(t, config, `{"effort":"low","other":1.00e2}`)
	writeConfigFixture(t, keys, `{"fixture":"same"}`)
	rules := []string{"read(notes.txt)"}
	if err := addPermissionRules(projects, cwd, rules); err != nil {
		t.Fatal(err)
	}

	unchanged := func(path string, save func() error) {
		t.Helper()
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := save(); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(path)
		if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
			t.Errorf("saving unchanged settings rewrote %s: %v", path, err)
		}
	}
	unchanged(config, func() error {
		_, err := SaveSettingPath(cwd, "effort", "low")
		return err
	})
	unchanged(projects, func() error { return addPermissionRules(projects, cwd, rules) })
	unchanged(keys, func() error {
		_, err := environment{"ADA_KEYCHAIN_FILE": keys}.saveSecret("fixture", "same")
		return err
	})
}

func TestSaveSettingRespectsReadOnlyConfig(t *testing.T) {
	for _, name := range []string{"user", "project"} {
		t.Run(name, func(t *testing.T) {
			configHome, cwd := t.TempDir(), t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", configHome)
			files := []string{filepath.Join(configHome, "ada", "config.json")}
			if name == "project" {
				files = append(files, ProjectConfig(cwd))
			}
			const original = `{"permission_mode":"ask"}`
			for _, file := range files {
				writeConfigFixture(t, file, original)
			}
			path := files[len(files)-1]
			if err := os.Chmod(path, 0444); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0600) })
			if file, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
				_ = file.Close()
				t.Skip("this process can write to read-only files")
			} else if !errors.Is(err, os.ErrPermission) {
				t.Fatal(err)
			}

			if _, err := SaveSettingPath(cwd, "permission_mode", "auto"); !errors.Is(err, os.ErrPermission) {
				t.Errorf("saving to a read-only config returned %v", err)
			}
			for _, file := range files {
				if body, err := os.ReadFile(file); err != nil || string(body) != original {
					t.Errorf("config %s = %q, %v", file, body, err)
				}
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if mode := info.Mode().Perm(); mode&0222 != 0 {
				t.Errorf("read-only config now has mode %o", mode)
			}
		})
	}
}

func TestSettingsUpdateSymbolicLinkTargets(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	user := filepath.Join(home, "ada", "config.json")
	project := ProjectConfig(cwd)
	saved := filepath.Join(home, "ada", "projects.json")
	userTarget := filepath.Join(home, "user.json")
	projectTarget := filepath.Join(cwd, "shared.json")
	savedTarget := filepath.Join(home, "projects.json")
	if err := os.MkdirAll(filepath.Dir(user), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(project), 0700); err != nil {
		t.Fatal(err)
	}
	link := func(path, target string) {
		t.Helper()
		rel, err := filepath.Rel(filepath.Dir(path), target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(rel, path); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symbolic links unavailable: %v", err)
			}
			t.Fatal(err)
		}
		if _, err := os.Readlink(path); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("cannot read the symbolic link: %v", err)
			}
			t.Fatal(err)
		}
	}
	writeConfigFixture(t, projectTarget, `{"effort":"medium"}`)
	writeConfigFixture(t, savedTarget, `{}`)
	link(user, userTarget)
	link(project, projectTarget)
	link(saved, savedTarget)
	if path, err := SaveSettingPath(cwd, "model", "test/selected"); err != nil || path != user {
		t.Fatalf("save user model: %q, %v", path, err)
	}
	if path, err := SaveSettingPath(cwd, "effort", "high"); err != nil || path != project {
		t.Fatalf("save project effort: %q, %v", path, err)
	}
	if err := addPermissionRules(saved, cwd, []string{"read(example.txt)"}); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		userTarget: `"model": "test/selected"`, projectTarget: `"effort": "high"`, savedTarget: `"read(example.txt)"`,
	} {
		if body, err := os.ReadFile(path); err != nil || !strings.Contains(string(body), want) {
			t.Fatalf("config %s = %q, %v", path, body, err)
		}
	}
	for _, path := range []string{user, project, saved} {
		if _, err := os.Readlink(path); err != nil {
			t.Fatalf("config link %s: %v", path, err)
		}
	}
	if err := os.Remove(project); err != nil {
		t.Fatal(err)
	}
	link(project, userTarget)
	if _, err := SaveSettingPath(cwd, "model", "test/elsewhere"); err == nil {
		t.Fatal("project setting wrote through a link outside its workspace")
	}
	if body, err := os.ReadFile(userTarget); err != nil || configString(configObject(body)["model"]) != "test/selected" {
		t.Fatalf("external config = %s, %v", body, err)
	}
}

func TestStartupSkipsDirectoriesAtConfigPaths(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	user := filepath.Join(home, "ada", "config.json")
	for _, path := range []string{user, ProjectConfig(cwd), filepath.Join(home, "ada", "projects.json")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := LoadConfigWithEnvironment(cwd, []string{"XDG_CONFIG_HOME=" + home})
	if err != nil || cfg.Model != DefaultModel {
		t.Fatalf("startup with config directories: model=%q, %v", cfg.Model, err)
	}
}

func TestStartupSkipsConfigBelowARegularFile(t *testing.T) {
	configHome := t.TempDir()
	const model = "anthropic/claude-opus-5-5"
	writeConfigFixture(t, filepath.Join(configHome, "ada", "config.json"), `{"model":"`+model+`"}`)
	for _, file := range []string{"workspace", filepath.Join("workspace", ".ada")} {
		t.Run(file, func(t *testing.T) {
			root := t.TempDir()
			writeConfigFixture(t, filepath.Join(root, file), "ordinary file")
			cfg, err := LoadConfigWithEnvironment(filepath.Join(root, "workspace"), []string{"XDG_CONFIG_HOME=" + configHome})
			if err != nil || cfg.Model != model {
				t.Fatalf("startup with no project config: model=%q, %v", cfg.Model, err)
			}
		})
	}
}

func TestLegacyProviderQualifiesOnlyBareModels(t *testing.T) {
	configHome, cwd := t.TempDir(), t.TempDir()
	writeConfigFixture(t, filepath.Join(configHome, "ada", "config.json"),
		`{"provider":"custom","model":"claude-opus-5-5","providers":{"custom":{"api":"anthropic-messages","base_url":"http://127.0.0.1:1/v1"}}}`)
	cfg, err := LoadConfigWithEnvironment(cwd, []string{"XDG_CONFIG_HOME=" + configHome})
	if err != nil || cfg.Model != "custom/claude-opus-5-5" {
		t.Fatalf("model = %q, err = %v", cfg.Model, err)
	}
	if err := cfg.ApplyOptions([]byte(`{"provider":"custom","model":"deepseek/deepseek-flash"}`)); err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "deepseek/deepseek-flash" {
		t.Fatalf("legacy provider changed a qualified model to %q", cfg.Model)
	}
}

func TestMockProviderSelectionAtOpen(t *testing.T) {
	for _, tc := range []struct {
		name, config, provider, options string
		missingScript                   bool
		want                            string
	}{
		{name: "config requests mock", config: `{"provider":"mock"}`, want: "provider=mock needs ADA_MOCK_SCRIPT"},
		{name: "environment requests mock", provider: "mock", want: "provider=mock needs ADA_MOCK_SCRIPT"},
		{name: "script selects mock", missingScript: true, want: "cannot read mock script "},
		{name: "environment opts out of mock", config: `{"provider":"mock"}`, provider: "anthropic", missingScript: true},
		{name: "embedding options override environment", options: `{"provider":"mock"}`, provider: "anthropic", want: "provider=mock needs ADA_MOCK_SCRIPT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd, configHome := t.TempDir(), t.TempDir()
			if tc.config != "" {
				writeConfigFixture(t, ProjectConfig(cwd), tc.config)
			}
			env := []string{"HOME=" + cwd, "USERPROFILE=" + cwd, "XDG_CONFIG_HOME=" + configHome,
				"ADA_KEYCHAIN_FILE=" + filepath.Join(cwd, "keys.json"), "ADA_OFFLINE=1", "ADA_PROVIDER=" + tc.provider}
			want := tc.want
			if tc.missingScript {
				script := filepath.Join(cwd, "absent.jsonl")
				env = append(env, "ADA_MOCK_SCRIPT="+script)
				if want != "" {
					want += script
				}
			}
			cfg, err := LoadConfigWithEnvironment(cwd, env)
			if err != nil {
				t.Fatal(err)
			}
			if tc.options != "" {
				if err := cfg.ApplyOptions([]byte(tc.options)); err != nil {
					t.Fatal(err)
				}
			}
			k, err := Open(cwd, ":memory:", cfg)
			if k != nil {
				defer k.Close()
			}
			if want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || err.Error() != want {
				t.Fatalf("open: got %v, want %q", err, want)
			}
		})
	}
}

func TestHookTimeoutsFollowConfigIntegerRules(t *testing.T) {
	configHome, cwd := t.TempDir(), t.TempDir()
	writeConfigFixture(t, ProjectConfig(cwd), `{"hooks":{"stop":[
		{"command":"echo sample","timeout_ms":1800.99},
		{"command":"echo sample","timeout_ms":1e50},
		{"command":"echo sample","timeout_ms":10000000000000000000000000000000000000000000},
		{"command":"echo sample","timeout_ms":1e999},
		{"command":"echo sample","timeout_ms":-1}
	]}}`)
	cfg, err := LoadConfigWithEnvironment(cwd, []string{"XDG_CONFIG_HOME=" + configHome})
	if err != nil {
		t.Fatal(err)
	}
	var times []int
	for _, hook := range cfg.Hooks["stop"] {
		times = append(times, hook.Timeout)
	}
	if want := []int{1800, 1_800_000, defaultHookTimeout, defaultHookTimeout, 1000}; !slices.Equal(times, want) {
		t.Fatalf("loaded hook timeouts %v, want %v", times, want)
	}
}

func writeConfigFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadConfigRejectsInvalidProvider(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("FIXTURE_BASE_URL", "")
	for _, test := range []struct {
		name, provider, want string
	}{
		{"unknown API", `{"api":"unknown","base_url":"https://example.test"}`, `unknown api "unknown"`},
		{"missing endpoint", `{"api":"openai-completions"}`, "base_url is required"},
		{"plaintext key", `{"base_url":"https://example.test","api_key":"fixture-credential"}`, "api_key must be"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cwd := t.TempDir()
			path := ProjectConfig(cwd)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			body := `{"providers":{"fixture":` + test.provider + `}}`
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadConfig(cwd)
			if err == nil || !strings.Contains(err.Error(), "provider fixture: "+test.want) || strings.Contains(err.Error(), "fixture-credential") {
				t.Fatalf("invalid provider yielded %v", err)
			}
		})
	}
}

func TestProviderConfigReplacesNamedDefinitionsAndReadsModelMetadata(t *testing.T) {
	configHome, cwd := t.TempDir(), t.TempDir()
	env := []string{"XDG_CONFIG_HOME=" + configHome}
	writeConfigFixture(t, filepath.Join(configHome, "ada", "config.json"), `{
		"providers":{
			"demo":{"base_url":"https://old.example.test","api":"unknown","headers":["ignored"],"models":{"old":{}}},
			"extra":{"base_url":"https://extra.example.test","models":["not model entries"]}
		}
	}`)
	writeConfigFixture(t, ProjectConfig(cwd), `{
		"model":"demo/routed",
		"providers":{"demo":{
			"base_url":"https://new.example.test/", "env":["OPTIONAL_KEY",true],
			"headers":{"X-Team":"infra","Ignored":4},
			"models":{"routed":{"api":"anthropic","base_url":"https://model.example.test/",
				"context":1e5,"max_output":2200.75,"efforts":["low",null,"high"],"images":true,
				"cost":{"input":0.5,"output":"ignored"},"fast":{"tier":"standard","factor":-2}}}
		}}
	}`)
	projects, err := json.Marshal(map[string]json.RawMessage{cwd: json.RawMessage(`{"providers":null}`)})
	if err != nil {
		t.Fatal(err)
	}
	writeConfigFixture(t, filepath.Join(configHome, "ada", "projects.json"), string(projects))
	cfg, err := LoadConfigWithEnvironment(cwd, env)
	if err != nil {
		t.Fatal(err)
	}
	provider := providerConfig(cfg, "demo")
	if cfg.Model != "demo/routed" || provider.API != "openai-completions" ||
		provider.BaseURL != "https://new.example.test" || len(provider.Models) != 1 ||
		len(provider.Headers) != 1 || provider.Headers["X-Team"] != "infra" ||
		!slices.Equal(providerEnvs(provider), []string{"OPTIONAL_KEY"}) {
		t.Fatalf("unexpected effective provider: %+v, model %q", provider, cfg.Model)
	}
	if extra := providerConfig(cfg, "extra"); extra.BaseURL != "https://extra.example.test" || len(extra.Models) != 0 {
		t.Fatalf("unexpected second provider: %+v", extra)
	}
	m := ModelDetails(cfg, cfg.Model)
	if m.API != "anthropic-messages" || m.BaseURL != "https://model.example.test" ||
		m.Context != 100000 || m.MaxOutput != 2200 || !m.Images || !m.PDF || !m.Reasoning ||
		!slices.Equal(m.Efforts, []string{"low", "high"}) || m.Cost.Input != 0.5 || m.Cost.Output != 0 ||
		m.Fast.Tier != "" {
		t.Fatalf("unexpected routed model: %+v", m)
	}
}

func TestEmbeddedOptionsResolveTheFinalProviderDefinitions(t *testing.T) {
	const first = `"first":{"api":"anthropic-messages","base_url":"https://first.example.test","models":{"fixture":{}}}`
	const retired = `"first":{"api":"anthropic-messages","base_url":"https://first.example.test"}`
	const second = `"second":{"api":"openai-completions","base_url":"https://second.example.test","models":{"fixture":{}}}`
	for _, test := range []struct {
		name, inherited, options string
	}{
		{"replaces an invalid definition", `"second":{"api":"unknown","models":{"fixture":{}}}`, second},
		{"moves an unqualified model to another provider", first, retired + `,` + second},
	} {
		t.Run(test.name, func(t *testing.T) {
			configHome, cwd := t.TempDir(), t.TempDir()
			writeConfigFixture(t, filepath.Join(configHome, "ada", "config.json"),
				`{"model":"fixture","providers":{`+test.inherited+`}}`)
			cfg, err := readConfig(cwd, environment{"XDG_CONFIG_HOME": configHome})
			if err == nil {
				err = cfg.ApplyOptions([]byte(`{"providers":{` + test.options + `}}`))
			}
			if err != nil {
				t.Fatal(err)
			}
			if api := ModelDetails(cfg, cfg.Model).API; cfg.Model != "second/fixture" || api != "openai-completions" {
				t.Fatalf("embedding options selected %q using %q", cfg.Model, api)
			}
		})
	}
}

func TestNonObjectProviderSettingKeepsFirstLayerShape(t *testing.T) {
	configHome, cwd := t.TempDir(), t.TempDir()
	writeConfigFixture(t, filepath.Join(configHome, "ada", "config.json"), `{"providers":null}`)
	writeConfigFixture(t, ProjectConfig(cwd), `{"providers":{"demo":{"api":"unknown"}}}`)
	cfg, err := LoadConfigWithEnvironment(cwd, []string{"XDG_CONFIG_HOME=" + configHome})
	if err != nil || len(cfg.Providers) != 0 {
		t.Fatalf("later provider object replaced first layer shape: %+v, %v", cfg.Providers, err)
	}
}
