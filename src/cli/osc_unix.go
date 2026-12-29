//go:build unix

package cli

import (
	"io"
	"os"
	"os/signal"
	"syscall"
)

// A foreground program may have replaced our record while Ada was suspended.
func (r *programResume) watchContinue() func() {
	continued := make(chan os.Signal, 1)
	signal.Notify(continued, syscall.SIGCONT)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range continued {
			r.mu.Lock()
			if r.payload != "" {
				io.WriteString(r.out, r.sequence(r.payload))
			}
			r.mu.Unlock()
		}
	}()
	return func() {
		signal.Stop(continued)
		close(continued)
		<-done
	}
}
