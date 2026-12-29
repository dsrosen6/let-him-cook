package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// savingRefs is what the names of the refs start with that Save needs for a moment.
const savingRefs = "refs/let-him-cook/saving/"

// Save brings the work in a kept bundle of a run into a clone of the maintainer's, as
// local branches whose names start with the one given, and returns those. It needs no
// network: the commits that the work starts from come from the runner's clone.
func Save(ctx context.Context, clone, run, bundle, to, branches string) (saved []string, err error) {
	fetch := []string{"fetch", "--quiet", "--atomic", "--no-tags", "--no-prune", "--no-recurse-submodules", "--no-write-fetch-head", "--no-auto-maintenance"}
	refs, err := startsOf(ctx, clone, run)
	if err != nil {
		return nil, err
	}
	// A commit that no ref leads to would do for git here, but not for its next tidying up.
	for i, ref := range refs {
		temporary := fmt.Sprint(savingRefs, i)
		if _, err := Git(ctx, to, append(fetch, clone, "+"+ref+":"+temporary)...); err != nil {
			return nil, err
		}
		defer func() {
			_, dropErr := Git(context.WithoutCancel(ctx), to, "update-ref", "-d", temporary)
			err = errors.Join(err, dropErr)
		}()
	}
	// Without a plus, so that no branch of the maintainer's is ever replaced.
	if _, err := Git(ctx, to, append(fetch, bundle, BundleRefs+"*:refs/heads/"+branches+"/*")...); err != nil {
		return nil, err
	}
	all, err := Git(ctx, to, "for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads/"+branches+"/")
	return strings.Fields(all), err
}

// startsOf returns the refs of a run in the runner's clone, or none without that clone.
func startsOf(ctx context.Context, clone, run string) ([]string, error) {
	if _, err := os.Stat(clone); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return refsOf(ctx, clone, run)
}
