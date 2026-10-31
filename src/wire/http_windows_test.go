package wire

import (
	"net"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWinsockNetworkErrorMessage(t *testing.T) {
	for _, tc := range []struct {
		op   string
		err  error
		want string
	}{
		{"dial", windows.WSAECONNREFUSED, "network error: ConnectionRefused"},
		{"read", windows.WSAECONNRESET, "network error: ReadFailed"},
	} {
		err := &net.OpError{Op: tc.op, Net: "tcp", Err: &os.SyscallError{Syscall: tc.op, Err: tc.err}}
		if got := NetworkErrorMessage(err); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.op, got, tc.want)
		}
	}
}
