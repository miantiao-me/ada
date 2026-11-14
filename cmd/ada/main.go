package main

import (
	"context"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/miantiao-me/ada/src/cli"
)

func main() {
	if runtime.GOOS != "windows" {
		// Closed pipes are output errors so commands can finish saving their work.
		signal.Ignore(syscall.SIGPIPE)
	}
	os.Exit(cli.Run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
