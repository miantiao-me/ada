package ada

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsVolumeRelativePaths(t *testing.T) {
	const cwd = `C:\Work\Project`
	for _, tc := range []struct{ path, want string }{
		{`Src\Note.txt`, `C:\Work\Project\Src\Note.txt`},
		{`\Src\Note.txt`, `C:\Src\Note.txt`},
		{`/Src/Note.txt`, `C:\Src\Note.txt`},
		{`C:Src\Note.txt`, `C:\Work\Project\Src\Note.txt`},
		{`c:..\Note.txt`, `C:\Work\Note.txt`},
		{`C:`, cwd},
		{`D:..\Note.txt`, `D:\Note.txt`},
		{`D:\Src\Note.txt`, `D:\Src\Note.txt`},
		{`\\Server\Share\Note.txt`, `\\Server\Share\Note.txt`},
	} {
		if got := AbsoluteFilePath(cwd, tc.path); got != tc.want {
			t.Errorf("resolving %q from %q gave %q, want %q", tc.path, cwd, got, tc.want)
		}
	}
}

func TestWindowsVolumeRelativeFileLookup(t *testing.T) {
	cwd := t.TempDir()
	note := filepath.Join(cwd, "Note.txt")
	if err := os.WriteFile(note, []byte("Fixture note.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	volume := filepath.VolumeName(cwd)
	env := environment(nil)
	for _, path := range []string{strings.TrimPrefix(note, volume), volume + "Note.txt"} {
		resolved, err := env.resolveFileToolPath(cwd, path, "fs.read")
		if err != nil {
			t.Fatalf("resolve %q: %v", path, err)
		}
		result := env.readPath(cwd, resolved.resolved, path, 0, 0)
		if result.IsError || !strings.Contains(result.Content, "Fixture note.") {
			t.Errorf("read %q: %s", path, result.Content)
		}
	}
}

func TestWindowsEmbeddedWorkspaceFollowsHostDirectory(t *testing.T) {
	first, second, shared := t.TempDir(), t.TempDir(), t.TempDir()
	firstWorkspace, secondWorkspace := filepath.Join(first, "workspace"), filepath.Join(second, "workspace")
	for _, workspace := range []string{firstWorkspace, secondWorkspace} {
		if err := os.Mkdir(workspace, 0755); err != nil {
			t.Fatal(err)
		}
	}
	volume := filepath.VolumeName(first)
	for _, tc := range []struct{ name, path, initial, resumed string }{
		{"relative", "workspace", firstWorkspace, secondWorkspace},
		{"drive-relative", volume + "workspace", firstWorkspace, secondWorkspace},
		{"root-relative", strings.TrimPrefix(shared, volume), shared, shared},
		{"absolute", shared, shared, shared},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := Kernel{CWD: tc.initial, Config: Config{hostWorkspaceBase: first}}
			if startup := k.Config.workspaceDirectory(k.CWD, tc.path); !strings.EqualFold(startup, tc.initial) {
				t.Fatalf("startup directory = %q, want %q", startup, tc.initial)
			}
			session, config := k.sessionForTurn(Session{ID: "fixture", CWD: tc.path}, second)
			scope := Scope{Session: session, Config: config}
			// A host path can contain an 8.3 alias. Only the session resolves it.
			resolved, err := filepath.EvalSymlinks(tc.resumed)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.EqualFold(session.CWD, resolved) {
				t.Fatalf("resumed workspace = %q, want %q", session.CWD, resolved)
			}
			if got := scope.processDirectory(); !strings.EqualFold(got, tc.resumed) {
				t.Fatalf("process directory = %q, want %q", got, tc.resumed)
			}
			if scope.workspacePath() != tc.path {
				t.Errorf("workspace spelling = %q, want %q", scope.workspacePath(), tc.path)
			}
		})
	}
}

func TestWindowsStoreReopensVolumeRelativePaths(t *testing.T) {
	root := t.TempDir()
	host := filepath.Join(root, "host")
	nested, shared := filepath.Join(host, "nested"), filepath.Join(root, "shared")
	for _, dir := range []string{nested, shared} {
		if err := os.MkdirAll(filepath.Join(dir, "child"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(host)
	volume := filepath.VolumeName(root)
	for _, tc := range []struct{ name, path, canonical string }{
		{"drive-relative", volume + `nested\child\..\session.db`, filepath.Join(nested, "session.db")},
		{"root-relative", strings.TrimPrefix(shared, volume) + `\child\..\session.db`, filepath.Join(shared, "session.db")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := OpenStore(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			session, err := store.NewSession(host)
			store.Close()
			if err != nil {
				t.Fatal(err)
			}
			store, err = OpenStore(tc.canonical)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			if reopened, err := store.Session(session.ID); err != nil || reopened.ID != session.ID {
				t.Fatalf("reopen %q through %q: %v", tc.path, tc.canonical, err)
			}
		})
	}
}

func TestWindowsExistingPathResolvesLinkOnItsVolume(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "project")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(target, "note.txt")
	writeConfigFixture(t, note, "fixture note")
	alias := filepath.Join(dir, "workspace")
	createTestSymlink(t, target, alias)
	path := filepath.Join(alias, "note.txt")
	for _, resolve := range []func(string) (string, error){ResolveExistingPath, finalWindowsFilePath} {
		got, err := resolve(path)
		if err != nil || !strings.EqualFold(got, note) {
			t.Fatalf("resolve %s = %q, %v, want %q", path, got, err, note)
		}
	}
	if err := os.Remove(note); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveExistingPath(path); !os.IsNotExist(err) {
		t.Fatalf("resolve missing file under the link = %v, want a missing file error", err)
	}
}
