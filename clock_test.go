package main

import (
	"os"
	"path/filepath"
	"time"
)

// startOfTests is the time on every made-up server until its test sets another.
var startOfTests = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

// setClock is a clock that stands still until a test sets it. The time is in a
// file, because cook is a process of its own.
type setClock struct{ path string }

func (c setClock) Now() time.Time {
	text, err := os.ReadFile(c.path)
	if err != nil {
		panic(err)
	}
	now, err := time.Parse(time.RFC3339, string(text))
	if err != nil {
		panic(err)
	}
	return now
}

func (c setClock) After(d time.Duration) <-chan time.Time {
	due := c.Now().Add(d)
	passed := make(chan time.Time, 1)
	// It ends at the latest with cook.
	go func() {
		for c.Now().Before(due) {
			time.Sleep(10 * time.Millisecond)
		}
		passed <- c.Now()
	}()
	return passed
}

func (s madeUpServer) setClock(now time.Time) {
	s.t.Helper()
	path := filepath.Join(s.dir, "clock")
	if err := os.WriteFile(path+".new", []byte(now.Format(time.RFC3339)), 0o600); err != nil {
		s.t.Fatal(err)
	}
	// cook may be reading it.
	if err := os.Rename(path+".new", path); err != nil {
		s.t.Fatal(err)
	}
}
