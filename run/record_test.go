package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAFullLogIsNotSaidToHoldAllOfACheck(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "full")
	log, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	k := &keeping{Record: Record{Run: "12-20261227T120000Z", Number: 12}, log: log, left: 10}
	for i, want := range []string{"To see all of it, run cook logs 12", "not all of it was kept", "not all of it was kept"} {
		name := k.check("loud")
		if _, err := k.Write([]byte("sixsix")); err != nil {
			t.Fatal(err)
		}
		if got := k.rest(name); !strings.Contains(got, want) || !strings.HasSuffix(got, name) {
			t.Errorf("after check %d, it says %q, want %q and the name %q", i+1, got, want, name)
		}
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(text), name); n != 1 {
			t.Errorf("%q is in the log %d times:\n%s", name, n, text)
		}
	}
}
