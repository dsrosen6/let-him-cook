package notify

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
)

const (
	// keptFor is how long a message that wasn't sent is tried again and shown.
	keptFor = 7 * 24 * time.Hour
	// sendingFor is how long it can take at most until it is known whether one was sent.
	sendingFor = 5 * time.Minute
	// startsFor is how long Send goes on to the next message. The crash reporter has five
	// minutes for everything.
	startsFor = 90 * time.Second
)

// Box is a folder with a file for each event that there was a message about. The files
// stay, because they are what keeps an event from being sent twice.
type Box string

// Entry is one event. As in the other files that stay, fields are only ever added.
type Entry struct {
	Message
	At time.Time `json:"at"`
	// Tried is when it was last given to whoever sends it. It is written down before
	// that, so that after a crash it isn't sent again.
	Tried time.Time `json:"tried,omitzero"`
	Sent  bool      `json:"sent"`
	Said  string    `json:"said,omitzero"` // why it wasn't sent
	// Again says that it certainly reached nobody.
	Again bool `json:"again,omitzero"`
	path  string
}

// Has says whether there was a message about an event.
func (b Box) Has(event string) bool {
	_, err := os.Stat(b.path(event))
	return err == nil
}

func (b Box) path(event string) string { return filepath.Join(string(b), event+".json") }

func (b Box) lock(ctx context.Context) (unlock func(), err error) {
	return job.Lock(ctx, filepath.Join(string(b), "lock"))
}

// Put adds a message about an event, unless there was one. Send sends it.
func (b Box) Put(ctx context.Context, event string, m Message, now time.Time) error {
	unlock, err := b.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if b.Has(event) {
		return nil
	}
	return Entry{Message: m, At: now.UTC(), path: b.path(event)}.save()
}

func (e Entry) save() error {
	text, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return job.Keep(e.path, text)
}

// unsent returns the entries that weren't sent and aren't too old, oldest first. One that
// can't be read is named in the error, and the others still count.
func (b Box) unsent(now time.Time) ([]Entry, error) {
	files, err := os.ReadDir(string(b))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var all []Entry
	var failed []error
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		e, err := readEntry(filepath.Join(string(b), file.Name()))
		if err != nil {
			failed = append(failed, err)
		} else if !e.Sent && now.Sub(e.At) < keptFor {
			all = append(all, e)
		}
	}
	slices.SortStableFunc(all, func(a, b Entry) int { return a.At.Compare(b.At) })
	return all, errors.Join(failed...)
}

func readEntry(path string) (Entry, error) {
	text, err := os.ReadFile(path)
	if err != nil {
		return Entry{}, err
	}
	e := Entry{path: path}
	if err := json.Unmarshal(text, &e); err != nil {
		return Entry{}, fmt.Errorf("reading %s: %w", path, err)
	}
	return e, nil
}

func (e Entry) canBeSent() bool { return !e.Sent && (e.Tried.IsZero() || e.Again) }

// Send sends the messages that wait, oldest first. It stops at the first that fails,
// because the next would most likely fail the same way.
func (b Box) Send(ctx context.Context, c Choice, server string, now func() time.Time) error {
	if !c.Sends() {
		return nil
	}
	all, readErr := b.unsent(now())
	began := time.Now()
	for _, e := range all {
		if !e.canBeSent() || ctx.Err() != nil || time.Since(began) > startsFor {
			continue
		}
		if err := b.sendOne(ctx, e.path, c, server, now); err != nil {
			return errors.Join(readErr, err)
		}
	}
	return readErr
}

func (b Box) sendOne(ctx context.Context, path string, c Choice, server string, now func() time.Time) error {
	e, mine, err := b.take(ctx, path, now())
	if err != nil || !mine {
		return err
	}
	// From here on it counts as sent, whatever becomes of the caller.
	sendErr := c.Send(context.WithoutCancel(ctx), server, e.Message)
	if e.Sent = sendErr == nil; !e.Sent {
		e.Said = sendErr.Error()
		_, e.Again = errors.AsType[notSentError](sendErr)
	}
	return errors.Join(sendErr, e.save())
}

// take notes that a message is about to be sent. It isn't the caller's when another
// process was first.
func (b Box) take(ctx context.Context, path string, now time.Time) (e Entry, mine bool, err error) {
	unlock, err := b.lock(ctx)
	if err != nil {
		return Entry{}, false, err
	}
	defer unlock()
	if e, err = readEntry(path); err != nil || !e.canBeSent() {
		return Entry{}, false, err
	}
	e.Tried, e.Again, e.Said = now.UTC(), false, ""
	return e, true, e.save()
}

// Failed returns the messages that weren't sent, or may not have been, oldest first. It
// changes nothing.
func (b Box) Failed(now time.Time) ([]Entry, error) {
	all, err := b.unsent(now)
	return slices.DeleteFunc(all, func(e Entry) bool {
		last := e.At
		if !e.Tried.IsZero() {
			last = e.Tried
		}
		return e.Said == "" && now.Sub(last) < sendingFor // it is just being sent
	}), err
}

// Outcome says why it isn't known to have arrived, and what happens next.
func (e Entry) Outcome() string {
	switch {
	case e.Again:
		return e.Said + " It is tried again."
	case e.Said != "":
		return e.Said + " It may have arrived, so it isn't sent again."
	case !e.Tried.IsZero():
		return "cook ended while it was sent. It may have arrived, so it isn't sent again."
	}
	return "It still waits to be sent."
}
