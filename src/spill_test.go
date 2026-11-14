package ada

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSavedToolOutputRetainsResultsWhenACallIDIsReused(t *testing.T) {
	dir := t.TempDir()
	callID := "call.report:测试/preview"
	first, err := saveToolOutput(dir, callID, "Original command output.")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := filepath.Base(first), "call_report________preview.txt"; got != want {
		t.Fatalf("saved filename = %q, want %q", got, want)
	}
	second, err := saveToolOutput(dir, callID, "Command output after rewind.")
	if err != nil {
		t.Fatal(err)
	}
	if first == second || filepath.Dir(second) != dir {
		t.Fatalf("the second result used %q after the first used %q", second, first)
	}
	for path, want := range map[string]string{first: "Original command output.", second: "Command output after rewind."} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Errorf("saved output %s = %q, %v, want %q", path, data, err, want)
		}
	}
}
