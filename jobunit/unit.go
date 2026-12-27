// Package jobunit is the restricted place where a job's sessions and checks
// run: the systemd unit, the way in and out of it, and the attacks that test it.
package jobunit

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// Account is the job account.
	Account = "let-him-cook"
	// UnitPath is where the unit is installed.
	UnitPath = "/etc/systemd/system/let-him-cook@.service"
	// Root is the empty folder that the unit starts from.
	Root = "/var/lib/let-him-cook/root"

	commandFile = "command.json"
	socketFile  = "socket"

	// maxMessage bounds one message, because a session can write to the socket.
	maxMessage = 1 << 20
)

//go:embed let-him-cook@.service
var unitTemplate string

// Systemd starts commands in the installed job unit.
type Systemd struct {
	// Home is the maintainer's home folder.
	Home string
}

// message is what the helper sends: some output, or the exit code at the end.
type message struct {
	Output []byte `json:"output,omitempty"`
	Exit   *int   `json:"exit,omitempty"`
}

// folders is where each run has the folder that is mounted into its unit.
func (s Systemd) folders() string {
	return filepath.Join(s.Home, ".local/state/let-him-cook/units")
}

// plainPath is a path that means the same to systemd as it does here. systemd
// gives spaces, colons, quotes, backslashes and percent signs a meaning.
var plainPath = regexp.MustCompile(`^/[A-Za-z0-9/._@+-]*$`)

// Unit returns the text of the unit for this maintainer.
func (s Systemd) Unit() (string, error) {
	if !plainPath.MatchString(s.Home) {
		return "", fmt.Errorf("the home folder %q has a character that can't go in a systemd unit; "+
			"use an account whose home folder has only letters, digits and . _ @ + -", s.Home)
	}
	return strings.ReplaceAll(unitTemplate, "{{folders}}", s.folders()), nil
}

// StartCommand is the root command that starts the unit for a run and waits
// until it ends.
func StartCommand(run string) []string {
	return []string{"sudo", "systemctl", "start", "--wait", "let-him-cook@" + run + ".service"}
}

// Run starts command in the job unit, copies what it prints to out, and returns
// its exit code. The name of the run becomes the unit's instance.
func (s Systemd) Run(ctx context.Context, run string, command []string, out io.Writer) (int, error) {
	folder := filepath.Join(s.folders(), run)
	listener, err := prepare(folder, command)
	if err != nil {
		return 0, fmt.Errorf("preparing the run's folder: %w", err)
	}
	defer os.RemoveAll(folder)
	defer listener.Close()

	// The unit may end, or never start, without connecting. Closing the
	// listener then ends the wait below.
	unitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ended := make(chan error, 1)
	go func() {
		var said bytes.Buffer
		argv := StartCommand(run)
		start := exec.CommandContext(unitCtx, argv[0], argv[1:]...)
		start.Stdout, start.Stderr = &said, &said
		err := start.Run()
		if err != nil {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(said.String()))
		}
		ended <- err
		listener.Close()
	}()

	conn, err := listener.Accept()
	if err != nil {
		if err := <-ended; err != nil {
			return 0, fmt.Errorf("starting the job unit: %w", err)
		}
		return 0, errors.New("the job unit ended without connecting")
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()

	exit, err := receive(conn, out)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, err
	}
	// The exit code came, so how systemd saw the end no longer matters. The
	// wait lets the next run use the same name.
	<-ended
	return exit, nil
}

// prepare makes the folder that is mounted into the unit. The job account can
// read what is in it, but nobody else can get to it.
func prepare(folder string, command []string) (net.Listener, error) {
	parent := filepath.Dir(folder)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		return nil, err
	}
	if err := os.RemoveAll(folder); err != nil {
		return nil, err
	}
	if err := os.Mkdir(folder, 0o755); err != nil {
		return nil, err
	}

	program, err := os.Executable()
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(program)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(command)
	if err != nil {
		return nil, err
	}
	if err := writeFile(filepath.Join(folder, "cook"), content, 0o755); err != nil {
		return nil, err
	}
	if err := writeFile(filepath.Join(folder, commandFile), encoded, 0o644); err != nil {
		return nil, err
	}
	// A strict umask would otherwise keep the job account out.
	if err := os.Chmod(folder, 0o755); err != nil {
		return nil, err
	}

	// The path of a socket has to be short, and the way through the working
	// folder's own descriptor always is.
	dir, err := os.Open(folder)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	listener, err := net.Listen("unix", fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), socketFile))
	if err != nil {
		return nil, err
	}
	// The folder is removed as a whole, and by then the short path is gone.
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := os.Chmod(filepath.Join(folder, socketFile), 0o666); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

// writeFile sets the mode whatever the umask is.
func writeFile(path string, content []byte, mode os.FileMode) error {
	if err := os.WriteFile(path, content, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// receive copies the output from the unit to out until the exit code comes.
// What it reads can come from a session.
func receive(conn io.Reader, out io.Writer) (int, error) {
	lines := bufio.NewScanner(conn)
	lines.Buffer(nil, maxMessage)
	for lines.Scan() {
		var m message
		if err := json.Unmarshal(lines.Bytes(), &m); err != nil {
			return 0, fmt.Errorf("the job unit sent something unreadable: %w", err)
		}
		if m.Exit != nil {
			return *m.Exit, nil
		}
		if _, err := out.Write(m.Output); err != nil {
			return 0, err
		}
	}
	if err := lines.Err(); err != nil {
		return 0, fmt.Errorf("reading from the job unit: %w", err)
	}
	return 0, errors.New("the job unit ended without an exit code")
}
