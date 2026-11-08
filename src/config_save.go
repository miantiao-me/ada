package ada

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/gofrs/flock"

	"github.com/miantiao-me/ada/src/wire"
)

func lockConfigFile(path string) (*flock.Flock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	lock := flock.New(path + ".lock")
	if err := lock.Lock(); err != nil {
		return nil, err
	}
	return lock, nil
}

// Resolve symlinks before cleaning the path, including when the target has not been created yet.
func resolveWriteTarget(path string) (string, error) {
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		path = HostWorkspacePath(cwd, path)
	}
	var missing []string
	links := 0
	for {
		volume := len(filepath.VolumeName(path))
		for len(path) > volume+1 && os.IsPathSeparator(path[len(path)-1]) {
			path = path[:len(path)-1]
		}
		target, err := ResolveExistingPath(path)
		if err == nil {
			missing = append(missing, canonicalFileSpelling(target))
			slices.Reverse(missing)
			return filepath.Join(missing...), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		dir, name := filepath.Split(path)
		if link, linkErr := os.Readlink(path); linkErr == nil {
			links++
			if links >= 40 {
				return "", errors.New("too many symbolic links")
			}
			if !filepath.IsAbs(link) {
				link = joinPathSpelling(dir, link)
			}
			path = link
			continue
		}
		if name == "" {
			return "", err
		}
		missing = append(missing, name)
		path = dir
	}
}

func readEditableConfig(path string) (map[string]any, error) {
	body, err := readConfigDocument(path)
	if err != nil {
		if errors.Is(err, errInvalidConfigJSON) {
			return nil, fmt.Errorf("%w: %v", ErrSettingNotObject, err)
		}
		return nil, err
	}
	data := map[string]any{}
	if body != nil {
		if err := wire.UnmarshalExact(body, &data); err != nil || data == nil {
			return nil, fmt.Errorf("%s: %w", path, ErrSettingNotObject)
		}
		wire.NormalizeJSONNumbers(data, false)
	}
	return data, nil
}

func writeConfigJSON(path string, value map[string]any) error {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return err
	}
	data := wire.EscapeJSONControls(buf.String())
	if len(data) > maxConfigFileBytes {
		return fmt.Errorf("%s: %w", path, errFileTooBig)
	}
	// A rename can replace a read-only file when its directory is writable.
	existing, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err == nil {
		if err := existing.Close(); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return atomicWrite(path, []byte(data), 0600)
}

func addPermissionRules(path, cwd string, rules []string) error {
	path, err := resolveWriteTarget(path)
	if err != nil {
		return errors.New("WriteFailed")
	}
	lock, err := lockConfigFile(path)
	if err != nil {
		return errors.New("WriteFailed")
	}
	defer lock.Close()

	notAnObject := errors.New("NotAnObject")
	root, err := readEditableConfig(path)
	if err != nil {
		return notAnObject
	}
	project, ok := configChildObject(root, cwd)
	if !ok {
		return notAnObject
	}
	permissions, ok := configChildObject(project, "permissions")
	if !ok {
		return notAnObject
	}
	var allow []any
	if value, exists := permissions["allow"]; exists {
		allow, ok = value.([]any)
		if !ok {
			return notAnObject
		}
	}
	previous := len(allow)
	for _, rule := range rules {
		if !slices.Contains(allow, any(rule)) {
			allow = append(allow, rule)
		}
	}
	if len(allow) == previous {
		return nil
	}
	permissions["allow"] = allow
	project["permissions"] = permissions
	root[cwd] = project
	if err := writeConfigJSON(path, root); err != nil {
		return errors.New("WriteFailed")
	}
	return nil
}

func configChildObject(parent map[string]any, key string) (map[string]any, bool) {
	value, exists := parent[key]
	if !exists {
		return map[string]any{}, true
	}
	child, ok := value.(map[string]any)
	return child, ok
}

// SaveSetting preserves the user's unrelated configuration entries.
func SaveSetting(cwd, key string, value any) error {
	_, err := SaveSettingPath(cwd, key, value)
	return err
}

// ErrSettingNotObject reports that the selected settings file cannot be edited as a JSON object.
var ErrSettingNotObject = errors.New("the config file is not a JSON object")

func SaveSettingPath(cwd, key string, value any) (string, error) {
	path := joinPathSpelling(ConfigDir(), "config.json")
	projectPath := ProjectConfig(cwd)
	projectBody, _ := readConfigDocument(projectPath)
	if configObject(projectBody)[key] != nil {
		path = projectPath
	}
	target, err := resolveWriteTarget(path)
	if err != nil {
		return "", err
	}
	if path == projectPath {
		root, err := resolveWriteTarget(cwd)
		if err != nil {
			return "", err
		}
		if !contained(root, target) || environment(nil).protectedWorkspacePath(root, target) {
			return "", errors.New("project config must resolve to a writable configuration file inside the workspace")
		}
	}
	lock, err := lockConfigFile(target)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	data, err := readEditableConfig(target)
	if err != nil {
		return "", err
	}
	if current, exists := data[key]; exists && wire.JSON(current) == wire.JSON(value) {
		return path, nil
	}
	data[key] = value
	return path, writeConfigJSON(target, data)
}
