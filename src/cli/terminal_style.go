package cli

import (
	"io"
	"os"

	"github.com/charmbracelet/colorprofile"
	"golang.org/x/term"
)

// Diagnostics also go to log files and CI. Keep the original file for
// interactive prompts, resize events and status reports on a real terminal.
func activityOutput(w io.Writer) io.Writer {
	if isTerminal(w) {
		return w
	}
	return &colorprofile.Writer{Forward: w, Profile: colorprofile.NoTTY}
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && f != nil && term.IsTerminal(int(f.Fd()))
}

// Querying the terminal would send a reply to the keyboard reader, possibly
// during a permission prompt. Restrict detection to the fd and environment.
func terminalProfile(w io.Writer) colorprofile.Profile {
	if !isTerminal(w) || os.Getenv("TERM") == "dumb" {
		return colorprofile.NoTTY
	}
	return colorprofile.Env(os.Environ())
}

func terminalColors(w io.Writer) bool {
	return terminalProfile(w) > colorprofile.ASCII
}
