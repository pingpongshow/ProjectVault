package store

import "time"

// Deleted is a project the owner deleted. Its folder is kept, under its ID,
// until it is restored or deleted for good; so is what the state had on it.
type Deleted struct {
	ID        string      `json:"id"` // also the folder's name
	Name      string      `json:"name"`
	At        time.Time   `json:"at"`
	Meta      *Meta       `json:"meta,omitempty"`
	Comments  []Comment   `json:"comments,omitempty"`
	Checkouts []*Checkout `json:"checkouts,omitempty"`
	// Purging is set before the folder is removed for good: from then on it
	// may not be whole.
	Purging bool `json:"purging,omitempty"`
}

// FindDeleted returns the deleted project with id, or nil.
func (st *State) FindDeleted(id string) *Deleted {
	for _, d := range st.Deleted {
		if d.ID == id {
			return d
		}
	}
	return nil
}

// TakeOut moves what the state has on project d.Name into d and lists d as
// deleted.
func (st *State) TakeOut(d *Deleted) {
	d.Meta, d.Comments, d.Checkouts = st.Projects[d.Name], st.Comments[d.Name], nil
	delete(st.Projects, d.Name)
	delete(st.Comments, d.Name)
	keep := []*Checkout{}
	for _, c := range st.Checkouts {
		if c.Project == d.Name {
			d.Checkouts = append(d.Checkouts, c)
		} else {
			keep = append(keep, c)
		}
	}
	st.Checkouts = keep
	st.Deleted = append(st.Deleted, d)
}

// PutBack undoes TakeOut.
func (st *State) PutBack(id string) {
	d := st.FindDeleted(id)
	if d == nil {
		return
	}
	if d.Meta != nil {
		if st.Projects == nil {
			st.Projects = map[string]*Meta{}
		}
		st.Projects[d.Name] = d.Meta
	}
	if len(d.Comments) > 0 {
		if st.Comments == nil {
			st.Comments = map[string][]Comment{}
		}
		st.Comments[d.Name] = d.Comments
	}
	st.Checkouts = append(st.Checkouts, d.Checkouts...)
	st.DropDeleted(id)
}

// DropDeleted takes a deleted project off the list.
func (st *State) DropDeleted(id string) {
	keep := []*Deleted{}
	for _, d := range st.Deleted {
		if d.ID != id {
			keep = append(keep, d)
		}
	}
	st.Deleted = keep
}
