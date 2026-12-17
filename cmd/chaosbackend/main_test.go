package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunRejectsInvalidSettings(t *testing.T) {
	var out bytes.Buffer
	err := run([]string{"-error-rate", "1.5"}, &out)
	if err == nil || !strings.Contains(err.Error(), "error_rate") {
		t.Fatalf("err = %v, want a rate error", err)
	}
}
