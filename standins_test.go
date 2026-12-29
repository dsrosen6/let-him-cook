package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sync"
)

// standInFolder holds the program of standInProgram, once there is one.
var standInFolder string

// standInProgram returns the program that the stand-ins are. A test calls them hundreds of
// times, and the race detector makes each start take four times as long. So when these tests
// have it, the stand-ins are the same test program without it. What the tests are about
// keeps it: this process and every cook.
var standInProgram = sync.OnceValues(func() (string, error) {
	info, ok := debug.ReadBuildInfo()
	if !ok || !slices.Contains(info.Settings, debug.BuildSetting{Key: "-race", Value: "true"}) {
		return os.Executable()
	}
	dir, err := os.MkdirTemp("", "let-him-cook-stand-ins-")
	if err != nil {
		return "", err
	}
	standInFolder = dir
	program := filepath.Join(dir, "stand-in")
	// Go's own variables could turn the race detector on again.
	cmd := exec.Command("go", "test", "-c", "-race=false", "-o", program, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("building the stand-ins: %w\n%s", err, out)
	}
	return program, nil
})
