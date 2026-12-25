package shuntman

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The README shows what a run says when the routing falls back. Those lines
// must be the ones route/route.sh prints, so the test runs the script for the
// three cases the README describes and looks for each annotation there,
// character for character. The hosted label is the one the README's own
// example passes, so a changed example forces the quoted lines to change too.
func TestDocsReadmeQuotesRouteMessages(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*hosted-label:\s*(\S+)\s*$`).FindSubmatch(readme)
	if m == nil {
		t.Fatal("README.md has no `hosted-label:` line in its routing example")
	}
	hosted := string(m[1])

	const now = "1000000"
	cases := []struct{ name, vars string }{
		{"no heartbeat", `{}`},
		// A pool down for 42 hours: 151200 s before now.
		{"stale heartbeat", `{"SHUNTMAN_HB_EXAMPLEMACBO":"848800 4 0 arm64"}`},
		{"heartbeat from the future", `{"SHUNTMAN_HB_EXAMPLEMACBO":"1000100 4 0 arm64"}`},
		{"asleep", `{"SHUNTMAN_HB_EXAMPLEMACBO":"0 4 0 arm64"}`},
	}
	// Three cases, three lines: a value route.sh ignores would read as "no
	// heartbeat" and quote the notice three times.
	seen := map[string]string{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lines := routeAnnotations(t, hosted, now, c.vars)
			if len(lines) != 1 {
				t.Fatalf("route.sh printed %d annotations, want 1: %q", len(lines), lines)
			}
			if prev, ok := seen[lines[0]]; ok {
				t.Fatalf("the %s case prints the same line as the %s case: %s", c.name, prev, lines[0])
			}
			seen[lines[0]] = c.name
			if !strings.Contains(string(readme), lines[0]) {
				t.Errorf("README.md does not contain the line route.sh prints:\n%s", lines[0])
			}
		})
	}
}

// docs/routing.md lists every annotation as a template. Each must be what
// route.sh prints, with <a> the architecture and a space, or nothing.
func TestDocsRoutingQuotesEveryAnnotation(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("docs", "routing.md"))
	if err != nil {
		t.Fatal(err)
	}
	templates := regexp.MustCompile(`(?m)^::(?:notice|warning) .*<a>.*$`).FindAllString(string(b), -1)
	const now, stale, future = "1000000", `{"SHUNTMAN_HB_EXAMPLEMACBO":"848800 4 0 arm64"}`, `{"SHUNTMAN_HB_EXAMPLEMACBO":"1000100 4 0 arm64"}`
	for _, arch := range []string{"", "arm64"} {
		a, local := "", "alpha-local"
		if arch != "" {
			a, local = arch+" ", local+"-"+arch
		}
		var got, want []string
		for _, c := range []struct{ fallback, vars string }{
			{"hosted", `{}`}, {"hosted", stale}, {"hosted", future}, {"hosted", `{"SHUNTMAN_HB_EXAMPLEMACBO":"0 4 0 arm64"}`}, {"wait", `{}`}, {"skip", `{}`},
		} {
			got = append(got, routeAnnotations(t, "ubuntu-24.04", now, c.vars, "ARCH="+arch, "FALLBACK="+c.fallback)...)
		}
		for _, l := range templates {
			label := "ubuntu-24.04"
			if strings.Contains(l, "jobs wait") {
				label = local
			}
			want = append(want, strings.NewReplacer("<a>", a, "<label>", label).Replace(l))
		}
		if !slices.Equal(got, want) {
			t.Errorf("arch %q: route.sh prints\n%s\ndocs/routing.md lists\n%s", arch, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// routeAnnotations runs route/route.sh for one case, with env beside the
// usual inputs, and returns the ::notice and ::warning lines of its standard
// output.
func routeAnnotations(t *testing.T, hostedLabel, now, varsJSON string, env ...string) []string {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("route", "route.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// Read the script so that go test's result cache sees it: it is otherwise
	// only executed, and an edit to it would replay a stale pass.
	if _, err := os.ReadFile(script); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	out := filepath.Join(work, "github_output")
	if err := os.WriteFile(out, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", script)
	cmd.Dir = work
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + work,
		"ROUTE_TEST_NOW=" + now,
		"IDENTITY=alpha",
		"HOSTED_LABEL=" + hostedLabel,
		"HOSTED_SHARDS=4",
		"MODE=auto",
		"VARS_JSON=" + varsJSON,
		"GITHUB_OUTPUT=" + out,
	}
	cmd.Env = append(cmd.Env, env...)
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("route.sh: %v", err)
	}
	var lines []string
	for _, l := range strings.Split(string(stdout), "\n") {
		if strings.HasPrefix(l, "::notice ") || strings.HasPrefix(l, "::warning ") {
			lines = append(lines, l)
		}
	}
	return lines
}
