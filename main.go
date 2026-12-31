// Command cook sets up and carries out scheduled jobs that build ready issues.
//
// It stays at the root of the module: the plugin's get-cook.py knows cook by the path of
// this package, which Go writes into the program.
package main

import (
	_ "embed"
	"encoding/json/v2"
	"fmt"
	"os"

	"github.com/dsrosen6/let-him-cook/internal/cmd"
	"github.com/dsrosen6/let-him-cook/internal/github"
	"github.com/dsrosen6/let-him-cook/internal/notify"
	"github.com/dsrosen6/let-him-cook/internal/run"
)

// The plugin and cook share one version number, the one in the plugin's manifest.
//
//go:embed plugin/.claude-plugin/plugin.json
var manifest []byte

func main() {
	var plugin struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(manifest, &plugin); err != nil {
		fmt.Fprintln(os.Stderr, "cook: the plugin's manifest:", err)
		os.Exit(1)
	}
	os.Exit(cmd.Main(plugin.Version, cmd.Outside{GitHub: github.Public, Clock: run.SystemClock{}, Ntfy: notify.Public}))
}
