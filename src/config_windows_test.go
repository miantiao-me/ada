package ada

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEmbeddedConfigUsesWindowsUserProfile(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "用户")
	dir := filepath.Join(profile, ".config", "ada")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"model":"deepseek/deepseek-flash","effort":"low"}`), 0600); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(profile, "saved.db")
	cfg, err := LoadConfigWithEnvironment(t.TempDir(), []string{
		"UserProfile=" + profile,
		"HOME=" + t.TempDir(),
		"ada_Model=anthropic/claude-opus-5-5",
		"ada_Db=" + db,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Effort != "low" || cfg.Model != "anthropic/claude-opus-5-5" || cfg.DefaultDB() != db {
		t.Fatalf("embedded settings = %q, %q, %q", cfg.Effort, cfg.Model, cfg.DefaultDB())
	}
}
