package ada

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePathKeepsTheRequestedHardLink(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	originalDir := filepath.Join(root, "original")
	aliasDir := filepath.Join(root, "links")
	for _, dir := range []string{originalDir, aliasDir} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	original := filepath.Join(originalDir, "Café.txt")
	alias := filepath.Join(aliasDir, "Alias.txt")
	if err := os.WriteFile(original, []byte("Shared file"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(original, alias); err != nil {
		t.Skipf("creating a test hard link: %v", err)
	}

	for _, paths := range []struct {
		original string
		query    string
	}{
		{original, original},
		{alias, alias},
		{original, filepath.Join(originalDir, "Cafe\u0301.txt")},
		{alias, filepath.Join(aliasDir, "ALIAS.TXT")},
	} {
		if _, err := os.Stat(paths.query); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(paths.original)
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != 1 {
			t.Fatalf("reading the saved name in %q: %v, %v", dir, files, err)
		}
		want := filepath.Join(dir, files[0].Name())
		for range 32 {
			// Looking up both names exercises the shared vnode before resolution.
			for _, name := range []string{alias, original} {
				if _, err := os.Stat(name); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := ResolvePath(root, paths.query); err != nil || got != want {
				t.Fatalf("resolving %q gave %q, %v; want %q", paths.query, got, err, want)
			}
		}
	}
}
