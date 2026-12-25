package main

import (
	"context"
	"fmt"
	"os"

	"github.com/skoowoo/axle/agsh"
	"github.com/skoowoo/axle/cli"
)

func main() {
	// Linux Landlock self-exec trampoline for agsh shell backend (no-op on normal invocations).
	agsh.MaybeRunTrampoline()
	if err := cli.NewRootCmd().ExecuteContext(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
