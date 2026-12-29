//go:build unix

package cli

import (
	"io"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

func (e *lineEditor) startKeyboard() error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	signal.Notify(e.resize, syscall.SIGWINCH)
	fds := []unix.PollFd{{Fd: int32(e.in.Fd()), Events: unix.POLLIN}, {Fd: int32(r.Fd()), Events: unix.POLLIN}}
	var buf [4096]byte
	read := func() (string, error) {
		for {
			if _, err := unix.Poll(fds, -1); err == unix.EINTR {
				continue
			} else if err != nil {
				return "", err
			}
			// Prefer the tty when both descriptors are readable. A dialog
			// cannot consume input still queued in the terminal driver.
			if fds[0].Revents != 0 {
				n, err := e.in.Read(buf[:])
				if n == 0 && err == nil {
					err = io.EOF
				}
				return string(buf[:n]), err
			}
			_, err := r.Read(buf[:1])
			return "", err
		}
	}
	e.runKeyboard(read, func() { _, _ = w.Write([]byte{1}) }, func() {
		signal.Stop(e.resize)
		w.Close()
		r.Close()
	})
	return nil
}

func (e *lineEditor) suspend() error {
	e.close()
	// Stop only Ada. SIGCONT resumes here, with the tty in cooked mode.
	if err := unix.Kill(os.Getpid(), unix.SIGSTOP); err != nil {
		return err
	}
	return e.open()
}
