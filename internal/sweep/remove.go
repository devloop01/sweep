//go:build darwin && arm64

package sweep

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// Open opens root (already resolved and guarded) for Remove. Open it before
// scanning: from then on, deletion can't leave this folder even if its path
// is later swapped for a symlink.
func Open(root string) (*os.Root, error) {
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	opened, err1 := r.Stat(".")
	checked, err2 := os.Lstat(root)
	if err1 != nil || err2 != nil || !os.SameFile(opened, checked) {
		r.Close()
		return nil, fmt.Errorf("%s changed while opening it", root)
	}
	return r, nil
}

// beforeRemove lets tests change the tree between the last Vet and the delete.
var beforeRemove = func(path string) {}

// ErrChanged is what RemoveEach reports for a candidate it didn't move
// because it no longer passes the re-check: it changed since the scan.
var ErrChanged = errors.New("it changed since the scan")

// Remove moves each candidate that still passes Vet into the Trash folder
// trash (see FindTrash), with up to workers at once. sweep never deletes
// anything itself. Candidates that no longer pass are dropped silently. It
// returns the candidates actually moved (in input order) and one error per
// failure.
func Remove(r *os.Root, t Targets, cands []Candidate, workers int, trash string) (deleted []Candidate, errs []error) {
	done := make([]bool, len(cands))
	failed := make([]error, len(cands))
	RemoveEach(r, t, cands, workers, trash, func(i int, err error) {
		switch {
		case err == nil:
			done[i] = true
		case !errors.Is(err, ErrChanged):
			failed[i] = err
		}
	})
	for i, c := range cands {
		if done[i] {
			deleted = append(deleted, c)
		}
		if failed[i] != nil {
			errs = append(errs, failed[i])
		}
	}
	return deleted, errs
}

// RemoveEach is Remove that reports each candidate as soon as it's done:
// each(i, nil) once cands[i] is in the Trash, each(i, ErrChanged) when it
// no longer passes Vet and was left alone, or each(i, err) when the move
// failed. each is called once per candidate, from several goroutines.
//
// The re-check asks git about the whole batch afresh, but only once per
// repository (see repos), rather than once or twice per folder: deleting a
// monorepo's thousand node_modules runs two gits, not two thousand.
//
// A folder can be swapped between Vet and the move. So RemoveEach opens
// the target's parent (through r, so never outside root), holds it open,
// and moves the target only if it's the very folder the scan saw (same
// device and inode). A symlink or rename anywhere on the path leads to
// some other folder, which is refused. ponytail: what's left is a
// different folder swapped into the target's exact place between that
// check and the move; renaming it aside first and checking again would
// close that; such a folder still only ends up in the Trash.
// Candidates not from Scan (no scanned folder to compare) are refused, and
// so is a folder with another volume mounted inside it since the scan.
//
// Moving to the Trash is one rename on the same volume, so it's quick
// however big the folder is, but it frees no space until the Trash is
// emptied.
func RemoveEach(r *os.Root, t Targets, cands []Candidate, workers int, trash string, each func(i int, err error)) {
	root := r.Name()
	rs := &repos{t: t} // new for every batch: git answers for the tree as it is now, not at the scan
	defer rs.close()
	sem := make(chan struct{}, max(workers, 1))
	var wg sync.WaitGroup
	for i, c := range cands {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			each(i, moveOne(r, root, rs, t, c, trash))
		})
	}
	wg.Wait()
}

// moveOne re-checks c and moves it to the Trash; see RemoveEach.
func moveOne(r *os.Root, root string, rs *repos, t Targets, c Candidate, trash string) error {
	if c.fi == nil || !vetPath(root, c.Path, t) || rs.keepAll([]string{c.Path})[0] {
		return ErrChanged
	}
	rel, err := filepath.Rel(root, c.Path)
	if err != nil {
		return ErrChanged
	}
	beforeRemove(c.Path)
	parent, err := r.OpenRoot(filepath.Dir(rel))
	if err != nil {
		return ErrChanged
	}
	defer parent.Close()
	name := filepath.Base(rel)
	if fi, err := parent.Lstat(name); err != nil || !fi.IsDir() || !os.SameFile(fi, c.fi) {
		return ErrChanged
	}
	// The scan dropped targets with a volume mounted inside; one
	// mounted since (a disk image, a share) must not be emptied either.
	if mountedInside(c.Path, dev(c.fi)) {
		return ErrChanged
	}
	return toTrash(parent, name, trash, root, rel)
}
