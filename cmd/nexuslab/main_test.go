package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestSmallRunPrintsATable(t *testing.T) {
	var out, errs bytes.Buffer
	err := run(context.Background(), []string{"-requests", "100", "-workers", "4", "-runs", "1", "-scenarios", "healthy", "-algorithms", "round-robin,p2c-ewma"}, &out, &errs)
	if err != nil {
		t.Fatal(err, errs.String())
	}
	for _, want := range []string{"| healthy | round-robin |", "| healthy | p2c-ewma |", "median of 1 runs"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
}

func TestRejectsUnknownNames(t *testing.T) {
	var out, errs bytes.Buffer
	for _, args := range [][]string{{"-scenarios", "on-fire"}, {"-algorithms", "fastest"}, {"-runs", "0"}} {
		if err := run(context.Background(), args, &out, &errs); err == nil {
			t.Errorf("%v: want an error", args)
		}
	}
}
