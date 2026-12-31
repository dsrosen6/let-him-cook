// Package notify sends a person short messages the way that they chose.
package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
)

// Public is the ntfy server that messages go through.
const Public = "https://ntfy.sh"

const (
	ntfyTime    = 15 * time.Second
	commandTime = 2 * time.Minute
)

// Way is how messages reach a person.
type Way string

const (
	// None is also the way as long as nobody chose one.
	None Way = "none"
	// GitHub means that GitHub's own emails do, so that nothing is sent from here.
	GitHub  Way = "github"
	Ntfy    Way = "ntfy"
	Command Way = "command"
)

// Choice is what a person chose for this server. Any version of this program may read it,
// so fields are only ever added.
type Choice struct {
	Way   Way    `json:"way"`
	Topic string `json:"topic,omitzero"` // of ntfy; whoever knows it can read the messages
	// Command is a line for sh. It can hold a secret, such as the address of a webhook.
	Command string `json:"command,omitzero"`
	// Path is the PATH of the terminal in which the command was chosen and tested. That of
	// a start time is shorter.
	Path string `json:"path,omitzero"`
}

// Sends says whether messages go out from this server.
func (c Choice) Sends() bool { return c.Way == Ntfy || c.Way == Command }

// NewTopic returns a topic of ntfy that nobody can guess.
func NewTopic() string { return "cook-" + strings.ToLower(rand.Text()) }

// ChoicePath is the file with the choice.
func ChoicePath(home string) string { return filepath.Join(job.ServerFolder(home), "notify.json") }

// Read returns the choice.
func Read(home string) (Choice, error) {
	path := ChoicePath(home)
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Choice{Way: None}, nil
	}
	if err != nil {
		return Choice{}, err
	}
	var c Choice
	if err := json.Unmarshal(text, &c); err != nil {
		return Choice{}, fmt.Errorf("%s is damaged; choose again with: cook notify", path)
	}
	return c, nil
}

// Save replaces the choice.
func (c Choice) Save(home string) error {
	text, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return job.Keep(ChoicePath(home), text)
}

// Message is what a person gets.
type Message struct {
	Headline string `json:"headline"`
	Text     string `json:"text,omitzero"` // such as the title of an issue
	Link     string `json:"link,omitzero"`
}

// String has one line for each part that is there.
func (m Message) String() string {
	lines := []string{m.Headline}
	for _, line := range []string{m.Text, m.Link} {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// notSentError is the error of a message that certainly reached nobody, so that it can be
// sent again. After any other, it may have arrived.
type notSentError struct{ error }

func (e notSentError) Unwrap() error { return e.error }

// Send sends a message once. The server is that of ntfy.
func (c Choice) Send(ctx context.Context, server string, m Message) error {
	switch c.Way {
	case Ntfy:
		return c.publish(ctx, server, m)
	case Command:
		return c.run(ctx, m)
	}
	return nil
}

// client follows no redirect, because that could send a message twice.
var client = &http.Client{
	Timeout:       ntfyTime,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (c Choice) publish(ctx context.Context, server string, m Message) error {
	text := m
	text.Headline = ""
	// The topic isn't in the address, which errors quote.
	send, err := json.Marshal(struct {
		Topic   string `json:"topic"`
		Title   string `json:"title"`
		Message string `json:"message"`
		Click   string `json:"click,omitzero"`
	}{c.Topic, m.Headline, strings.TrimSpace(text.String()), m.Link})
	if err != nil {
		return notSentError{err}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server, bytes.NewReader(send))
	if err != nil {
		return notSentError{err}
	}
	response, err := client.Do(request)
	if err != nil {
		err = fmt.Errorf("ntfy can't be reached: %w", err)
		if neverConnected(err) {
			return notSentError{err}
		}
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<16))
	switch {
	case response.StatusCode < 300:
		return nil
	case response.StatusCode < 500:
		return notSentError{fmt.Errorf("ntfy refused it: %s", job.Printable(response.Status))}
	}
	return fmt.Errorf("ntfy answered: %s", job.Printable(response.Status))
}

// neverConnected says whether an error came before any of the request was sent.
func neverConnected(err error) bool {
	if e, ok := errors.AsType[*net.OpError](err); ok && (e.Op == "dial" || e.Op == "proxyconnect") {
		return true
	}
	_, untrusted := errors.AsType[*tls.CertificateVerificationError](err)
	return untrusted
}

// passed are the variables that the person's command gets, beside PATH. Any other one
// could hold a token.
var passed = []string{"HOME", "USER", "LOGNAME", "LANG", "TZ", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"}

// run gives the message to the person's own command, on its input. Nothing of it is in
// what sh reads, because a title could hold a command.
func (c Choice) run(ctx context.Context, m Message) error {
	ctx, cancel := context.WithTimeout(ctx, commandTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", c.Command)
	cmd.Env = []string{"PATH=" + c.Path}
	for _, name := range passed {
		if value, found := os.LookupEnv(name); found {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	cmd.Dir = os.Getenv("HOME")
	cmd.Stdin = strings.NewReader(m.String() + "\n")
	var out tail
	cmd.Stdout, cmd.Stderr = &out, &out
	// What it started ends with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return notSentError{fmt.Errorf("your command couldn't be started: %w", err)}
	}
	err := cmd.Wait()
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil // it ended well, and left something behind that keeps its output open
	}
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("it took longer than %s", commandTime)
	}
	if err == nil {
		return nil
	}
	if said := strings.TrimSpace(string(out)); said != "" {
		return fmt.Errorf("your command failed: %w: %s", err, job.Printable(strings.ToValidUTF8(said, "?")))
	}
	return fmt.Errorf("your command failed: %w", err)
}

// tail keeps the end of what a command prints.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	const most = 500
	*t = append(*t, p...)
	*t = (*t)[max(0, len(*t)-most):]
	return len(p), nil
}
