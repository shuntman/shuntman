package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// order prints what it keeps, and a refused command line changes nothing.
// Mutation: storing before the names are checked.
func TestOrderCommand(t *testing.T) {
	dir := t.TempDir()
	svc := services{stateDir: func() string { return dir }, now: func() time.Time { return time.Unix(1_800_000_000, 0) }}
	for _, c := range []struct {
		args string
		code int
		out  string
	}{
		{"order", exitOK, ""},
		{"order BETA ALPHA", exitOK, "BETA\nALPHA\n"},
		{"order beta", exitUsage, ""},
		{"order ALPHA ALPHA", exitUsage, ""},
		{"order --clear ALPHA", exitUsage, ""},
		{"order --nope", exitUsage, ""},
		{"order A B C D E F G H I J K L M N O P Q", exitUsage, ""},
		{"order", exitOK, "BETA\nALPHA\n"},
		{"order --clear", exitOK, ""},
		{"order", exitOK, ""},
	} {
		code, out, stderr := do(t, svc, strings.Fields(c.args)...)
		if code != c.code || out != c.out || (stderr != "") != (code != exitOK) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want %d, %q", c.args, code, out, stderr, c.code, c.out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "order.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, stderr := do(t, svc, "order", "ALPHA"); code != exitError || out != "" || stderr == "" {
		t.Errorf("over a malformed file: exit %d, %q, %q; want 1 and why", code, out, stderr)
	}
}
