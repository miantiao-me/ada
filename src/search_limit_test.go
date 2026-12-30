package ada

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestGlobKeepsNewestFilesAndCountsAllMatches(t *testing.T) {
	files := map[string]string{"private.txt": "", "skip.go": ""}
	for i := range searchLimit + 4 {
		files[fmt.Sprintf("%03d.txt", i)] = ""
	}
	dir, s := globFixture(t, files)
	s.Config.Permissions.Deny = []string{"read(private.txt)"}
	// The two newest matches arrive after the first 200, with equal timestamps.
	later := time.Unix(345600, 0)
	for _, name := range []string{"201.txt", "203.txt"} {
		if err := os.Chtimes(filepath.Join(dir, name), later, later); err != nil {
			t.Fatal(err)
		}
	}
	input := wire.Object{"pattern": "*.txt"}
	var want strings.Builder
	want.WriteString("201.txt\n203.txt\n")
	for i := range searchLimit - 2 {
		fmt.Fprintf(&want, "%03d.txt\n", i)
	}
	want.WriteString("[4 more files; narrow the pattern]\n" + searchNote(1))
	if got := globTool(t.Context(), s, dir, input); got.IsError || got.Content != want.String() {
		t.Fatalf("glob = %+v, want %q", got, want.String())
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := globTool(ctx, s, dir, input); !got.IsError || !strings.Contains(got.Content, "cancelled") {
		t.Fatalf("canceled glob = %+v", got)
	}
}
