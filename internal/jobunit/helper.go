package jobunit

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/proxy"
)

// Help carries out the command in a run's folder and sends what it prints, then
// its exit code, over the socket there. It runs inside the job unit.
func Help(ctx context.Context, folder string) error {
	encoded, err := os.ReadFile(filepath.Join(folder, commandFile))
	if err != nil {
		return err
	}
	var todo order
	if err := json.Unmarshal(encoded, &todo); err != nil {
		return fmt.Errorf("reading the command: %w", err)
	}
	if len(todo.Command) == 0 {
		return errors.New("the run's folder holds an empty command")
	}

	dir, err := os.Open(folder)
	if err != nil {
		return err
	}
	defer dir.Close()
	conn, err := net.Dial("unix", shortPath(dir, socketFile))
	if err != nil {
		return err
	}
	defer conn.Close()
	// An address of its own keeps the bridge away from any server that a program
	// here starts or looks for on 127.0.0.1.
	bridge, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		return err
	}
	bridging, closeBridge := context.WithCancel(ctx)
	defer closeBridge()
	go proxy.Bridge(bridging, bridge, shortPath(dir, proxyFile))
	if err := useProxy("http://" + bridge.Addr().String()); err != nil {
		return err
	}

	// The programs of a run are in its folder.
	if err := os.Setenv("PATH", folder+":"+os.Getenv("PATH")); err != nil {
		return err
	}
	out := sender{conn}
	cmd := exec.CommandContext(ctx, todo.Command[0], todo.Command[1:]...)
	cmd.Env = os.Environ()
	for name, value := range todo.Env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	if own, ok := todo.Env["PATH"]; ok {
		cmd.Env = append(cmd.Env, "PATH="+folder+":"+own)
	}
	if cmd.Env, err = signIn(cmd.Env); err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = out, out
	if input, err := os.Open(filepath.Join(folder, Input)); err == nil {
		defer input.Close()
		cmd.Stdin = input
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// A process the command left behind may hold its output open.
	cmd.WaitDelay = time.Second
	if err = cmd.Start(); err == nil {
		go collectOrphans(cmd.Process.Pid)
		err = cmd.Wait()
	}
	exit := 0
	if failed, ok := errors.AsType[*exec.ExitError](err); ok {
		exit = failed.ExitCode()
	} else if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		fmt.Fprintln(out, err)
		exit = 127
	}
	return send(conn, message{Exit: &exit})
}

// signIn adds the Claude token to the environment, if systemd handed this unit one.
// It takes out what Claude Code would use in its place, such as an API key, which
// is billed separately from the subscription.
func signIn(env []string) ([]string, error) {
	const token = "CLAUDE_CODE_OAUTH_TOKEN"
	env = slices.DeleteFunc(env, func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		return slices.Contains([]string{token, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"}, name)
	})
	folder := os.Getenv("CREDENTIALS_DIRECTORY")
	if folder == "" {
		return env, nil
	}
	text, err := os.ReadFile(filepath.Join(folder, credential))
	if errors.Is(err, fs.ErrNotExist) {
		return env, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the Claude token: %w", err)
	}
	return append(env, token+"="+strings.TrimSpace(string(text))), nil
}

// useProxy tells programs about the proxy. Some read only the names in lower case,
// and some only those in upper case.
func useProxy(url string) error {
	for name, value := range map[string]string{
		"HTTPS_PROXY": url, "HTTP_PROXY": url, "NO_PROXY": "localhost,127.0.0.1,::1",
	} {
		if err := errors.Join(os.Setenv(name, value), os.Setenv(strings.ToLower(name), value)); err != nil {
			return err
		}
	}
	return nil
}

// sender sends what is written to it as messages.
type sender struct{ conn io.Writer }

func (s sender) Write(p []byte) (int, error) {
	const chunk = 32 << 10
	for start := 0; start < len(p); start += chunk {
		if err := send(s.conn, message{Output: p[start:min(start+chunk, len(p))]}); err != nil {
			return start, err
		}
	}
	return len(p), nil
}

func send(conn io.Writer, m message) error {
	line, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = conn.Write(append(line, '\n'))
	return err
}
