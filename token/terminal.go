package token

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// NeedTerminal returns an error unless a person can type at in. What comes from
// elsewhere was in a file, a command or a conversation first.
func NeedTerminal(in io.Reader) error {
	if terminal, ok := in.(*os.File); ok && term.IsTerminal(int(terminal.Fd())) {
		return nil
	}
	return errors.New("a token or key can only be typed in a terminal; run this command in your own terminal")
}

// readLine returns a line that the person types.
func readLine(ctx context.Context, terminal *os.File, out io.Writer, prompt string) (string, error) {
	return read(ctx, terminal, out, prompt, unix.ECHO, func(string) bool { return true })
}

// readHidden returns what the person types up to where it is whole. The terminal doesn't
// show it.
func readHidden(ctx context.Context, terminal *os.File, out io.Writer, prompt string, whole func(typed string) bool) (string, error) {
	return read(ctx, terminal, out, prompt, 0, whole)
}

func read(ctx context.Context, terminal *os.File, out io.Writer, prompt string, echo uint32, whole func(typed string) bool) (string, error) {
	fd := int(terminal.Fd())
	before, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return "", fmt.Errorf("the terminal's settings can't be read: %w", err)
	}
	during := *before
	during.Lflag &^= unix.ECHO | unix.ECHONL
	during.Lflag |= unix.ICANON | unix.ISIG | echo
	during.Iflag |= unix.ICRNL
	// TCSETSF also drops what was typed and not read yet.
	if err := unix.IoctlSetTermios(fd, unix.TCSETSF, &during); err != nil {
		return "", fmt.Errorf("the terminal's settings can't be changed: %w", err)
	}
	defer unix.IoctlSetTermios(fd, unix.TCSETSF, before)
	fmt.Fprint(out, prompt)

	type typed struct {
		text string
		err  error
	}
	done := make(chan typed, 1)
	// This can outlive a Ctrl-C, but then the program ends.
	go func() {
		lines := bufio.NewReader(terminal)
		var got typed
		for {
			var line string
			line, got.err = lines.ReadString('\n')
			if got.text += line; got.err != nil || whole(got.text) {
				done <- got
				return
			}
		}
	}()
	if echo == 0 {
		defer fmt.Fprintln(out)
	}
	select {
	case <-ctx.Done():
		return "", errors.New("it was interrupted")
	case got := <-done:
		if got.err != nil && !errors.Is(got.err, io.EOF) {
			return "", fmt.Errorf("the terminal can't be read: %w", got.err)
		}
		// A token that was copied from two lines arrives as two. The rest would show
		// up in the shell afterwards, so it is waited for and dropped.
		time.Sleep(200 * time.Millisecond)
		return strings.TrimSpace(got.text), nil
	}
}
