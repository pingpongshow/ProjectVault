package main

import (
	"flag"
	"io"
	"slices"
	"testing"
)

func TestParseFlagsAnywhere(t *testing.T) {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	j := fs.Bool("json", false, "")
	m := fs.String("m", "", "")
	pos, err := parse(fs, []string{"demo", "--json", "-m", "hi there", "dir", "--", "-odd"})
	if err != nil || !*j || *m != "hi there" || !slices.Equal(pos, []string{"demo", "dir", "-odd"}) {
		t.Fatal(pos, err, *j, *m)
	}
}
