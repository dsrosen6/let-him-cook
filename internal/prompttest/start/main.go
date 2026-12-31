// Command start has the trial of the prompts. It is started by hand, with
// make prompt-test.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/dsrosen6/let-him-cook/internal/cmd"
	"github.com/dsrosen6/let-him-cook/internal/prompttest"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	if len(os.Args) == 1 {
		err = prompttest.Run(ctx, os.Stdin, os.Stdout)
	} else {
		// In the job unit, the program that started a run takes the part of cook.
		err = cmd.NewRootCmd("prompt test", cmd.Outside{}).ExecuteContext(ctx)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "prompt test:", err)
		stop()
		os.Exit(1)
	}
}
