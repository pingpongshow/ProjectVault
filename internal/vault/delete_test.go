package vault

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/pingpongshow/projectvault/internal/gitx"
	"github.com/pingpongshow/projectvault/internal/store"
)

func TestDeleteRestorePurge(t *testing.T) {
	v, srv := setup(t)
	head := must(t, repoOf(t, v, "demo"), "rev-parse", "HEAD")
	write(t, srv, "unsaved.txt", "not in the history\n")
	if err := v.Create("other"); err != nil {
		t.Fatal(err)
	}
	co, _, err := v.Checkout("demo", "d1", "MacBook", "/tmp/demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := v.Checkout("other", "d1", "MacBook", "/tmp/other"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Store.AddComment("demo", "keep me"); err != nil {
		t.Fatal(err)
	}
	if err := v.Store.SetInfo("demo", "what it is", store.Paused); err != nil {
		t.Fatal(err)
	}

	d, err := v.Delete("demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Repo("demo"); err != ErrNotFound {
		t.Fatal("still there:", err)
	}
	if _, err := v.Repo("other"); err != nil || len(v.Checkouts("other")) != 1 {
		t.Fatal("another project was touched")
	}
	if len(v.Checkouts("demo")) != 0 || len(v.Store.Comments("demo")) != 0 || v.Store.MetaOf("demo").Description != "" {
		t.Fatal("the state still has the deleted project")
	}
	if _, err := v.Return(co.ID); err != ErrNoCheck {
		t.Fatal("return into a deleted project:", err)
	}

	// A new project may take the name, and must not get the old one's notes;
	// it can't be overwritten by a restore, and can be deleted as well.
	if err := v.Create("demo"); err != nil {
		t.Fatal(err)
	}
	if len(v.Store.Comments("demo")) != 0 {
		t.Fatal("old comments on a new project")
	}
	if _, err := v.Restore(d.ID); err != ErrExists {
		t.Fatal("restore over another project:", err)
	}
	d2, err := v.Delete("demo")
	if err != nil {
		t.Fatal(err)
	}
	if d2.ID == d.ID || len(v.Deleted()) != 2 {
		t.Fatal("two deleted projects of one name are mixed up:", d.ID, d2.ID)
	}
	if _, err := v.Purge(d2.ID); err != nil {
		t.Fatal(err)
	}

	// The list is in the state file, so it survives a restart.
	st, err := store.Open(filepath.Join(filepath.Dir(v.Root), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	v = New(v.Root, st, "Server", "server@example.invalid")
	if name, err := v.Restore(d.ID); err != nil || name != "demo" {
		t.Fatal(name, err)
	}
	if got := must(t, repoOf(t, v, "demo"), "rev-parse", "HEAD"); got != head {
		t.Fatal("history changed:", got, head)
	}
	if read(t, srv, "unsaved.txt") != "not in the history\n" {
		t.Fatal("unsaved edit lost")
	}
	m := v.Store.MetaOf("demo")
	if cs := v.Store.Comments("demo"); len(cs) != 1 || cs[0].Text != "keep me" || m.Description != "what it is" || m.Status != store.Paused {
		t.Fatal("notes lost:", cs, m)
	}
	if cs := v.Checkouts("demo"); len(cs) != 1 || cs[0].ID != co.ID || cs[0].State != store.OpenState {
		t.Fatal("checkout lost:", cs)
	}
	if len(v.Deleted()) != 0 {
		t.Fatal("still listed as deleted")
	}

	d, err = v.Delete("demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Purge(d.ID); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(v.DeletedDir()); len(ents) != 0 || len(v.Deleted()) != 0 {
		t.Fatal("not gone for good:", ents)
	}
	if _, err := v.Restore(d.ID); err != ErrNotDeleted {
		t.Fatal(err)
	}
}

// A state file edited or damaged must never make a purge reach outside the
// deleted folder, and what is partly removed can't come back.
func TestDeleteRefusals(t *testing.T) {
	v, _ := setup(t)
	for _, n := range []string{"", ".", "..", "../projects", "nope"} {
		if _, err := v.Delete(n); err != ErrNotFound {
			t.Fatalf("Delete(%q): %v", n, err)
		}
	}
	for _, id := range []string{"", ".", "..", "../projects", "../projects/demo"} {
		_ = v.Store.Update(func(st *store.State) error {
			st.Deleted = []*store.Deleted{{ID: id, Name: "demo"}}
			return nil
		})
		if _, err := v.Purge(id); err != ErrNotDeleted {
			t.Fatalf("Purge(%q): %v", id, err)
		}
	}
	if _, err := v.Repo("demo"); err != nil {
		t.Fatal("a refused purge removed something")
	}
	_ = v.Store.Update(func(st *store.State) error { st.Deleted = nil; return nil })
	d, err := v.Delete("demo")
	if err != nil {
		t.Fatal(err)
	}
	_ = v.Store.Update(func(st *store.State) error { st.FindDeleted(d.ID).Purging = true; return nil })
	if _, err := v.Restore(d.ID); err == nil {
		t.Fatal("restored a partly removed project")
	}
}

// When the state can't be saved, the project stays where it was.
func TestDeleteUndoneWhenNotSaved(t *testing.T) {
	v, _ := setup(t)
	if _, err := v.Store.AddComment("demo", "keep me"); err != nil {
		t.Fatal(err)
	}
	block := filepath.Join(filepath.Dir(v.Root), "state.json.new")
	if err := os.Mkdir(block, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Delete("demo"); err == nil {
		t.Fatal("deleted without a record")
	}
	if _, err := v.Repo("demo"); err != nil || len(v.Store.Comments("demo")) != 1 || len(v.Deleted()) != 0 {
		t.Fatal("not put back:", err)
	}
	os.Remove(block)
	d, err := v.Delete("demo")
	if err != nil {
		t.Fatal(err)
	}
	os.Mkdir(block, 0o755)
	if _, err := v.Restore(d.ID); err == nil {
		t.Fatal("restored without a record")
	}
	os.Remove(block)
	if len(v.Deleted()) != 1 {
		t.Fatal("lost from the list")
	}
	if _, err := v.Restore(d.ID); err != nil {
		t.Fatal(err)
	}
}

func repoOf(t *testing.T, v *Vault, name string) gitx.Repo {
	t.Helper()
	r, err := v.Repo(name)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
