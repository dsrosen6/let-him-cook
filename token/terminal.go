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
	return errors.New("a token can only be typed in a terminal; run this command in your own terminal")
}

// readHidden returns a line that the person types, which the terminal doesn't show.
func readHidden(ctx context.Context, terminal *os.File, out io.Writer, prompt string) (string, error) {
	fd := int(terminal.Fd())
	before, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return "", fmt.Errorf("reading the terminal's settings: %w", err)
	}
	hidden := *before
	hidden.Lflag &^= unix.ECHO | unix.ECHONL
	hidden.Lflag |= unix.ICANON | unix.ISIG
	hidden.Iflag |= unix.ICRNL
	// TCSETSF also drops what was typed and not read yet.
	if err := unix.IoctlSetTermios(fd, unix.TCSETSF, &hidden); err != nil {
		return "", fmt.Errorf("hiding what is typed: %w", err)
	}
	defer unix.IoctlSetTermios(fd, unix.TCSETSF, before)
	fmt.Fprint(out, prompt)

	type line struct {
		text string
		err  error
	}
	typed := make(chan line, 1)
	// This can outlive a Ctrl-C, but then the program ends.
	go func() {
		text, err := bufio.NewReader(terminal).ReadString('\n')
		typed <- line{text, err}
	}()
	defer fmt.Fprintln(out)
	select {
	case <-ctx.Done():
		return "", errors.New("it was interrupted")
	case got := <-typed:
		if got.err != nil && !errors.Is(got.err, io.EOF) {
			return "", fmt.Errorf("reading the token: %w", got.err)
		}
		// A token that was copied from two lines arrives as two. The rest would show
		// up in the shell afterwards, so it is waited for and dropped.
		time.Sleep(200 * time.Millisecond)
		return strings.TrimSpace(got.text), nil
	}
}
