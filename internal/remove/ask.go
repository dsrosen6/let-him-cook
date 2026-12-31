package remove

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Asker asks a person one question after another. They share one reader, so that no
// answer is lost in between.
type Asker struct {
	in  *bufio.Reader
	Out io.Writer
}

// NewAsker returns one that reads the answers from in.
func NewAsker(in io.Reader, out io.Writer) *Asker { return &Asker{bufio.NewReader(in), out} }

// Ask returns the answer. It is empty at the end of the input.
func (a *Asker) Ask(ctx context.Context, question string) (string, error) {
	fmt.Fprint(a.Out, question)
	type line struct {
		text string
		err  error
	}
	typed := make(chan line, 1)
	// This can outlive a Ctrl-C, but then the program ends.
	go func() {
		text, err := a.in.ReadString('\n')
		typed <- line{text, err}
	}()
	select {
	case <-ctx.Done():
		fmt.Fprintln(a.Out)
		return "", errors.New("it was interrupted")
	case answer := <-typed:
		if answer.err != nil {
			fmt.Fprintln(a.Out)
			if !errors.Is(answer.err, io.EOF) {
				return "", fmt.Errorf("reading the answer: %w", answer.err)
			}
		}
		return strings.TrimSpace(answer.text), nil
	}
}
