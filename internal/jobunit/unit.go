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
	"sync"
	"syscall"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/proxy"
)

// Input is the name of a file in a run's folder that the command reads as its
// standard input, if it is there.
const Input = "input"

// ErrStart is the error of a unit that systemd couldn't start.
var ErrStart = errors.New("starting the job unit")

const (
	commandFile = "command.json"
	socketFile  = "socket"
	proxyFile   = "proxy"

	// claudeHost is where Claude Code reaches the Claude API.
	claudeHost = "api.anthropic.com"

	// maxMessage bounds one message, because a session can write to the socket.
	maxMessage = 1 << 20
)

// Systemd starts commands in the installed job units, as the root rule allows.
type Systemd struct {
	// Hosts are the internet hosts granted to sessions and checks, by exact name.
	Hosts []string
	// Refused, if set, is told once in each run of each host that was refused.
	Refused func(proxy.Refusal)
	// HandIn puts more files into the run's folder, if it is set. They have to be
	// readable by all, and nobody else gets to the folder.
	HandIn func(folder string) error
	// Programs are the paths of the programs that the unit gets, such as those that
	// a run keeps. Without any, it gets this one.
	Programs []string
	// Env is set for the command, on top of what the unit has. The unit's programs
	// come first on PATH whatever it says.
	Env map[string]string
}

// order is what the helper carries out.
type order struct {
	Command []string          `json:"command"`
	Env     map[string]string `json:"env"`
}

// hosts returns what a job unit of this kind can reach.
func (s Systemd) hosts(kind Kind) []string {
	if kind == Session {
		return append([]string{claudeHost}, s.Hosts...)
	}
	return s.Hosts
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
		began := time.Now()
		failure = systemctl(exec.CommandContext(startCtx, argv[0], argv[1:]...))
		if failure != nil {
			failure = explain(startCtx, failure, began, unit, folderUnitOf(run))
		}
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
			return fmt.Errorf("%w: %w", ErrStart, failure)
		}
		return errors.New("the job unit ended without connecting")
	}

	for !ready(folder) {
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
	way, err := openSocket(folder, proxyFile)
	if err != nil {
		return 0, fmt.Errorf("opening the proxy's socket: %w", err)
	}
	proxying, closeProxy := context.WithCancel(ctx)
	var proxies sync.WaitGroup
	proxies.Go(func() { (&proxy.Proxy{Hosts: s.hosts(kind), Refused: s.Refused}).Serve(proxying, way) })
	defer proxies.Wait()
	defer closeProxy()

	listener, err := s.handIn(folder, command)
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
	return stopUnit(context.WithoutCancel(ctx), unit)
}

// Stop ends the job units of a run whose runner is gone, if any still goes.
func Stop(ctx context.Context, run string) error {
	for _, kind := range Kinds() {
		unit, err := kind.Unit(run)
		if err != nil {
			return err
		}
		if err := stopUnit(ctx, unit); err != nil {
			return err
		}
	}
	return nil
}

func stopUnit(ctx context.Context, unit string) error {
	// systemd kills a unit that hasn't stopped after 90 seconds.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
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

// explain adds what the server's log says about the units since a failed start,
// because systemctl only says where to look. It adds nothing when this account
// can't read the log.
func explain(ctx context.Context, failure error, since time.Time, units ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{"--quiet", "--no-pager", "--output=cat", "--lines=20",
		fmt.Sprintf("--since=@%d.%06d", since.Unix(), since.Nanosecond()/1000)}
	for _, unit := range units {
		args = append(args, "--unit="+unit)
	}
	said, err := exec.CommandContext(ctx, "journalctl", args...).Output()
	log := strings.TrimSpace(string(said))
	if err != nil || log == "" {
		return failure
	}
	return fmt.Errorf("%w\nThe server's log says:\n%s", failure, log)
}

// ready reports whether files can be put in the folder. Root makes it first, and
// hands it to the maintainer's account a moment later.
func ready(folder string) bool {
	const writeAndEnter = 3
	return syscall.Access(folder, writeAndEnter) == nil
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
func (s Systemd) handIn(folder string, command []string) (_ net.Listener, err error) {
	if len(s.Programs) == 0 {
		if err := place(filepath.Join(folder, Cook), thisProgram); err != nil {
			return nil, err
		}
	}
	for _, program := range s.Programs {
		if err := place(filepath.Join(folder, filepath.Base(program)), program); err != nil {
			return nil, err
		}
	}

	listener, err := openSocket(folder, socketFile)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			listener.Close()
		}
	}()

	// The unit starts as soon as the command is there, so it comes last and whole.
	encoded, err := json.Marshal(order{command, s.Env})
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

// openSocket listens on a socket in the folder that the job account can use.
func openSocket(folder, name string) (net.Listener, error) {
	dir, err := os.Open(folder)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	listener, err := net.Listen("unix", shortPath(dir, name))
	if err != nil {
		return nil, err
	}
	// By the time it is closed, the short path is gone.
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := os.Chmod(filepath.Join(folder, name), 0o666); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

// shortPath leads to a file in dir while dir is open. The path of a socket has to
// be short, and the way through the folder's own descriptor always is.
func shortPath(dir *os.File, name string) string {
	return fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), name)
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
