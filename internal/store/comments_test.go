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
