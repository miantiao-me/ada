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

func TestAgentProfileTools(t *testing.T) {
	for _, tc := range []struct {
		tools string
		want  []string
	}{
		{"inherit", nil},
		{"[]", []string{}},
		{"\n  - read\n  - '*_lookup'", []string{"read", "*_lookup"}},
	} {
		p, err := ParseAgentProfile("reader", "---\ndescription: Reader\nnetwork: false # local only\ntools: "+tc.tools+"\n---\nBody")
		if err != nil || p.Network || !slices.Equal(p.Tools, tc.want) || (p.Tools == nil) != (tc.want == nil) {
			t.Errorf("tools %q = %+v, %v", tc.tools, p, err)
		}
	}
	for _, field := range []string{"tools: {}", "tools: [[]]", "tools: []\ntools: inherit", "network: [false]", "invalid\x1bfield"} {
		if _, err := ParseAgentProfile("reader", "---\ndescription: Reader\n"+field+"\n---\n"); err == nil || strings.ContainsRune(err.Error(), '\x1b') {
			t.Errorf("unsafe field %q, err = %v", field, err)
		}
	}
}
