package ada

import (
	"slices"
	"testing"
)

func TestShellApprovalRulesMatchEverySegment(t *testing.T) {
	command := `printf 'first; example\n' && echo second | cat; echo second again; : fixture`
	rules := alwaysRules("bash", command, "", t.TempDir())
	want := []string{"bash(printf *)", "bash(echo second *)", "bash(cat *)", "bash(: fixture *)"}
	if !slices.Equal(rules, want) {
		t.Fatalf("approval rules for %q = %v, want %v", command, rules, want)
	}
	if !shellAllowed(rules, command) || !shellAllowed(rules, `printf 'another line\n' && echo second | cat`) {
		t.Fatal("approved shell rules did not cover the repeated command chain")
	}
	if shellAllowed(rules, `printf 'another line\n' && echo different | cat`) {
		t.Fatal("approved shell rules covered a different subcommand")
	}
}

func TestShellApprovalKeepsDynamicCommandsInteractive(t *testing.T) {
	for _, command := range []string{
		`echo "$(printf value)"`,
		`echo value > file.txt`,
		`echo value && env printf value`,
		`go run .`,
	} {
		if rules := alwaysRules("bash", command, "", t.TempDir()); len(rules) != 0 {
			t.Errorf("approval rules for %q = %v, want none", command, rules)
		}
		if shellAllowed([]string{"bash(echo *)", "bash(env *)", "bash(go run *)"}, command) {
			t.Errorf("wildcards allowed %q without approval", command)
		}
	}
}
