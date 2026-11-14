package ada

import "testing"

func TestApprovalDiffMatchesUnifiedPreview(t *testing.T) {
	for _, test := range []struct {
		name, before, after, want string
		exists                    bool
	}{
		{"one line", "old\n", "new\n", "--- a/file\n+++ b/file\n@@ -1 +1 @@\n-old\n+new\n", true},
		{"missing final newline", "same\n", "same", "--- a/file\n+++ b/file\n@@ -1 +1 @@\n-same\n+same\n\\ No newline at end of file\n", true},
		{"new file", "", "new", "--- /dev/null\n+++ b/file\n@@ -0,0 +1 @@\n+new\n\\ No newline at end of file\n", false},
		{"interleaved lines", "a\nb\nc\na\nb\nb\na\n", "c\nb\na\nb\na\nc\n", "--- a/file\n+++ b/file\n@@ -1,7 +1,6 @@\n-a\n+c\n b\n-c\n a\n b\n-b\n a\n+c\n", true},
		{"CRLF with tabs", "old\r\n\tkeep\r\n", "new\r\n\tkeep\r\n", "--- a/file\n+++ b/file\n@@ -1,2 +1,2 @@\n-old?\n+new?\n \tkeep?\n", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := approvalDiff("file", []byte(test.before), []byte(test.after), test.exists); got != test.want {
				t.Fatalf("diff = %q, want %q", got, test.want)
			}
		})
	}
}
