package ada

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestDoctorIdentifiesUnreadableSkillPaths(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	c := Config{
		env:    environment{"HOME": home, "USERPROFILE": home, "XDG_CONFIG_HOME": filepath.Join(home, "config")},
		Skills: SkillOptions{Shared: new(false)},
	}
	root := filepath.Join(cwd, ".ada", "skills")
	t.Run("root is a file", func(t *testing.T) {
		writeConfigFixture(t, root, "ordinary file")
		t.Cleanup(func() {
			if err := os.Remove(root); err != nil {
				t.Error(err)
			}
		})
		var out bytes.Buffer
		SkillStatus(cwd, c, &out)
		want := "            warn: " + filepath.Join(".ada", "skills") + ": unreadable (NotDir; expected a directory for the skill root)\n"
		if !strings.Contains(out.String(), want) {
			t.Fatalf("doctor output missing %q:\n%s", want, &out)
		}
	})
	t.Run("permission denied", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("requires Unix file permissions and an unprivileged process")
		}
		path := filepath.Join(root, "private-file", "SKILL.md")
		folder := filepath.Join(root, "private-folder")
		target := filepath.Join(home, "protected")
		writeConfigFixture(t, path, "unreadable skill")
		for _, dir := range []string{folder, target} {
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(target, filepath.Join(root, "linked-folder")); err != nil {
			t.Fatal(err)
		}
		targetFile := filepath.Join(target, "instructions.md")
		writeConfigFixture(t, targetFile, "unreadable symlink target")
		linkedFile := filepath.Join(root, "linked-file", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(linkedFile), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(targetFile, linkedFile); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{path, folder, target} {
			t.Cleanup(func() { _ = os.Chmod(path, 0700) })
			if err := os.Chmod(path, 0000); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		SkillStatus(cwd, c, &out)
		for _, want := range []string{
			"            warn: .ada/skills/private-file/SKILL.md: unreadable (AccessDenied; check permissions on SKILL.md)\n",
			"            warn: .ada/skills/private-folder/SKILL.md: unreadable (AccessDenied; check permissions on the skill directory)\n",
			"            warn: .ada/skills/linked-folder: unreadable target -> " + target + " (AccessDenied; check permissions on the symlink target)\n",
			"            warn: .ada/skills/linked-file/SKILL.md: unreadable target -> " + targetFile + " (AccessDenied; check permissions on the SKILL.md symlink target)\n",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("doctor output missing %q:\n%s", want, &out)
			}
		}
	})
}

func TestDoctorReportsConfiguredPathsAndLoadedPlugins(t *testing.T) {
	t.Setenv("ADA_TRUST_PROJECT", "1")
	t.Setenv("ADA_KEYCHAIN_FILE", filepath.Join(t.TempDir(), "keys.json"))
	helper := filepath.Join(t.TempDir(), "sandbox helper")
	t.Setenv("ADA_SANDBOX_HELPER", helper)
	k, cwd := mockKernel(t, "", func(c *Config) {
		c.Model = "anthropic/claude-opus-5-5"
		c.Skills.Shared = new(false)
	})
	plugins := filepath.Join(cwd, ".ada", "plugins")
	good := filepath.Join(plugins, "good.js")
	writeConfigFixture(t, good, `ada.registerTool({name: "fixture"}, () => "good");`)
	writeConfigFixture(t, filepath.Join(plugins, "broken.js"), "function fixture(")
	db := filepath.Join("state", "events.db")
	var out bytes.Buffer
	report, err := k.Diagnose(t.Context(), db, nil, true)
	if err != nil || report.Status != "error" {
		t.Fatalf("broken plugin: %+v, %v", report, err)
	}
	if err := report.WriteText(&out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"binary      " + helper + "\n",
		"store       " + db + "\n",
		"plugins     1 loaded\n            good (" + good + ")\n",
		"mcp         0 server(s) configured\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("doctor output missing %q:\n%s", want, &out)
		}
	}
	if runtime.GOOS == "windows" && !strings.Contains(out.String(), "sandbox     none (unsupported OS) (mode ") {
		t.Errorf("doctor output missing Windows sandbox status:\n%s", &out)
	}
	if strings.Contains(out.String(), "broken.js") {
		t.Errorf("doctor reported a failed plugin in the startup summary:\n%s", &out)
	}
}

func TestDoctorTracksSelectedCredentials(t *testing.T) {
	const (
		customKey   = "fixture-unmarked-value"
		grokAccess  = "fixture-grok-access"
		grokRefresh = "fixture-grok-refresh"
	)
	tests := []struct {
		name   string
		config string
		env    []string
		keys   map[string]string
		want   []string
		hidden []string
	}{
		{
			name: "custom environment variable",
			config: `{"model":"fixture/local-test","providers":{"fixture":{"api":"openai-responses",` +
				`"base_url":"https://fixture.invalid/` + customKey + `/v1","api_key":{"env":"LLM_STRING"}}}}`,
			env: []string{"LLM_STRING=" + customKey},
			want: []string{
				"credential  LLM_STRING\n",
				"endpoint    https://fixture.invalid\n",
				"secrets     2 value(s) tracked for redaction\n",
			},
			hidden: []string{customKey},
		},
		{
			name:   "stored provider key",
			config: `{"model":"openai/gpt-6.2-sol"}`,
			keys:   map[string]string{"openai": "fixture-openai-key"},
			want: []string{
				"credential  keychain\n",
				"secrets     2 value(s) tracked for redaction\n",
			},
			hidden: []string{"fixture-openai-key"},
		},
		{
			name:   "uncatalogued OpenCode model",
			config: `{"model":"opencode/uncatalogued"}`,
			want:   []string{"credential  none (free tier)\n"},
		},
		{
			name:   "OpenCode priced model with a free suffix",
			config: `{"model":"opencode/fixture-free","providers":{"opencode":{"models":{"fixture-free":{"cost":{"input":1,"output":2}}}}}}`,
			want:   []string{"credential  missing: no credentials for opencode: set OPENCODE_API_KEY, or run `ada secret set opencode`\n"},
		},
		{
			name:   "selected subscription",
			config: `{"model":"grok/grok-4.5"}`,
			env:    []string{"FIXTURE_TOKEN=" + grokRefresh},
			keys: map[string]string{
				"login:codex": wire.JSON(Login{Access: "fixture-codex-access", Refresh: "fixture-codex-refresh", Account: "fixture-account"}),
				"login:grok":  wire.JSON(Login{Access: grokAccess, Refresh: grokRefresh}),
			},
			want: []string{
				"credential  ada login grok\n",
				"logins      codex grok\n",
				"secrets     3 value(s) tracked for redaction\n",
			},
			hidden: []string{grokAccess, grokRefresh},
		},
		{
			name:   "saved items without a usable subscription",
			config: `{"model":"grok/grok-4.5"}`,
			keys:   map[string]string{"login:codex": "", "login:grok": `{"access_token":"fixture-sensitive","access_token":false}`},
			want: []string{
				"credential  missing: not signed in to Grok: run `ada login grok` (needs a SuperGrok or X Premium subscription)\n",
				"logins      codex grok\n",
			},
			hidden: []string{"fixture-sensitive"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			project := ProjectConfig(root)
			if err := atomicWrite(project, []byte(tt.config), os.FileMode(0600)); err != nil {
				t.Fatal(err)
			}
			keys := filepath.Join(root, "keys.json")
			if err := writeJSONFile(keys, tt.keys); err != nil {
				t.Fatal(err)
			}
			env := append([]string{
				"HOME=" + root,
				"XDG_CONFIG_HOME=" + filepath.Join(root, "config"),
				"XDG_DATA_HOME=" + filepath.Join(root, "data"),
				"XDG_CACHE_HOME=" + filepath.Join(root, "cache"),
				"ADA_KEYCHAIN_FILE=" + keys,
				"ADA_OFFLINE=1",
			}, tt.env...)
			cfg, err := LoadConfigWithEnvironment(root, env)
			if err != nil {
				t.Fatal(err)
			}
			k, err := Open(root, ":memory:", cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = k.Close() })
			var out bytes.Buffer
			if err := k.Doctor(t.Context(), ":memory:", &out); err != nil {
				t.Fatal(err)
			}
			for _, want := range tt.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("doctor output missing %q:\n%s", want, &out)
				}
			}
			for _, hidden := range tt.hidden {
				if strings.Contains(out.String(), hidden) {
					t.Error("doctor exposed a credential")
				}
			}
		})
	}
}
