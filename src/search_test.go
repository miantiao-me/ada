package ada

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestGrepMatchesPatternsAndLineCounts(t *testing.T) {
	tmp := t.TempDir()
	dir, err := ResolvePath(tmp, tmp)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"words.txt":   "a needle here\nxneedle needlex\n猫\n\x1b Escape\na\vb\n",
		"crlf.txt":    "needle\r\nnot a match\r\n",
		"utf8.txt":    "é",
		"line.txt":    "x\n",
		"count.txt":   strings.Repeat("a", 1020) + "z",
		"kelvin.txt":  "K",
		"fold.txt":    "ÉΩЯ-\n",
		"invalid.txt": "\xff",
		"mixed.txt":   "incomplete \xe2\x82\nreal �\n",
		"class.txt":   "D]\n0\n-\n猫\n",
		"legacy.txt":  strings.Repeat("\x80", 510) + "\nvisible marker\n",
		"long.txt":    strings.Repeat("a", 499) + "猫 remaining\n",
		"fixture.kt":  "kotlin fixture marker\n",
	}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s := Scope{Session: Session{CWD: dir}}
	for _, tc := range []struct {
		name   string
		args   wire.Object
		want   string
		failed bool
	}{
		{"directed boundaries", wire.Object{"pattern": "\\<needle\\>", "path": "words.txt", "output_mode": "content"}, "words.txt:1:a needle here\n", false},
		{"negative directed boundary", wire.Object{"pattern": "\\>needle", "path": "words.txt"}, "No matches found", false},
		{"named group", wire.Object{"pattern": "(?'term'\\<needle)\\>", "path": "words.txt"}, "words.txt\n", false},
		{"maximum group depth", wire.Object{"pattern": strings.Repeat("(", 199) + "(?i)NEEDLE" + strings.Repeat(")", 199), "path": "words.txt"}, "words.txt\n", false},
		{"excess group depth after scoped flags", wire.Object{"pattern": strings.Repeat("(", 199) + "(?i:NEEDLE)" + strings.Repeat(")", 199)}, "invalid regular expression at offset 203: pattern nested too deeply", true},
		{"Unicode escapes", wire.Object{"pattern": "(?:\\u{732B}|\\u732B|\\U0000732B)", "path": "words.txt"}, "words.txt\n", false},
		{"escaped space", wire.Object{"pattern": "a[\\s]b", "path": "words.txt"}, "words.txt\n", false},
		{"escape control code", wire.Object{"pattern": "\\e Escape", "path": "words.txt"}, "words.txt\n", false},
		{"lookaround error offset", wire.Object{"pattern": "猫x(?=z)"}, "invalid regular expression at offset 4: look-around is not supported", true},
		{"unclosed class error offset", wire.Object{"pattern": "é[abc"}, "invalid regular expression at offset 2: unclosed character class", true},
		{"character set cannot end a range", wire.Object{"pattern": `[é-\d]`}, "invalid regular expression at offset 4: invalid range in character class", true},
		{"POSIX set cannot end a range", wire.Object{"pattern": `(?i)[a-[:lower:]]`}, "invalid regular expression at offset 7: invalid range in character class", true},
		{"backward range points to its first character", wire.Object{"pattern": `[猫-\u732A]`}, "invalid regular expression at offset 1: invalid range in character class", true},
		{"mixed-case POSIX syntax matches literal characters", wire.Object{"pattern": `[[:DIGIT:]]`, "path": "class.txt", "output_mode": "content"}, "class.txt:1:D]\n", false},
		{"unknown lowercase POSIX name", wire.Object{"pattern": `é[[:bogus:]]`}, "invalid regular expression at offset 3: unknown POSIX class", true},
		{"set followed by a hyphen", wire.Object{"pattern": `[[:digit:]-a]`, "path": "class.txt", "output_mode": "content"}, "class.txt:2:0\nclass.txt:3:-\n", false},
		{"backreference", wire.Object{"pattern": "(foo)\\1"}, "invalid regular expression at offset 5: backreferences are not supported", true},
		{"Unicode property", wire.Object{"pattern": "\\pL+"}, "invalid regular expression at offset 0: Unicode property classes are not supported", true},
		{"CRLF line end", wire.Object{"pattern": "needle$", "path": "crlf.txt", "output_mode": "content"}, "No matches found", false},
		{"multiline anchors use the original line start", wire.Object{"pattern": `n|^eedle|^ot|\r\n`, "path": "crlf.txt", "output_mode": "count", "multiline": true}, "crlf.txt:4\n[4 matching lines in 1 files]\n", false},
		{"empty match after a nonempty match", wire.Object{"pattern": ".*", "path": "line.txt", "output_mode": "count", "multiline": true}, "line.txt:2\n[2 matching lines in 1 files]\n", false},
		{"empty matches at byte offsets", wire.Object{"pattern": "x*", "path": "utf8.txt", "output_mode": "count", "multiline": true}, "utf8.txt:3\n[3 matching lines in 1 files]\n", false},
		{"invalid head limit uses default", wire.Object{"pattern": "needle", "path": "words.txt", "head_limit": "invalid", "output_mode": "content"}, "words.txt:1:a needle here\nwords.txt:2:xneedle needlex\n", false},
		{"ASCII uppercase file type", wire.Object{"pattern": "kotlin fixture marker", "type": "KOTLIN"}, "fixture.kt\n", false},
		{"non-ASCII file type", wire.Object{"pattern": "kotlin fixture marker", "type": "Kotlin"}, "unknown file type \"Kotlin\"; use glob instead", true},
		{"quoted unknown file type", wire.Object{"pattern": "needle", "type": `foo"bar`}, `unknown file type "foo"bar"; use glob instead`, true},
		{"clip long legacy text", wire.Object{"pattern": ".", "path": "legacy.txt", "output_mode": "content"}, "legacy.txt:1:\nlegacy.txt:2:visible marker\n", false},
		{"clip long UTF-8 text at a rune boundary", wire.Object{"pattern": ".", "path": "long.txt", "output_mode": "content"}, "long.txt:1:" + strings.Repeat("a", 499) + "\n", false},
		{"long counted repeat", wire.Object{"pattern": "^a{1001,}z$", "path": "count.txt"}, "count.txt\n", false},
		{"nested counted repeat", wire.Object{"pattern": "^a{51}z|^(?:a{51}){20}z$", "path": "count.txt"}, "count.txt\n", false},
		{"large empty repeat", wire.Object{"pattern": "(?:(){1000}){1000}needle", "path": "words.txt"}, "words.txt\n", false},
		{"repeat exceeds maximum", wire.Object{"pattern": "é{5,100001}"}, "invalid regular expression at offset 5: repetition count too large", true},
		{"expanded pattern exceeds maximum", wire.Object{"pattern": "(?:a{1000}){1000}"}, "invalid regular expression at offset 0: pattern too large", true},
		{"alternative branches count toward maximum", wire.Object{"pattern": "(?:a|b){50000}"}, "invalid regular expression at offset 0: pattern too large", true},
		{"Kelvin excluded from ASCII partner", wire.Object{"pattern": "(?i)[k]", "path": "kelvin.txt"}, "No matches found", false},
		{"negated class excludes only its case pair", wire.Object{"pattern": "(?i)[^k]", "path": "kelvin.txt"}, "kelvin.txt\n", false},
		{"matched case partners", wire.Object{"pattern": "(?i)\\u00e9[α-ω][а-я-]", "path": "fold.txt"}, "fold.txt\n", false},
		{"hyphen in folded class", wire.Object{"pattern": "(?i)[é-]$", "path": "fold.txt"}, "fold.txt\n", false},
		{"inline scoped fold changes", wire.Object{"pattern": "(?i:é)(?-i:ω)(?i:я)", "path": "fold.txt"}, "No matches found", false},
		{"replacement matches the real character", wire.Object{"pattern": "\\uFFFD", "path": "mixed.txt", "output_mode": "content"}, "mixed.txt:2:real �\n", false},
		{"positive replacement class skips raw bytes", wire.Object{"pattern": "[�]", "path": "invalid.txt"}, "No matches found", false},
		{"negative replacement class matches raw bytes", wire.Object{"pattern": "[^�]", "path": "invalid.txt"}, "invalid.txt\n", false},
		{"raw bytes are not Unicode scalars", wire.Object{"pattern": "[\\x{0}-\\x{10ffff}]", "path": "invalid.txt"}, "No matches found", false},
		{"class with only raw bytes", wire.Object{"pattern": "[^\\x{0}-\\x{10ffff}]", "path": "invalid.txt", "output_mode": "count", "multiline": true}, "invalid.txt:1\n[1 matching lines in 1 files]\n", false},
		{"negative shorthand matches raw bytes", wire.Object{"pattern": "\\W", "path": "invalid.txt"}, "invalid.txt\n", false},
		{"outer negation excludes raw bytes", wire.Object{"pattern": "[^\\W]", "path": "invalid.txt"}, "No matches found", false},
		{"negative POSIX class matches raw bytes", wire.Object{"pattern": "[[:^ascii:]]", "path": "invalid.txt"}, "invalid.txt\n", false},
		{"each malformed byte is one dot", wire.Object{"pattern": "^incomplete ..$", "path": "mixed.txt", "output_mode": "count"}, "mixed.txt:1\n[1 matching lines in 1 files]\n", false},
		{"multiline restart inside a scalar preserves raw bytes", wire.Object{"pattern": "\\A|[^\\x{0}-\\x{10ffff}]", "path": "utf8.txt", "output_mode": "count", "multiline": true}, "utf8.txt:2\n[2 matching lines in 1 files]\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, err := ResolvePath(dir, wire.Str(tc.args["path"]))
			if err != nil {
				t.Fatal(err)
			}
			got := grepTool(t.Context(), s, path, tc.args)
			if got.Content != tc.want || got.IsError != tc.failed {
				t.Fatalf("got %q (error=%t), want %q (error=%t)", got.Content, got.IsError, tc.want, tc.failed)
			}
		})
	}
}
