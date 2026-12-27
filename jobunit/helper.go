package jobunit

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Help carries out the command in a run's folder and sends what it prints, then
// its exit code, over the socket there. It runs inside the job unit.
func Help(ctx context.Context, folder string) error {
	encoded, err := os.ReadFile(filepath.Join(folder, commandFile))
	if err != nil {
		return err
	}
	var command []string
	if err := json.Unmarshal(encoded, &command); err != nil {
		return fmt.Errorf("reading the command: %w", err)
	}
	if len(command) == 0 {
		return errors.New("the run's folder holds an empty command")
	}

	dir, err := os.Open(folder)
	if err != nil {
		return err
	}
	defer dir.Close()
	conn, err := net.Dial("unix", fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), socketFile))
	if err != nil {
		return err
	}
	defer conn.Close()

	// The programs of a run are in its folder.
	if err := os.Setenv("PATH", folder+":"+os.Getenv("PATH")); err != nil {
		return err
	}
	out := sender{conn}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdout, cmd.Stderr = out, out
	// A process the command left behind may hold its output open.
	cmd.WaitDelay = time.Second
	err = cmd.Run()
	exit := 0
	if failed, ok := errors.AsType[*exec.ExitError](err); ok {
		exit = failed.ExitCode()
	} else if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		fmt.Fprintln(out, err)
		exit = 127
	}
	return send(conn, message{Exit: &exit})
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
