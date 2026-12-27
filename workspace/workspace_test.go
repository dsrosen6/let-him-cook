package workspace

import (
	"bytes"
	"strings"
	"testing"
)

// A bundle of the real limit's size would take the everyday tests too long.
func TestTheUnitCanSendOnlySoMuch(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	l := &limited{left: 5, out: &out}
	if _, err := l.Write([]byte("12345")); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Write([]byte("6")); err == nil || !strings.Contains(err.Error(), "sent more than") {
		t.Errorf("more than the limit got the error %v", err)
	}
	if out.String() != "12345" {
		t.Errorf("%q was passed on", &out)
	}
}
