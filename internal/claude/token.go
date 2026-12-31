package claude

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/run"
)

// checkTime is how long the check of a token may take.
const checkTime = 2 * time.Minute

// CheckToken checks the saved token.
func (Code) CheckToken(ctx context.Context, program string) error {
	text, err := os.ReadFile(jobunit.TokenPath())
	if err == nil {
		err = CheckToken(ctx, program, strings.TrimSpace(string(text)))
	}
	if err != nil {
		return fmt.Errorf("checking the Claude token: %w; replace it with: cook token claude", err)
	}
	return nil
}

// CheckToken returns an error unless Claude accepts the token. Only an answer shows
// that, because "claude auth status" also takes a made-up one. So Claude Code, which
// is the given program, asks the smallest model for one word.
func CheckToken(ctx context.Context, program, token string) error {
	// Away from the maintainer's own settings, login and hooks.
	home, err := os.MkdirTemp("", "cook-token-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(home)
	ctx, cancel := context.WithTimeout(ctx, checkTime)
	defer cancel()

	cmd := exec.CommandContext(ctx, program, "--print", "--output-format", "json", "--settings", onlyTheToken,
		"--model", "haiku", "--tools", "", "--no-session-persistence", "Answer with the word yes.")
	cmd.Dir = home
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool {
		return strings.HasPrefix(v, "ANTHROPIC_") || strings.HasPrefix(v, "CLAUDE")
	}), "HOME="+home, "CLAUDE_CONFIG_DIR="+home, "CLAUDE_CODE_OAUTH_TOKEN="+token,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "CLAUDE_CODE_MAX_RETRIES=2")
	cmd.WaitDelay = time.Second
	var out output
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	out.endLine()

	var said struct {
		Type    string `json:"type"`
		IsError bool   `json:"is_error"`
		Status  int    `json:"api_error_status"`
		Text    string `json:"result"`
	}
	if err := json.Unmarshal(out.last, &said); err != nil || said.Type != "result" {
		// What it printed could hold the token.
		return fmt.Errorf("Claude Code gave no answer, so the token couldn't be checked: %w",
			cmp.Or(ctx.Err(), runErr, errors.New("it printed something else")))
	}
	switch {
	case !said.IsError:
		return nil
	case said.Status == http.StatusTooManyRequests:
		return nil // only an accepted token has a usage limit
	case said.Status == http.StatusUnauthorized:
		return run.BrokenError{Cause: run.ClaudeToken, Err: errors.New(
			"Claude doesn't accept this token; copy the whole token as one line, or make a new one with: claude setup-token")}
	default:
		return fmt.Errorf("the token couldn't be checked, because Claude Code said: %s",
			job.Printable(strings.ReplaceAll(said.Text, token, "(the token)")))
	}
}
