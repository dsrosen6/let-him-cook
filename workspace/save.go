package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
)

// savingRefs is what the names of the refs start with that Save needs for a moment.
const savingRefs = "refs/let-him-cook/saving/"

// HasUncommitted says whether a kept bundle holds changes that were in no commit.
func HasUncommitted(bundle string) (bool, error) {
	file, err := os.Open(bundle)
	if err != nil {
		return false, err
	}
	defer file.Close()
	header, err := io.ReadAll(io.LimitReader(file, maxHeader))
	if err != nil {
		return false, err
	}
	work, err := readHeader(header)
	return work.Unfinished != "", err
}

// Save brings the work in a kept bundle of a run into a clone of the maintainer's, as
// local branches whose names start with the one given, and returns those. It needs no
// network: the commits that the work starts from come from the runner's clone. No branch
// that is there changes. One that has the work already is returned, and beside any other
// the work gets a name with a number.
func Save(ctx context.Context, clone, run, bundle, to, branches string, onlyUncommitted bool) (saved []string, err error) {
	defer func() { err = errors.Join(err, dropSaving(context.WithoutCancel(ctx), to)) }()
	fetch := []string{"fetch", "--quiet", "--atomic", "--no-tags", "--no-prune", "--no-recurse-submodules", "--no-write-fetch-head", "--no-auto-maintenance"}
	starts, err := startsOf(ctx, clone, run)
	if err != nil {
		return nil, err
	}
	for i, ref := range starts {
		if _, err := Git(ctx, to, append(fetch, clone, fmt.Sprintf("+%s:%sstart/%d", ref, savingRefs, i))...); err != nil {
			return nil, err
		}
	}
	const work = savingRefs + "work/"
	wanted := "+" + BundleRefs + "*:" + work + "*"
	if onlyUncommitted {
		wanted = "+" + unfinishedRef + ":" + work + "unfinished"
	}
	if _, err := Git(ctx, to, append(fetch, bundle, wanted)...); err != nil {
		return nil, err
	}
	found, err := Git(ctx, to, "for-each-ref", "--format=%(refname) %(objectname)", work)
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(found) {
		ref, commit, _ := strings.Cut(strings.TrimSpace(line), " ")
		branch, err := keepBranch(ctx, to, branches, strings.TrimPrefix(ref, work), commit)
		if err != nil {
			return nil, err
		}
		saved = append(saved, branch)
	}
	return saved, nil
}

// keepBranch returns a branch that has the commit, and makes one if there is none.
func keepBranch(ctx context.Context, clone, branches, name, commit string) (string, error) {
	for i := 1; ; i++ {
		branch := branches + "/" + name
		if i > 1 {
			branch = fmt.Sprintf("%s-%d/%s", branches, i, name)
		}
		there, err := Git(ctx, clone, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch)
		if err != nil {
			return "", err
		}
		if there == "" {
			// The empty value has git refuse if there is one by now.
			_, err := Git(ctx, clone, "update-ref", "refs/heads/"+branch, commit, "")
			return branch, err
		}
		if _, err = Git(ctx, clone, "merge-base", "--is-ancestor", commit, there); err == nil {
			return branch, nil
		}
		if exitCode(err) != 1 {
			return "", err
		}
	}
}

// dropSaving also deletes what a Save left that was killed.
func dropSaving(ctx context.Context, clone string) error {
	refs, err := Git(ctx, clone, "for-each-ref", "--format=%(refname)", savingRefs)
	if err != nil {
		return err
	}
	for ref := range strings.Lines(refs) {
		if _, err := Git(ctx, clone, "update-ref", "-d", strings.TrimSpace(ref)); err != nil {
			return err
		}
	}
	return nil
}

// startsOf returns the refs of a run in the runner's clone, or none without that clone.
func startsOf(ctx context.Context, clone, run string) ([]string, error) {
	if _, err := os.Stat(clone); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return refsOf(ctx, clone, run)
}
