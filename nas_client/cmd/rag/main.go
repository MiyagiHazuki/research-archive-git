// Command rag is the Research Archive Git user client.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"rag.local/client/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
