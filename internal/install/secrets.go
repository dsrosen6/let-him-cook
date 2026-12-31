package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
)

// settings are the endings of files that hold text for a program. A word such as
// "password" says little in the name of a program or its source.
const settings = `\.(cfg|conf|ini|json|properties|toml|txt|ya?ml)`

// secretName is what the name of a file with a secret looks like, or of a copy of one.
var secretName = regexp.MustCompile(`(?i)^(` + strings.Join([]string{
	`.*\.env`, `\.env\..*`, `\.envrc`,
	`.*\.(key|p12|pfx|jks|keystore|kdbx|ppk)`,
	`.*(key|private)\.pem`, // other .pem files are mostly certificates
	`id_(rsa|dsa|ecdsa|ed25519)(_sk)?`,
	`\.(netrc|pgpass|npmrc|pypirc|git-credentials|htpasswd|my\.cnf)`,
	`(secret|password|credential|token)s?`,
	`.*(secret|password|credential|api[-_]?key|private[-_]?key).*` + settings,
	`.*tokens?([^a-z].*)?` + settings,
}, "|") + `)(~|\.(bak|old|orig|save))?$`)

// publicName is what such a name looks like when there is no secret in it: an example, the
// settings that come with Go, and the public key of DNS.
var publicName = regexp.MustCompile(`(?i)(^|\.)(example|sample|template|dist)(\.|$)|^go\.env$|^root\.key$`)

// listSecrets prints the files in the mounted folders that every account can read and
// whose names suggest a secret, each with the command that closes it off. It opens and
// changes none of them.
func listSecrets(ctx context.Context, out io.Writer) error {
	files, unseen, err := readableSecrets(ctx)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		fmt.Fprintln(out, "\nNo file that every account can read in the folders that the job units mount has a name that suggests a secret.")
	} else {
		fmt.Fprint(out, "\nEvery account on this server can read these files, so sessions and checks can too, and their\n"+
			"names suggest a secret. cook looked only at the names, and changed nothing. If there is a\n"+
			"secret in one, run the command below it, which closes it to all but its owner and group:\n\n")
		for _, path := range files {
			shown := path
			if !printable(path) {
				shown = quoteUnprintable(path)
			}
			fmt.Fprintf(out, "  %s\n    %s\n", shown, quote([]string{"sudo", "chmod", "o=", path}))
		}
		fmt.Fprint(out, "\nA service that is neither the owner nor in the group can't read the file after that. To let\n"+
			"it, first give the file to the service's group with: sudo chgrp GROUP FILE\n")
	}
	if len(unseen) > 0 {
		fmt.Fprint(out, "\nThis account can't see what is in these folders, but a session can open files there if it\n"+
			"knows their names. These commands list what every account can read:\n\n")
		for _, path := range unseen {
			fmt.Fprintf(out, "  %s\n", quote([]string{"sudo", "find", path, "-type", "f", "-perm", "-004"}))
		}
	}
	return nil
}

// readableSecrets returns those files, and the folders that are open to every account but
// don't show this one what is in them.
func readableSecrets(ctx context.Context) (files, unseen []string, err error) {
	var mounted []string
	for _, folder := range jobunit.SystemFolders {
		// systemd follows a link here too. Most often it is /bin, which leads into /usr.
		folder, err := filepath.EvalSymlinks(folder)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("looking for secrets that sessions could read: %w", err)
		}
		if within(folder, mounted) == "" {
			mounted = append(mounted, folder)
		}
	}
	for _, folder := range mounted {
		if err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, fs.ErrNotExist) {
				return nil // it went away meanwhile
			}
			if err != nil {
				unseen = append(unseen, path)
				return nil
			}
			if entry.IsDir() {
				if about, err := entry.Info(); err == nil && about.Mode()&0o001 == 0 {
					return fs.SkipDir
				}
				return nil
			}
			if !secretName.MatchString(entry.Name()) || publicName.MatchString(entry.Name()) {
				return nil
			}
			// A link has no permissions of its own, and may lead out of the job unit.
			if path, err = filepath.EvalSymlinks(path); err == nil && allCanRead(path, within(path, mounted)) {
				files = append(files, path)
			}
			return nil
		}); err != nil {
			return nil, nil, fmt.Errorf("looking for secrets that sessions could read: %w", err)
		}
	}
	slices.Sort(files)
	return slices.Compact(files), unseen, nil
}

// within returns the folder that the path is in, or nothing.
func within(path string, folders []string) string {
	for _, folder := range folders {
		if path == folder || strings.HasPrefix(path, folder+"/") {
			return folder
		}
	}
	return ""
}

// allCanRead says whether every account can read a file in a mounted folder. What is above
// that folder doesn't count, because the mount goes around it.
func allCanRead(path, folder string) bool {
	if folder == "" {
		return false
	}
	about, err := os.Lstat(path)
	if err != nil || !about.Mode().IsRegular() || about.Mode()&0o004 == 0 {
		return false
	}
	for path != folder {
		path = filepath.Dir(path)
		if about, err := os.Lstat(path); err != nil || about.Mode()&0o001 == 0 {
			return false
		}
	}
	return true
}
