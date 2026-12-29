package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// put makes a file with this mode in the folder of the made-up server. Every folder above
// it is open to all accounts, whatever the umask is.
func (s madeUpServer) put(path string, mode fs.FileMode) string {
	s.t.Helper()
	path = filepath.Join(s.dir, path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	for dir := filepath.Dir(path); dir != s.dir; dir = filepath.Dir(dir) {
		if err := os.Chmod(dir, 0o755); err != nil {
			s.t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, []byte("planted-secret"), mode); err != nil {
		s.t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		s.t.Fatal(err)
	}
	return path
}

// listed returns the paths that cook install listed, with the command below each.
func listed(out string) map[string]string {
	found := map[string]string{}
	lines := strings.Split(out, "\n")
	for i, line := range lines[1:] {
		if command, is := strings.CutPrefix(line, "    sudo chmod o= "); is {
			found[strings.TrimSpace(lines[i])] = "chmod o= " + command
		}
	}
	return found
}

func TestInstallListsSecretsThatEveryAccountCanRead(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	s := i.madeUpServer
	want := map[string]bool{}
	for _, path := range []string{
		"opt/app/.env", "opt/app/.env.production", "opt/app/prod.env", "opt/app/.env.bak", "opt/app/.npmrc",
		"opt/keys/id_ed25519", "opt/keys/store.p12", "etc/app/tls.KEY", "etc/app/privkey.pem",
		"etc/app/secrets.yml", "etc/app/credentials", "etc/app/api-token.txt", "usr/local/share/db_password.conf",
	} {
		want[s.put(path, 0o644)] = true
	}
	want[s.put("opt/app/others.key", 0o604)] = true
	// The name of the link gives it away, and not that of the file.
	want[s.put("opt/shared/plain", 0o644)] = true
	link := func(to, at string) {
		if err := os.Symlink(to, filepath.Join(s.dir, at)); err != nil {
			t.Fatal(err)
		}
	}
	link("../shared/plain", "opt/app/linked.key")

	// Not all accounts can read these, or the name says nothing.
	s.put("opt/app/group.key", 0o640)
	s.put("opt/closed/.env", 0o644)
	if err := os.Chmod(filepath.Join(s.dir, "opt/closed"), 0o750); err != nil {
		t.Fatal(err)
	}
	link("../closed/.env", "opt/app/closed.key")
	link(s.put("srv/app/.env", 0o644), "opt/app/unmounted.key")
	for _, path := range []string{
		"opt/app/.env.example", "opt/app/secrets.sample.yml", "opt/app/cert.pem", "opt/app/token.go", "opt/app/tokenizer.json",
		"opt/keys/id_ed25519.pub", "etc/passwd", "etc/environment", "usr/local/go/go.env", "usr/share/dns/root.key",
		"usr/bin/ask-password",
	} {
		s.put(path, 0o644)
	}

	out, err := i.install("y\n")
	if err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	out = strings.ReplaceAll(out, "\r", "")
	lacks(t, out, "planted-secret", "can't see")
	got := listed(out)
	for path := range want {
		if got[path] == "" {
			t.Errorf("%s isn't listed", path)
		}
		if about, err := os.Stat(path); err != nil || about.Mode().Perm()&0o004 == 0 {
			t.Errorf("cook install changed %s itself (%v)", path, err)
		}
	}
	for path, command := range got {
		if !want[path] {
			t.Errorf("%s is listed", path)
		}
		if said, err := exec.CommandContext(t.Context(), "sh", "-c", command).CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", command, err, said)
		}
	}
	lacks(t, s.asRoot(), "chmod")

	// The commands it printed closed them all off.
	out, err = i.install("y\n")
	if err != nil {
		t.Fatalf("cook install again: %v\n%s", err, out)
	}
	if got := listed(strings.ReplaceAll(out, "\r", "")); len(got) > 0 {
		t.Errorf("still listed: %v", got)
	}
	contains(t, out, "No file that every account can read")
}

// Another account may have chosen the names, and a person copies the commands.
func TestInstallQuotesTheNamesOfSecrets(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	var paths []string
	for _, folder := range []string{"it's mine", "$(touch run)", "a;touch run", "a\n    sudo chmod o= x", "\x1b[2J", "\xff", `b\n`} {
		paths = append(paths, i.madeUpServer.put(filepath.Join("opt", folder, ".env"), 0o644))
	}
	out, err := i.install("y\n")
	if err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	lacks(t, out, "\x1b[2J", "\xff")
	// The $'…' of a name that can't be shown is new to some versions of sh.
	shell, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("there is no bash")
	}
	commands := listed(strings.ReplaceAll(out, "\r", ""))
	if len(commands) != len(paths) {
		t.Errorf("%d commands for %d files:\n%s", len(commands), len(paths), out)
	}
	dir := t.TempDir()
	for _, command := range commands {
		cmd := exec.CommandContext(t.Context(), shell, "-c", command)
		cmd.Dir = dir
		if said, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", command, err, said)
		}
	}
	for _, path := range paths {
		if about, err := os.Stat(path); err != nil || about.Mode().Perm() != 0o640 {
			t.Errorf("%q wasn't closed off (%v)", path, err)
		}
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) > 0 {
		t.Errorf("a name ran as a command: %v (%v)", left, err)
	}
}

func TestInstallNamesFoldersItCannotLookInto(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	hidden := filepath.Dir(i.madeUpServer.put("opt/hidden/.env", 0o644))
	// Closed to every account, so also to a session.
	closed := filepath.Dir(i.madeUpServer.put("opt/closed/.env", 0o644))
	for dir, mode := range map[string]fs.FileMode{hidden: 0o311, closed: 0o300} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(dir, 0o755) })
	}
	out, err := i.install("y\n")
	if err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	contains(t, out, "can't see", "sudo find "+hidden+" -type f -perm -004")
	lacks(t, out, closed)
}
