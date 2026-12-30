package cli

import (
	"io"
	"os"

	"github.com/charmbracelet/colorprofile"
	"golang.org/x/term"
)

// Querying the terminal would send a reply to the keyboard reader, possibly
// during a permission prompt. Restrict detection to the fd and environment.
func terminalProfile(w io.Writer) colorprofile.Profile {
	f, ok := w.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) || os.Getenv("TERM") == "dumb" {
		return colorprofile.NoTTY
	}
	return colorprofile.Env(os.Environ())
}

func terminalColors(w io.Writer) bool {
	return terminalProfile(w) > colorprofile.ASCII
}
