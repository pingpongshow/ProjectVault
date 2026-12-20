package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddComment("a", " \r\n "); !errors.Is(err, ErrEmptyComment) {
		t.Fatal("empty comment:", err)
	}
	if _, err := s.AddComment("a", strings.Repeat("x", MaxComment+1)); !errors.Is(err, ErrLongComment) {
		t.Fatal("long comment:", err)
	}
	first, _ := s.AddComment("a", "  first\r\nline two ")
	second, _ := s.AddComment("a", "second")
	s.AddComment("b", "other project")
	if first.Text != "first\nline two" {
		t.Fatalf("text %q", first.Text)
	}

	// Kept across a restart, newest first, per project.
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	cs := s.Comments("a")
	if len(cs) != 2 || cs[0].ID != second.ID || cs[1].ID != first.ID {
		t.Fatalf("comments %+v", cs)
	}
	if len(s.Comments("b")) != 1 || len(s.Comments("none")) != 0 {
		t.Fatal("per project")
	}

	s.DeleteComment("a", first.ID)
	s.DeleteComment("a", "not-there")
	if cs := s.Comments("a"); len(cs) != 1 || cs[0].ID != second.ID {
		t.Fatalf("after delete %+v", cs)
	}
	s.DeleteComment("a", second.ID)
	s.View(func(st *State) {
		if _, ok := st.Comments["a"]; ok {
			t.Fatal("empty list kept")
		}
	})
}

func TestCommentEditPinAndMeta(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "s.json"))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.AddComment("p", "first")
	b, _ := s.AddComment("p", "second")
	if err := s.EditComment("p", a.ID, "first, edited"); err != nil {
		t.Fatal(err)
	}
	if err := s.EditComment("p", a.ID, "  "); err != ErrEmptyComment {
		t.Fatal(err)
	}
	if err := s.PinComment("p", a.ID, true); err != nil {
		t.Fatal(err)
	}
	cs := s.Comments("p")
	if cs[0].ID != a.ID || !cs[0].Pinned || cs[0].Edited.IsZero() || cs[1].ID != b.ID {
		t.Fatalf("%+v", cs)
	}
	_ = s.PinComment("p", b.ID, true)
	if cs = s.Comments("p"); cs[0].ID != b.ID || cs[1].Pinned {
		t.Fatalf("only one pinned: %+v", cs)
	}
	if err := s.SetInfo("p", "  A   radio\n tool ", Paused); err != nil {
		t.Fatal(err)
	}
	if err := s.SetInfo("p", "", "gone"); err == nil {
		t.Fatal("bad status taken")
	}
	s2, _ := Open(s.path)
	if m := s2.MetaOf("p"); m.Description != "A radio tool" || m.StatusOf() != Paused {
		t.Fatalf("%+v", m)
	}
	if m := s2.MetaOf("other"); m.StatusOf() != Active {
		t.Fatal("default status")
	}
}
