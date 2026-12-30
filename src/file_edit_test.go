package ada

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/miantiao-me/ada/src/wire"
)

func TestEditResultSize(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		size, count, oldLen, newLen int
		want                        int
		ok                          bool
	}{
		{"delete everything", 6, 2, 3, 0, 0, true},
		{"shrink", 11, 3, 3, 1, 5, true},
		{"same size", maxEditBytes - 1, maxEditBytes - 1, 1, 1, maxEditBytes - 1, true},
		{"one byte below limit", 3, 2, 1, maxEditBytes/2 - 1, maxEditBytes - 1, true},
		{"exact limit", 4, 2, 1, maxEditBytes/2 - 1, 0, false},
		{"over limit", 1, 1, 1, maxEditBytes + 1, 0, false},
		{"addition overflow", 2, 1, 1, math.MaxInt, 0, false},
		{"multiplication overflow", 2, 2, 1, math.MaxInt/2 + 1, 0, false},
	} {
		if got, ok := editResultSize(tc.size, tc.count, tc.oldLen, tc.newLen); got != tc.want || ok != tc.ok {
			t.Errorf("%s got (%d, %t), want (%d, %t)", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestEditLiteralUTF8(t *testing.T) {
	k, dir := mockKernel(t, "")
	s := Scope{Session: Session{CWD: dir}, Config: Config{PermissionMode: "yolo"}}
	path := filepath.Join(dir, "note.txt")
	for _, tc := range []struct {
		name, before, old, replacement string
		all                            bool
		after, message                 string
	}{
		{"line endings and literal dollar", "甲\r\n\n🍕a🍕", "🍕", "$&$1", true, "甲\r\n\n$&$1a$&$1", "Edited note.txt: 2 replacements (first at line 3)"},
		{"one non-overlapping match", "aaa", "aa", "X", false, "Xa", "Edited note.txt: 1 replacement (first at line 1)"},
		{"adjacent deletions", "甲甲", "甲", "", true, "", "Edited note.txt: 2 replacements (first at line 1)"},
		{"empty needle", "abc", "", "x", true, "abc", "old_string must not be empty (use write to create files)"},
		{"identical", "abc", "a", "a", true, "abc", "old_string and new_string are identical"},
		{"exact whitespace", "a\r\nb", "a\nb", "x", false, "a\r\nb", "old_string not found in note.txt. Read the file and copy the exact text, including whitespace"},
		{"ambiguous", "aaaaa", "aa", "x", false, "aaaaa", "old_string matches 2 places in note.txt; add surrounding context to make it unique or set replace_all"},
		{"invalid UTF-8", "a\xff", "a", "b", false, "a\xff", "cannot edit a non-UTF-8 file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.before), 0600); err != nil {
				t.Fatal(err)
			}
			result := k.dispatch(t.Context(), s, wire.Block{Name: "edit", Input: wire.Object{
				"path": "note.txt", "old_string": tc.old, "new_string": tc.replacement, "replace_all": tc.all,
			}})
			changed := tc.before != tc.after
			if result.Content != tc.message || result.IsError == changed || (result.Change != nil) != changed {
				t.Fatalf("edit returned %+v", result)
			}
			if changed && (string(result.Change.Before) != tc.before || string(result.Change.After) != tc.after) {
				t.Errorf("wrong rewind snapshot %+v", result.Change)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != tc.after {
				t.Errorf("file contains %q, want %q (err %v)", got, tc.after, err)
			}
		})
	}
}

func TestEditReplaceAllLimitAndApproval(t *testing.T) {
	k, dir := mockKernel(t, "")
	path := filepath.Join(dir, "note.txt")
	const matches = 1 << 14
	before := strings.Repeat("x", matches)
	for _, tc := range []struct {
		name   string
		width  int
		answer Answer
		want   string
	}{
		{"permission first", maxEditBytes / matches, Deny, "permission denied: the user denied this call"},
		{"exact limit", maxEditBytes / matches, Allow, "edit result must be smaller than 256 MiB"},
		{"over limit", maxEditBytes/matches + 1, Allow, "edit result must be smaller than 256 MiB"},
		{"large expansion", maxFileSnapshot/matches + 1, Allow, "Edited note.txt: 16384 replacements (first at line 1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(before), 0600); err != nil {
				t.Fatal(err)
			}
			var asks int
			s := Scope{Session: Session{CWD: dir}, Config: Config{PermissionMode: "ask"}, Approve: func(_ context.Context, ask Ask) Answer {
				asks++
				if ask.Diff != "" {
					t.Errorf("unexpected preview of %d bytes", len(ask.Diff))
				}
				return tc.answer
			}}
			result := k.dispatch(t.Context(), s, wire.Block{Name: "edit", Input: wire.Object{
				"path": "note.txt", "old_string": "x", "new_string": strings.Repeat("y", tc.width), "replace_all": true,
			}})
			failed := tc.width >= maxEditBytes/matches
			if asks != 1 || result.IsError != failed || result.Content != tc.want || result.Change != nil {
				t.Fatalf("got %d approvals and result %+v", asks, result)
			}
			if failed {
				if got, err := os.ReadFile(path); err != nil || string(got) != before {
					t.Errorf("rejected edit left %d bytes (err %v)", len(got), err)
				}
			} else if info, err := os.Stat(path); err != nil || info.Size() != int64(matches*tc.width) {
				t.Errorf("expanded file %v (err %v)", info, err)
			}
		})
	}
}

func TestEditCancelAfterPreview(t *testing.T) {
	k, dir := mockKernel(t, "")
	path := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(path, []byte("x x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var preview string
	s := Scope{Session: Session{CWD: dir}, Config: Config{PermissionMode: "ask"}, Approve: func(_ context.Context, ask Ask) Answer {
		preview = ask.Diff
		cancel()
		return Allow
	}}
	edit := wire.Block{Name: "edit", Input: wire.Object{"path": "note.txt", "old_string": "x", "new_string": "y", "replace_all": true}}
	result := k.dispatch(ctx, s, edit)
	if !strings.Contains(preview, "-x x\n+y y\n") || !result.IsError || result.Change != nil || result.Content != context.Canceled.Error() {
		t.Fatalf("preview %q, canceled edit %+v", preview, result)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "x x\n" {
		t.Errorf("canceled edit left %q (err %v)", got, err)
	}
}
