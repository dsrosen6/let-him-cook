package jobunit

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// The names under which a run finds its own programs.
const (
	Cook   = "cook"
	Claude = "claude"
)

// thisProgram leads to the running program, also when its file was replaced or
// deleted since.
const thisProgram = "/proc/self/exe"

// KeepPrograms puts this program and Claude Code, which is at the given path, into
// a new folder for one run. An update or a cleanup then doesn't change the run.
func KeepPrograms(folder, claude string) error {
	if err := os.MkdirAll(filepath.Dir(folder), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(folder, 0o700); err != nil {
		return err
	}
	err := errors.Join(
		place(filepath.Join(folder, Cook), thisProgram),
		place(filepath.Join(folder, Claude), claude),
	)
	if err != nil {
		return errors.Join(err, os.RemoveAll(folder))
	}
	return nil
}

// place puts a program where nothing is yet, so that the job account can run it.
// It makes a hard link where that is possible, because Claude Code has over 300 MB.
// An installer puts a new file in the old one's place, which leaves a link alone.
func place(to, from string) (err error) {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	have, err := in.Stat()
	if err != nil {
		return err
	}
	if !have.Mode().IsRegular() {
		return fmt.Errorf("%s isn't a file", from)
	}

	// A link has the mode of the original.
	const readAndRun = 0o005
	if have.Mode()&readAndRun == readAndRun && link(to, from, have) {
		return nil
	}
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	if err := out.Chmod(0o755); err != nil { // whatever the umask is
		return err
	}
	_, err = io.Copy(out, in)
	return err
}

// link reports whether it made a hard link to the file want, which was at from.
// It can't on another disk, or when the file belongs to someone else.
func link(to, from string, want os.FileInfo) bool {
	path, err := filepath.EvalSymlinks(from)
	if err != nil || os.Link(path, to) != nil {
		return false
	}
	// Another file may have taken its place since it was opened.
	if got, err := os.Lstat(to); err == nil && os.SameFile(got, want) {
		return true
	}
	os.Remove(to)
	return false
}
