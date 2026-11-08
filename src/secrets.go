package ada

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danieljoos/wincred"
	"github.com/miantiao-me/ada/src/wire"
	"github.com/zalando/go-keyring"
)

var secretMu sync.Mutex
var tokenPattern = regexp.MustCompile(`(?:(sk-ant|sk-proj|glpat|xox[bp])-|(gh[pousr]|github_pat)_|(AKIA|AIza))[A-Za-z0-9_-]{12,}`)
var errKeychainInteraction = errors.New("macOS Keychain requires interaction")
var errInvalidSecretFile = errors.New("invalid JSON object in the secret store")

const secretFileLimit = (4 << 20) - 1

type keychainAccess struct {
	get    func(service, account string) (string, error)
	set    func(service, account, value string) error
	delete func(service, account string) error
}

var systemKeychain = keychainAccess{keyring.Get, keyring.Set, keyring.Delete}

// One set belongs to a kernel. Keep earlier credentials until it closes so a
// refresh cannot make events written with the old credential visible on export.
type trackedSecrets struct {
	mu      sync.RWMutex
	entries []trackedSecret
}

type trackedSecret struct {
	value string
	label string
}

func (s *trackedSecrets) add(label, value string) {
	if len(value) < 8 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := trackedSecret{value: value, label: label}
	for i, current := range s.entries {
		if current.value == value {
			return
		}
		// A rotated credential can share its prefix with the previous one.
		if len(current.value) < len(value) {
			s.entries = slices.Insert(s.entries, i, entry)
			return
		}
	}
	s.entries = append(s.entries, entry)
}

func (s *trackedSecrets) addProvider(provider string, credential modelCredential) {
	label := credential.source
	if label == "stored key" {
		label = strings.ToUpper(provider)
	}
	s.add(label, credential.value)
}

func (s *trackedSecrets) addLogin(provider string, login Login) {
	label := "login:" + provider
	s.add(label, login.Access)
	s.add(label, login.Refresh)
}

func (s *trackedSecrets) count(env environment) int {
	values := map[string]struct{}{}
	for _, value := range env.secretEntries {
		values[value] = struct{}{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, entry := range s.entries {
		values[entry.value] = struct{}{}
	}
	return len(values)
}

func (s *trackedSecrets) redact(text string) string {
	if s == nil {
		return text
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, secret := range s.entries {
		text = strings.ReplaceAll(text, secret.value, "[REDACTED:"+secret.label+"]")
	}
	return text
}

func (env environment) secretFile() string {
	if name := env.get("ADA_KEYCHAIN_FILE"); name != "" {
		return name
	}
	return filepath.Join(env.dataDir(), "secrets.json")
}

func GetSecret(name string) (string, error) { return environment(nil).getSecret(name) }

func (env environment) getSecret(name string) (string, error) {
	return env.readSecrets().get(name)
}

type secretReader struct {
	items           map[string]string
	fileOrder       []string
	fileErr         error
	fileOnly        bool
	missingKeychain map[string]struct{}
}

func (env environment) readSecrets() secretReader {
	r := secretReader{fileOnly: env.get("ADA_KEYCHAIN_FILE") != ""}
	secretMu.Lock()
	entries, err := readSecretFile(env.secretFile())
	secretMu.Unlock()
	r.fileErr = err
	r.fileOrder = entries.order
	r.items = make(map[string]string, len(entries.values))
	for name, entry := range entries.values {
		r.items[name] = configString(entry)
	}
	return r
}

func readSecretFile(path string) (orderedObject[json.RawMessage], error) {
	var items orderedObject[json.RawMessage]
	data, err := readFileLimited(path, secretFileLimit)
	if errors.Is(err, os.ErrNotExist) {
		return items, nil
	}
	if errors.Is(err, errFileTooBig) {
		return items, errInvalidSecretFile
	}
	if err != nil {
		return items, err
	}
	if !wire.ValidJSONDocument(data) {
		return items, errInvalidSecretFile
	}
	if err := json.Unmarshal(data, &items); err != nil || items.values == nil {
		return orderedObject[json.RawMessage]{}, errInvalidSecretFile
	}
	return items, nil
}

func (r secretReader) get(name string) (string, error) {
	// A failed keychain write can leave the older value in the keychain.
	if v := r.items[name]; v != "" {
		return v, nil
	}
	v, err := r.keychainValue(name)
	if errors.Is(err, keyring.ErrNotFound) && r.fileErr != nil && !errors.Is(r.fileErr, errInvalidSecretFile) {
		return "", r.fileErr
	}
	return v, err
}

func (r secretReader) keychainValue(name string) (string, error) {
	if _, missing := r.missingKeychain[name]; r.fileOnly || missing {
		return "", keyring.ErrNotFound
	}
	service, account := nativeSecretKey(name)
	v, err := systemKeychain.get(service, account)
	if service == "ada" && errors.Is(err, keyring.ErrNotFound) {
		v, err = systemKeychain.get("ada:"+name, "ada")
	}
	if err == nil {
		return v, nil
	}
	// The macOS security command returns the low byte of errSecInteractionNotAllowed (-25308).
	if exit, ok := errors.AsType[*exec.ExitError](err); runtime.GOOS == "darwin" && ok && exit.ExitCode() == 36 {
		return "", errKeychainInteraction
	}
	return "", keyring.ErrNotFound
}

// storedSecretNames checks saved items independently of the credential source in use.
func (r secretReader) storedSecretNames(names []string) []string {
	var stored []string
	known := make(map[string]bool, len(names))
	for _, name := range names {
		known[name] = true
	}
	for _, name := range r.fileOrder {
		if known[name] {
			stored = append(stored, name)
			delete(known, name)
		}
	}
	if len(known) == 0 || r.fileOnly || runtime.GOOS == "darwin" {
		return stored
	}
	enumerated := true
	switch runtime.GOOS {
	case "linux":
		names = linuxSecretNames()
	case "windows":
		names = windowsSecretNames()
	default:
		enumerated = false
	}
	for _, name := range names {
		if !known[name] {
			continue
		}
		if !enumerated {
			if _, err := r.keychainValue(name); err != nil {
				continue
			}
		}
		stored = append(stored, name)
		delete(known, name)
	}
	return stored
}

func (r secretReader) storedSecretSet(names []string) map[string]bool {
	stored := r.storedSecretNames(names)
	set := make(map[string]bool, len(stored))
	for _, name := range stored {
		set[name] = true
	}
	return set
}

func windowsSecretNames() []string {
	items, err := wincred.FilteredList("ada:*")
	if err != nil {
		return nil
	}
	var names []string
	for _, item := range items {
		name, ok := strings.CutPrefix(item.TargetName, "ada:")
		if !ok {
			continue
		}
		if item.UserName == "ada" {
			name = strings.TrimSuffix(name, ":ada")
		}
		names = append(names, name)
	}
	return names
}

var batchKeychainName = regexp.MustCompile(`^[a-zA-Z0-9_./:-]{1,512}$`)

// A catalog listing may check hundreds of missing keys. Look up their item
// attributes together, then read the keys that exist through the normal path.
func (r *secretReader) checkKeychain(names []string) {
	if runtime.GOOS != "darwin" || r.fileOnly || len(names) < 2 {
		return
	}
	var input, diagnostics strings.Builder
	expected := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, duplicate := expected[name]; duplicate || r.items[name] != "" || !batchKeychainName.MatchString(name) {
			continue
		}
		expected[name] = struct{}{}
		input.WriteString("find-generic-password -s ada -a " + name + "\n")
		input.WriteString("find-generic-password -a ada -s ada:" + name + "\n")
	}
	if len(expected) < 2 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/security", "-qi")
	cmd.Stdin = strings.NewReader(input.String())
	cmd.Stderr = &diagnostics
	out, err := cmd.Output()
	if err != nil {
		// errSecItemNotFound (-25300) can be the final command's status.
		if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 44 {
			return
		}
	}
	r.missingKeychain = missingKeychainNames(expected, string(out), diagnostics.String())
}

func missingKeychainNames(expected map[string]struct{}, output, diagnostics string) map[string]struct{} {
	const accountPrefix = `"acct"<blob>="`
	const servicePrefix = `"svce"<blob>="`
	const notFound = "security: SecKeychainSearchCopyNext: The specified item could not be found in the keychain."
	missing := maps.Clone(expected)
	seen := make(map[[2]string]bool)
	var account string
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if field, ok := strings.CutPrefix(line, accountPrefix); ok {
			account = strings.TrimSuffix(field, `"`)
		}
		if field, ok := strings.CutPrefix(line, servicePrefix); ok {
			service := strings.TrimSuffix(field, `"`)
			item := [2]string{service, account}
			name := account
			if service != "ada" {
				legacyName, prefixed := strings.CutPrefix(service, "ada:")
				if !prefixed || account != "ada" {
					return nil
				}
				name = legacyName
			}
			if _, requested := expected[name]; !requested || seen[item] {
				return nil
			}
			seen[item] = true
			delete(missing, name)
			account = ""
		}
	}
	notFoundCount := 0
	for line := range strings.SplitSeq(diagnostics, "\n") {
		switch strings.TrimSpace(line) {
		case notFound:
			notFoundCount++
		case "":
		default:
			return nil
		}
	}
	// Only skip individual lookups when every requested item was accounted for.
	if notFoundCount+len(seen) != 2*len(expected) {
		return nil
	}
	return missing
}

func SetSecret(name, value string) error {
	_, err := SaveSecret(name, value)
	return err
}

func SaveSecret(name, value string) (string, error) {
	return environment(nil).saveSecret(name, value)
}

func nativeSecretKey(name string) (service, account string) {
	// On Windows go-keyring joins service and account with a colon. Reserve
	// targets ending in :ada so they cannot overwrite another name's old entry.
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" || (runtime.GOOS == "windows" && !strings.HasSuffix(ASCIILower(name), ":ada")) {
		return "ada", name
	}
	return "ada:" + name, "ada"
}

func deleteKeychainSecret(name string) error {
	service, account := nativeSecretKey(name)
	legacyRemoved := false
	if service == "ada" {
		err := systemKeychain.delete("ada:"+name, "ada")
		if err != nil && !errors.Is(err, keyring.ErrNotFound) {
			return err
		}
		legacyRemoved = err == nil
	}
	err := systemKeychain.delete(service, account)
	if legacyRemoved && errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}

// DeleteStoredProviderKey removes the saved item even when it has no usable value.
func (c Config) DeleteStoredProviderKey(name string) (path string, removed bool, err error) {
	path = c.env.secretFile()
	fileOnly := c.env.get("ADA_KEYCHAIN_FILE") != ""
	previous, err := updateSecretFile(path, name, "")
	nativeRemoved := !fileOnly && deleteKeychainSecret(name) == nil
	if err != nil {
		if nativeRemoved && errors.Is(err, errInvalidSecretFile) {
			return "", true, nil
		}
		return "", nativeRemoved, err
	}
	if previous != nil && (fileOnly || configString(previous) != "") {
		return path, true, nil
	}
	return "", previous != nil || nativeRemoved, nil
}

func (env environment) saveSecret(name, value string) (string, error) {
	path := env.secretFile()
	storedPath := path
	if env.get("ADA_KEYCHAIN_FILE") == "" {
		service, account := nativeSecretKey(name)
		if value == "" {
			err := deleteKeychainSecret(name)
			if err != nil && !errors.Is(err, keyring.ErrNotFound) {
				if _, fileErr := os.Stat(path); fileErr != nil {
					return "", err
				}
			}
		} else if err := systemKeychain.set(service, account, value); err == nil {
			if service == "ada" {
				_ = systemKeychain.delete("ada:"+name, "ada")
			}
			if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
				return "", nil
			}
			storedPath, value = "", ""
		}
	}
	_, err := updateSecretFile(path, name, value)
	if storedPath == "" && errors.Is(err, errInvalidSecretFile) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return storedPath, nil
}

func updateSecretFile(path, name, value string) (json.RawMessage, error) {
	secretMu.Lock()
	defer secretMu.Unlock()
	if value == "" {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	lock, err := lockConfigFile(path)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	items, err := readSecretFile(path)
	if err != nil {
		return nil, err
	}
	previous, exists := items.values[name]
	if value == "" {
		if !exists {
			return nil, nil
		}
		delete(items.values, name)
		items.order = slices.DeleteFunc(items.order, func(key string) bool { return key == name })
	} else {
		if exists && configString(previous) == value {
			return previous, nil
		}
		// Preserve entries this version doesn't interpret and their numeric precision.
		encoded, _ := json.Marshal(value)
		items.set(name, encoded)
	}
	b, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	if len(b) > secretFileLimit {
		return nil, errFileTooBig
	}
	return previous, atomicWrite(path, b, 0600)
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	return writeAtomicFile(path, data, mode, os.Rename)
}

func writeAtomicFile(path string, data []byte, mode os.FileMode, publish func(string, string) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".ada-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(data)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return publish(f.Name(), path)
}

func (env environment) secretEntries(yield func(string, string) bool) {
	for _, entry := range env.entries() {
		k, v, _ := strings.Cut(entry, "=")
		if len(v) >= 8 && secretEnv(k, v) && !yield(k, v) {
			return
		}
	}
}

func Redact(s string) string { return environment(nil).redact(s) }

// Redact removes credentials from the configured environment and the running kernel.
func (c Config) Redact(text string) string { return c.env.redact(c.secrets.redact(text)) }

func (env environment) redact(s string) string {
	for k, v := range env.secretEntries {
		s = strings.ReplaceAll(s, v, "[REDACTED:"+k+"]")
	}
	return tokenPattern.ReplaceAllString(s, "[REDACTED:${1}${2}${3}]")
}

func secretEnv(name, value string) bool {
	k := strings.ToUpper(name)
	for _, marker := range [...]string{"KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "AUTH", "COOKIE", "SESSION"} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	return k == "GITHUB_PAT" || k == "SSH_AGENT_PID" || looksLikeSecret(value)
}

func looksLikeSecret(value string) bool {
	if len(value) >= 16 {
		for _, prefix := range [...]string{"sk-", "sk_", "ghp_", "gho_", "ghs_", "github_pat_", "xox", "AKIA", "glpat-", "AIza", "eyJ"} {
			if strings.HasPrefix(value, prefix) {
				return true
			}
		}
	}
	if len(value) < 32 || strings.ContainsAny(value, " /\\") {
		return false
	}
	var lower, upper, digit bool
	for _, char := range value {
		switch {
		case 'a' <= char && char <= 'z':
			lower = true
		case 'A' <= char && char <= 'Z':
			upper = true
		case '0' <= char && char <= '9':
			digit = true
		}
	}
	return lower && upper && digit
}

func (env environment) clean() []string {
	var entries []string
	for _, p := range env.entries() {
		k, v, _ := strings.Cut(p, "=")
		if !secretEnv(k, v) {
			entries = append(entries, p)
		}
	}
	return entries
}
