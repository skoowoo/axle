package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/cmd/axle/internal/cli"
)

func main() {
	// Linux Landlock self-exec trampoline for agsh shell backend (no-op on normal invocations).
	agsh.MaybeRunTrampoline()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cli.NewRootCmd().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
