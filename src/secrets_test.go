package ada

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestSecretFilePreservesEntriesAlongsideCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	env := environment{"ADA_KEYCHAIN_FILE": path}
	const fixture = `{"login:grok":"fixture-login","metadata":{"revision":9007199254740993},"empty":"","null":null}`
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	reader := env.readSecrets()
	if got, err := reader.get("login:grok"); got != "fixture-login" || err != nil {
		t.Fatalf("existing login = %q, %v", got, err)
	}
	items := []string{"login:codex", "login:grok", "null", "empty"}
	if got, want := reader.storedSecretNames(items), []string{"login:grok", "empty", "null"}; !slices.Equal(got, want) {
		t.Fatalf("saved names = %v, want %v", got, want)
	}
	for _, name := range []string{"metadata", "empty", "null"} {
		if _, err := reader.get(name); !errors.Is(err, keyring.ErrNotFound) {
			t.Fatalf("%s should be ignored, got %v", name, err)
		}
	}
	if saved, err := env.saveSecret("login:codex", "fixture-codex"); saved != path || err != nil {
		t.Fatalf("save to %q: %v", saved, err)
	}
	if _, err := env.saveSecret("login:grok", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := env.saveSecret("empty", "fixture-now-filled"); err != nil {
		t.Fatal(err)
	}
	reader = env.readSecrets()
	if got, err := reader.get("login:codex"); got != "fixture-codex" || err != nil {
		t.Fatalf("new login = %q, %v", got, err)
	}
	if _, err := reader.get("login:grok"); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("removed login still exists: %v", err)
	}
	if got, want := reader.storedSecretNames(items), []string{"empty", "null", "login:codex"}; !slices.Equal(got, want) {
		t.Fatalf("saved names after updating = %v, want %v", got, want)
	}
	var file struct {
		Metadata struct{ Revision json.Number }
	}
	if err := decodeFile(path, &file); err != nil || file.Metadata.Revision != "9007199254740993" {
		t.Fatalf("rewritten metadata = %+v, %v", file, err)
	}
}

func TestSecretFileWithDuplicateItemsIsNotUsedOrOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	env := environment{"ADA_KEYCHAIN_FILE": path}
	const fixture = `{"login:grok":"first","login:grok":"second"}`
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := env.loadLogin("grok"); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("ambiguous login should be unavailable: %v", err)
	}
	if _, err := env.saveSecret("login:codex", "fixture-codex"); !errors.Is(err, errInvalidSecretFile) {
		t.Fatalf("saving should report the damaged file: %v", err)
	}
	if saved, err := os.ReadFile(path); err != nil || string(saved) != fixture {
		t.Fatalf("the damaged secret store was changed, read error: %v", err)
	}
}

func TestSecretFileReadLimitPreservesTheLastReadableVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	env := environment{"ADA_KEYCHAIN_FILE": path}
	const prefix = `{"openai":"fixture-key","padding":"`
	const suffix = `"}`
	fixture := prefix + strings.Repeat("x", secretFileLimit-len(prefix)-len(suffix)) + suffix
	if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	if value, err := env.getSecret("openai"); value != "fixture-key" || err != nil {
		t.Fatalf("credential immediately below the limit should be available: %v", err)
	}
	if _, err := env.saveSecret("google", "fixture-new"); !errors.Is(err, errFileTooBig) {
		t.Fatalf("write beyond the read limit = %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != fixture {
		t.Fatalf("write changed the last readable store, read error: %v", err)
	}
	if err := os.WriteFile(path, []byte(fixture+" "), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := env.getSecret("openai"); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("credential at the limit should be unavailable: %v", err)
	}
}

func TestDeleteStoredProviderKeyAcrossBothStores(t *testing.T) {
	// The mock provider is process-wide and cannot be restored.
	if os.Getenv("ADA_TEST_DELETE_MIXED_KEYCHAIN") == "" {
		t.Setenv("ADA_TEST_DELETE_MIXED_KEYCHAIN", "1")
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDeleteStoredProviderKeyAcrossBothStores$")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mock keyring: %v\n%s", err, out)
		}
		return
	}
	systemKeychain = keychainAccess{keyring.Get, keyring.Set, keyring.Delete}
	for _, tc := range []struct {
		name, file, remaining string
		fileOnly, nativeKept  bool
		wantPath              bool
	}{
		{"both stores", `{"openai":"fixture-file","other":"keep"}`, `{"other":"keep"}`, false, false, true},
		{"damaged fallback", `{"openai":`, `{"openai":`, false, false, false},
		{"file override", `{"openai":"fixture-file"}`, `{}`, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyring.MockInit()
			if err := keyring.Set("ada:openai", "ada", "fixture-native"); err != nil {
				t.Fatal(err)
			}
			env := environment{"XDG_DATA_HOME": t.TempDir()}
			if tc.fileOnly {
				env["ADA_KEYCHAIN_FILE"] = filepath.Join(t.TempDir(), "keys.json")
			}
			path := env.secretFile()
			if err := atomicWrite(path, []byte(tc.file), 0600); err != nil {
				t.Fatal(err)
			}
			where, removed, err := (Config{env: env}).DeleteStoredProviderKey("openai")
			if err != nil || !removed || tc.wantPath != (where == path) {
				t.Fatalf("deletion result = %q, %t, %v", where, removed, err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != tc.remaining {
				t.Fatalf("unexpected fallback after deletion, read error: %v", err)
			}
			v, err := keyring.Get("ada:openai", "ada")
			if tc.nativeKept {
				if err != nil || v != "fixture-native" {
					t.Fatalf("file override changed the native credential: %v", err)
				}
			} else if !errors.Is(err, keyring.ErrNotFound) {
				t.Fatalf("native credential remains: %v", err)
			}
		})
	}
}

func TestCredentialVariablesAndTokenPatterns(t *testing.T) {
	const cookie = "fixture-cookie-value"
	const neutral = "fixtureCredential-0123456789-LongValue"
	const withSuffix = "sk-proj-fixture-not-real-012/opaque-suffix"
	env := environment{
		"FIXTURE_COOKIE": cookie,
		"FIXTURE_VALUE":  neutral,
		"FIXTURE_KEY":    withSuffix,
		"SHORT_PASSWD":   "short",
		"FIXTURE_PATH":   "/fixture/Alpha123-with-a-long-path",
		"FIXTURE_MODE":   "normal",
	}
	if clean := env.clean(); !slices.Equal(clean, []string{"FIXTURE_MODE=normal", "FIXTURE_PATH=/fixture/Alpha123-with-a-long-path"}) {
		t.Fatalf("ordinary variables should reach the child, got %v", clean)
	}
	got := env.redact(strings.Join([]string{cookie, neutral, withSuffix, "short", "sk-proj-fixture-not-real-019", "xoxb-fixture-not-real-023"}, "\n"))
	want := "[REDACTED:FIXTURE_COOKIE]\n[REDACTED:FIXTURE_VALUE]\n[REDACTED:FIXTURE_KEY]\nshort\n[REDACTED:sk-proj]\n[REDACTED:xoxb]"
	if got != want {
		t.Fatalf("credential markers: got %q, want %q", got, want)
	}
}

func TestKeychainBatchSkipsOnlyConfirmedMissingItems(t *testing.T) {
	const legacy = `    "acct"<blob>="ada"` + "\n" + `    "svce"<blob>="ada:fixture/alias"` + "\n"
	const current = `    "acct"<blob>="fixture/alias"` + "\n" + `    "svce"<blob>="ada"` + "\n"
	const notFound = "security: SecKeychainSearchCopyNext: The specified item could not be found in the keychain.\n"
	absent := strings.Repeat(notFound, 4)
	requested := map[string]struct{}{"fixture/alias": {}, "fixture-other": {}, "login:grok": {}}
	for _, tc := range []struct {
		name, output, diagnostics string
		want                      map[string]struct{}
	}{
		{"both layouts", current + legacy, absent, map[string]struct{}{"fixture-other": {}, "login:grok": {}}},
		{"legacy only", legacy, absent + notFound, map[string]struct{}{"fixture-other": {}, "login:grok": {}}},
		{"current only", current, absent + notFound, map[string]struct{}{"fixture-other": {}, "login:grok": {}}},
		{"unexpected status", current, absent + "security: User interaction is not allowed.\n", nil},
		{"incomplete", legacy, notFound, nil},
		{"unexpected account", strings.Replace(current, "fixture/alias", "unrequested", 1), absent + notFound, nil},
		{"duplicate result", current + current, absent, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := missingKeychainNames(requested, tc.output, tc.diagnostics); !maps.Equal(got, tc.want) {
				t.Fatalf("confirmed missing items = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSubscriptionCredentialFallback(t *testing.T) {
	// The keyring mock changes a process-wide provider and cannot restore it.
	if os.Getenv("ADA_TEST_KEYRING_MOCK") == "" {
		t.Setenv("ADA_TEST_KEYRING_MOCK", "1")
		t.Setenv("ADA_KEYCHAIN_FILE", "")
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSubscriptionCredentialFallback$")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mock keyring: %v\n%s", err, out)
		}
		return
	}

	systemKeychain = keychainAccess{keyring.Get, keyring.Set, keyring.Delete}
	for _, provider := range []string{"grok", "codex"} {
		t.Run(provider, func(t *testing.T) {
			name := "login:" + provider
			const older = `{"access_token":"keychain-token"}`
			const newer = `{"access_token":"fallback-token"}`
			const refreshed = `{"access_token":"refreshed-token"}`

			keyring.MockInitWithError(keyring.ErrSetDataTooBig)
			if path, err := SaveSecret(name, newer); err != nil || path != environment(nil).secretFile() {
				t.Fatalf("save fallback: path %q, error %v", path, err)
			}
			keyring.MockInit()
			if err := keyring.Set("ada:"+name, "ada", older); err != nil {
				t.Fatal(err)
			}
			if login, err := loadLogin(provider); err != nil || login.Access != "fallback-token" {
				t.Fatalf("should load the most recently saved login: access %q, error %v", login.Access, err)
			}
			if path, err := SaveSecret(name, refreshed); err != nil || path != "" {
				t.Fatalf("save in keychain: path %q, error %v", path, err)
			}
			if login, err := loadLogin(provider); err != nil || login.Access != "refreshed-token" {
				t.Fatalf("should load the new keychain login: access %q, error %v", login.Access, err)
			}
			service, account := "ada:"+name, "ada"
			if runtime.GOOS == "darwin" || runtime.GOOS == "linux" || runtime.GOOS == "windows" {
				service, account = "ada", name
				if _, err := keyring.Get("ada:"+name, "ada"); !errors.Is(err, keyring.ErrNotFound) {
					t.Fatalf("old login survived rotation: %v", err)
				}
			}
			if err := keyring.Delete(service, account); err != nil {
				t.Fatal(err)
			}
			if _, err := loadLogin(provider); !errors.Is(err, keyring.ErrNotFound) {
				t.Fatalf("superseded fallback is still present: %v", err)
			}
		})
	}
}
