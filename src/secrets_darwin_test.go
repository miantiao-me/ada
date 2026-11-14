package ada

import (
	"errors"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestDarwinPasswordOutput(t *testing.T) {
	for _, tc := range []struct{ output, want string }{
		{"password: \"0x610A620063\"\n", "0x610A620063"},
		{"password: \" leading \\ and \"quoted\" \"\n", " leading \\ and \"quoted\" "},
		{"password: 0x610A620063  \"a\\012b\\000c\"\n", "a\nb\x00c"},
		{"password: 0xE4B8ADE69687 \n", "中文"},
	} {
		got, err := decodeDarwinPassword(tc.output)
		if err != nil || got != tc.want {
			t.Fatalf("decoded password = %q, %v, want %q", got, err, tc.want)
		}
	}
	if _, err := decodeDarwinPassword("password: \n"); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatalf("empty password: %v", err)
	}
}
