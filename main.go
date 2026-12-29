// Command cook sets up and carries out scheduled jobs that build ready issues.
package main

import (
	"context"
	_ "embed"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/dsrosen6/let-him-cook/cmd"
	"github.com/dsrosen6/let-him-cook/github"
	"github.com/dsrosen6/let-him-cook/notify"
	"github.com/dsrosen6/let-him-cook/run"
)

// The plugin and cook share one version number, the one in the plugin's manifest.
//
//go:embed plugin/.claude-plugin/plugin.json
var manifest []byte

// outside is a variable only because the everyday tests have stand-ins for it.
var outside = cmd.Outside{GitHub: github.Public, Clock: run.SystemClock{}, Ntfy: notify.Public}

func main() {
	os.Exit(cook())
}

func cook() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var plugin struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(manifest, &plugin); err != nil {
		fmt.Fprintln(os.Stderr, "cook: the plugin's manifest:", err)
		return 1
	}
	if err := cmd.NewRootCmd(plugin.Version, outside).ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "cook:", err)
		return 1
	}
	return 0
}
