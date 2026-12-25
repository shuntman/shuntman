package order

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var now = time.UnixMilli(1_800_000_000_000)

// Only the exact shape is an order; anything else, a repeated name or a time
// over 30 s ahead is none, so the next writer replaces it. Mutations: dropping
// Check or the bound on the time in ParseVar.
func TestParseVar(t *testing.T) {
	for v, want := range map[string]string{
		"1800000000000 BETA ALPHA":                 "BETA ALPHA",
		"1800000000000":                            "",
		"1800000030000 ALPHA":                      "ALPHA",
		"1800000030001 ALPHA":                      "none",
		"1800000000000 ALPHA ALPHA":                "none",
		"1800000000000 alpha":                      "none",
		"1800000000000  ALPHA":                     "none",
		"1800000000000 ALPHA ":                     "none",
		"1800000000000 ALPHA\n":                    "none",
		"180000000000 ALPHA":                       "none",
		"1800000000000" + strings.Repeat(" A", 17): "none",
		"": "none",
	} {
		o := ParseVar(v, now)
		got := strings.Join(o.Machines, " ")
		if o.SetMS == 0 {
			got = "none"
		}
		if got != want {
			t.Errorf("ParseVar(%q) = %q, want %q", v, got, want)
		}
		if want != "none" && o.Var() != v {
			t.Errorf("Var() = %q, want %q", o.Var(), v)
		}
	}
}

// A stored order is later than the one before, also when the clock went back,
// and only the user can read it. A clear is an order of its own. Mutation: the
// time alone as SetMS.
func TestStoreAndLoad(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if o, err := Load(dir); err != nil || o.SetMS != 0 {
		t.Fatalf("no file: %+v, %v", o, err)
	}
	first, err := Store(dir, []string{"BETA", "ALPHA"}, now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Store(dir, nil, now.Add(-time.Hour))
	if err != nil || second.SetMS != first.SetMS+1 {
		t.Fatalf("after a step back %+v, %v; want %d", second, err, first.SetMS+1)
	}
	got, err := Load(dir)
	if err != nil || got.SetMS != second.SetMS || got.Machines == nil || len(got.Machines) != 0 {
		t.Fatalf("Load = %+v, %v", got, err)
	}
	path := filepath.Join(dir, fileName)
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", fi.Mode(), err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Store(dir, []string{"ALPHA"}, now); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("over a malformed file: %v, want an error naming it", err)
	}
}

// A machine the order does not list comes after the listed ones, by name.
func TestCompare(t *testing.T) {
	got := []string{"DELTA", "ALPHA", "GAMMA", "BETA"}
	slices.SortFunc(got, Order{Machines: []string{"GAMMA", "ALPHA"}}.Compare)
	if want := []string{"GAMMA", "ALPHA", "BETA", "DELTA"}; !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}
