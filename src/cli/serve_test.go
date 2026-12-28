package cli

import "testing"

func TestServeAddress(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "127.0.0.1:2323"},
		{[]string{"2323"}, "127.0.0.1:2323"},
		{[]string{"8081"}, "127.0.0.1:8081"},
		{[]string{"127.0.0.1:0"}, "127.0.0.1:0"},
		{[]string{"[::1]:2323"}, "[::1]:2323"},
		{[]string{"0.0.0.0:2323"}, ""},
		{[]string{"65536"}, ""},
		{[]string{"http"}, ""},
		{[]string{"login"}, ""},
		{[]string{"2323", "3232"}, ""},
	} {
		if got, err := serveAddress(tc.args); got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("serve %v returned %q, %v", tc.args, got, err)
		}
	}
}
