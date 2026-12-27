package vault

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/pingpongshow/projectvault/internal/store"
)

// Deleting a project moves its folder, history and all, out of the projects
// folder to "deleted" beside it, and what the server knew about it (comments,
// description, checkouts) into the state's list of deleted projects. It can be
// restored from there until it is deleted for good.

// ErrNotDeleted means there is no such deleted project.
var ErrNotDeleted = errors.New("no such deleted project")

// DeletedDir is where deleted projects are kept: on the same volume as the
// projects, so that deleting and restoring only move a folder.
func (v *Vault) DeletedDir() string { return filepath.Join(filepath.Dir(v.Root), "deleted") }

// Delete moves a project to the deleted ones and returns its record.
func (v *Vault) Delete(name string) (*store.Deleted, error) {
	if !ValidName(name) {
		return nil, ErrNotFound
	}
	defer v.Lock(name)()
	r, err := v.Repo(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(v.DeletedDir(), 0o775); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	id := name + "." + now.Format("20060102-150405")
	for i := 2; ; i++ {
		if _, err := os.Lstat(filepath.Join(v.DeletedDir(), id)); errors.Is(err, os.ErrNotExist) {
			break
		} else if err != nil {
			return nil, err
		}
		id = fmt.Sprintf("%s.%s-%d", name, now.Format("20060102-150405"), i)
	}
	dir := filepath.Join(v.DeletedDir(), id)
	if err := os.Rename(r.Dir, dir); err != nil {
		return nil, err
	}
	d := &store.Deleted{ID: id, Name: name, At: now}
	if err := v.Store.Update(func(st *store.State) error { st.TakeOut(d); return nil }); err != nil {
		// Not on record, so not deleted: put everything back.
		_ = v.Store.Update(func(st *store.State) error { st.PutBack(id); return nil })
		return nil, errors.Join(err, os.Rename(dir, r.Dir))
	}
	return d, nil
}

// Deleted lists the deleted projects, newest first.
func (v *Vault) Deleted() []store.Deleted {
	var out []store.Deleted
	v.Store.View(func(st *store.State) {
		for i := len(st.Deleted) - 1; i >= 0; i-- {
			d := *st.Deleted[i]
			if d.Meta != nil {
				m := *d.Meta
				d.Meta = &m
			}
			out = append(out, d)
		}
	})
	return out
}

// lockDeleted finds a deleted project and takes the lock of its name.
func (v *Vault) lockDeleted(id string) (store.Deleted, func(), error) {
	find := func() (d store.Deleted, ok bool) {
		v.Store.View(func(st *store.State) {
			if p := st.FindDeleted(id); p != nil {
				d, ok = *p, true
			}
		})
		return d, ok
	}
	d, ok := find()
	if !ok || !ValidName(d.Name) || d.ID != filepath.Base(d.ID) || d.ID == "." || d.ID == ".." {
		return d, nil, ErrNotDeleted
	}
	release := v.Lock(d.Name)
	// Someone else may have restored or removed it before the lock was ours.
	if d, ok = find(); !ok {
		release()
		return d, nil, ErrNotDeleted
	}
	return d, release, nil
}

// Restore puts a deleted project back as it was and returns its name. It is
// refused while another project has the name.
func (v *Vault) Restore(id string) (string, error) {
	d, release, err := v.lockDeleted(id)
	if err != nil {
		return "", err
	}
	defer release()
	if d.Purging {
		return "", errors.New("part of this project is gone already, so it can't be restored")
	}
	from, to := filepath.Join(v.DeletedDir(), d.ID), filepath.Join(v.Root, d.Name)
	if _, err := os.Lstat(to); err == nil {
		return "", ErrExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.Rename(from, to); err != nil {
		return "", err
	}
	if err := v.Store.Update(func(st *store.State) error { st.PutBack(id); return nil }); err != nil {
		_ = v.Store.Update(func(st *store.State) error { st.TakeOut(&d); return nil })
		return "", errors.Join(err, os.Rename(to, from))
	}
	r, err := v.Repo(d.Name)
	if err != nil {
		return "", err
	}
	// The app may have been updated while the project was away.
	return d.Name, Prepare(r)
}

// Purge deletes a deleted project for good and returns its name. If it stops
// part way the project stays listed, can no longer be restored, and Purge can
// be tried again.
func (v *Vault) Purge(id string) (string, error) {
	d, release, err := v.lockDeleted(id)
	if err != nil {
		return "", err
	}
	defer release()
	err = v.Store.Update(func(st *store.State) error {
		if p := st.FindDeleted(id); p != nil {
			p.Purging = true
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if err := os.RemoveAll(filepath.Join(v.DeletedDir(), d.ID)); err != nil {
		return "", err
	}
	return d.Name, v.Store.Update(func(st *store.State) error { st.DropDeleted(id); return nil })
}
