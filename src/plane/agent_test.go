package plane

import (
	"slices"
	"strings"
	"testing"
)

func TestAgentProfilePreservesUnicodeWhitespace(t *testing.T) {
	profile, err := ParseAgentProfile("reader", "\t---\r\n"+
		"description: \u3000审阅\u00a0\t\r\n"+
		"tools: [\u00a0read, glob]\r\n"+
		"---\r\n \u3000保留指令\u00a0\r\n")
	if err != nil {
		t.Fatal(err)
	}
	if profile.Description != "\u3000审阅\u00a0" || profile.Prompt != "\u3000保留指令\u00a0" ||
		!slices.Equal(profile.Tools, []string{"\u00a0read", "glob"}) {
		t.Fatalf("profile lost whitespace: %+v", profile)
	}
}

func TestAgentProfileRequiresCanonicalFields(t *testing.T) {
	for _, field := range []string{"steps: 3", "permission_mode: ask", "mode: read_only", "spawn: yes", "network: no"} {
		if _, err := ParseAgentProfile("reader", "---\ndescription: Reader\n"+field+"\n---\n"); err == nil {
			t.Errorf("accepted %q", field)
		}
	}
}

func TestAgentProfileDiagnosticsKeepCompleteCharacters(t *testing.T) {
	for _, test := range []struct{ header, diagnostic string }{
		{strings.Repeat("说明\"", 15), "expected key: value, got \"" + strings.Repeat("说明\"", 8) + "说\""},
		{"mode: yolo\t\"extra\"", "mode must be inherit, ask, auto, yolo or read-only (got \"yolo\t\"extra\"\")"},
		{"\u00a0mode: ask", "unknown key \"\u00a0mode\""},
		{"invalid\x1bfield", "expected key: value, got \"invalid\\x1bfield\""},
	} {
		_, err := ParseAgentProfile("reader", "---\ndescription: Reader\n"+test.header+"\n---\n")
		if err == nil || err.Error() != test.diagnostic {
			t.Errorf("diagnostic for %q = %v, want %q", test.header, err, test.diagnostic)
		}
	}
}
