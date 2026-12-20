package main

import (
	"flag"
	"io"
	"slices"
	"strings"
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

func TestReturnKeepEmptyIsAnError(t *testing.T) {
	var out, errb strings.Builder
	if code := run([]string{"return", "--keep", "--empty"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "don't go together") {
		t.Fatal(code, errb.String())
	}
	out.Reset()
	run([]string{"--help"}, &out, &errb)
	if !strings.Contains(out.String(), "return [name] [-m msg] [--keep|--empty]") {
		t.Fatal(out.String())
	}
}
