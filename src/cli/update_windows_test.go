package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsUpdateKeepsBackupDirectory(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "ada.exe")
	staged := filepath.Join(dir, "staged.exe")
	backup := exe + ".old"
	if err := os.WriteFile(exe, []byte("installed version"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(staged, []byte("new version"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(backup, 0700); err != nil {
		t.Fatal(err)
	}

	if err := replaceUpdateBinary(staged, exe); err == nil {
		t.Error("the update succeeded with a directory at the backup path")
	}
	if info, err := os.Stat(backup); err != nil || !info.IsDir() {
		t.Errorf("the backup directory changed: %v, %v", info, err)
	}
	if content, err := os.ReadFile(exe); err != nil || string(content) != "installed version" {
		t.Errorf("the installed version changed to %q, %v", content, err)
	}
}

func TestWindowsUpdateRemovesBackupFileOnLongPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("a", 120), strings.Repeat("b", 120))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(dir, "ada.exe.old")
	if err := os.WriteFile(backup, []byte("previous version"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := removeUpdateBackup(backup); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("backup file remains: %v", err)
	}
}
