// Package jobunit is the restricted place where a job's sessions and checks
// run: the systemd units, the rule that lets the maintainer's account start them,
// the way in and out, and the attacks that test them.
package jobunit

import (
	"bufio"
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
	"strings"
	"time"
)

const (
	commandFile = "command.json"
	socketFile  = "socket"

	// maxMessage bounds one message, because a session can write to the socket.
	maxMessage = 1 << 20
)

// Systemd starts commands in the installed job units, as the root rule allows.
type Systemd struct {
	// HandIn puts more files into the run's folder, if it is set. They have to be
	// readable by all, and nobody else gets to the folder.
	HandIn func(folder string) error
}

// message is what the helper sends: some output, or the exit code at the end.
type message struct {
	Output []byte `json:"output,omitempty"`
	Exit   *int   `json:"exit,omitempty"`
}

// StartCommand starts a unit and waits until it ends. It never asks for a
// password, because the root rule is there so that nobody has to be.
func StartCommand(unit string) []string {
	return []string{"systemctl", "--no-ask-password", "start", "--wait", unit}
}

// Run starts command in the kind's job unit, copies what it prints to out, and
// returns its exit code. The run's name becomes the unit's instance. The unit has
// ended when Run returns, also when ctx was cancelled.
func (s Systemd) Run(ctx context.Context, kind Kind, run string, command []string, out io.Writer) (exit int, err error) {
	unit, err := kind.Unit(run)
	if err != nil {
		return 0, err
	}
	folder := filepath.Join(Handover(), run)
	// The unit waits for the files, so none may be left from before.
	if err := empty(folder); err != nil {
		return 0, fmt.Errorf("emptying the run's folder: %w", err)
	}

	var failure error // of the start, once ended is closed
	ended := make(chan struct{})
	startCtx, forget := context.WithCancel(context.WithoutCancel(ctx))
	defer forget()
	go func() {
		defer close(ended)
		argv := StartCommand(unit)
		failure = systemctl(exec.CommandContext(startCtx, argv[0], argv[1:]...))
	}()
	defer func() {
		if err != nil {
			err = errors.Join(err, stop(ctx, unit, ended))
		}
		err = errors.Join(err, empty(folder))
	}()
	notConnected := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		<-ended
		if failure != nil {
			return fmt.Errorf("starting the job unit: %w", failure)
		}
		return errors.New("the job unit ended without connecting")
	}

	for !exists(folder) {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-ended:
			return 0, notConnected()
		case <-time.After(20 * time.Millisecond):
		}
	}
	if s.HandIn != nil {
		if err := s.HandIn(folder); err != nil {
			return 0, fmt.Errorf("filling the run's folder: %w", err)
		}
	}
	listener, err := handIn(folder, command)
	if err != nil {
		return 0, fmt.Errorf("filling the run's folder: %w", err)
	}
	defer listener.Close()
	defer context.AfterFunc(ctx, func() { listener.Close() })()
	// The unit may end, or never start, without connecting.
	go func() {
		<-ended
		listener.Close()
	}()

	conn, err := listener.Accept()
	if err != nil {
		return 0, notConnected()
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()

	exit, err = receive(conn, out)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		return 0, err
	}
	// The exit code came, so how systemd saw the end no longer matters. The
	// wait lets the next start use the same name.
	select {
	case <-ended:
		return exit, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// stop ends a unit that a cancelled or failed run left going.
func stop(ctx context.Context, unit string, ended <-chan struct{}) error {
	select {
	case <-ended:
		// A signal from the terminal also ends the start command, and then the
		// unit goes on without it.
		if ctx.Err() == nil {
			return nil
		}
	default:
	}
	// systemd kills a unit that hasn't stopped after 90 seconds.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if err := systemctl(exec.CommandContext(ctx, "systemctl", "--no-ask-password", "stop", unit)); err != nil {
		return fmt.Errorf("stopping the job unit: %w", err)
	}
	return nil
}

// systemctl runs the command and puts what it said into the error.
func systemctl(cmd *exec.Cmd) error {
	if said, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(said)))
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// empty deletes what is in the folder, if there is one. The folder itself is in
// one that belongs to root.
func empty(folder string) error {
	entries, err := os.ReadDir(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(folder, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// handIn fills the folder that is mounted into the unit. The job account can read
// what is in it, but no other account can get to it.
func handIn(folder string, command []string) (_ net.Listener, err error) {
	program, err := os.Executable()
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(program)
	if err != nil {
		return nil, err
	}
	if err := writeFile(filepath.Join(folder, "cook"), content, 0o755); err != nil {
		return nil, err
	}

	// The path of a socket has to be short, and the way through the folder's own
	// descriptor always is.
	dir, err := os.Open(folder)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	listener, err := net.Listen("unix", fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), socketFile))
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			listener.Close()
		}
	}()
	// By the time it is closed, the short path is gone.
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := os.Chmod(filepath.Join(folder, socketFile), 0o666); err != nil {
		return nil, err
	}

	// The unit starts as soon as the command is there, so it comes last and whole.
	encoded, err := json.Marshal(command)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(folder, commandFile)
	if err := writeFile(path+".new", encoded, 0o644); err != nil {
		return nil, err
	}
	if err := os.Rename(path+".new", path); err != nil {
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
