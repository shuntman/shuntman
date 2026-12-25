package shuntman

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The release job does not restore a build cache that a pull request could
// have written.
func TestReleaseWorkflowRestoresNoCache(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s+cache:\s*false\s*$`).Match(b) {
		t.Error("release.yml: setup-go must set cache: false")
	}
}

// scripts/real-docker-tests.sh, which CI's docker-linux job runs, fails unless
// every real-Docker test ran and passed: go test's own status, a FAIL line
// beside a PASS line, a SKIP line (an image not pulled, a tree not built) and a
// run with no PASS line each fail it. Mutations: drop pipefail from the script
// and "go test failed" passes; drop SKIP from its pattern and "a skip" passes.
func TestRealDockerGuard(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	for _, c := range []struct {
		name, out string
		code      int
		ok        bool
	}{
		{"all passed", "=== RUN   TestRealA\n--- PASS: TestRealA (1.00s)\nok\n", 0, true},
		{"a failure beside a pass", "--- PASS: TestRealA (1.00s)\n--- FAIL: TestRealB (1.00s)\n", 0, false},
		{"go test failed", "--- PASS: TestRealA (1.00s)\n", 1, false},
		{"a skip", "--- PASS: TestRealA (1.00s)\n    --- SKIP: TestRealA/outbound (0.00s)\n", 0, false},
		{"nothing ran", "ok  \texample\t0.01s [no tests to run]\n", 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "go"), "#!/bin/sh\necho \"$*\" > \"$FAKE_ARGS\"\nprintf '%s' \"$FAKE_OUT\"\nexit \"$FAKE_CODE\"\n", 0o755)
			args := filepath.Join(dir, "args")
			cmd := exec.Command(bash, "scripts/real-docker-tests.sh", filepath.Join(dir, "docker-tests.log"))
			cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "FAKE_OUT=" + c.out, "FAKE_ARGS=" + args, fmt.Sprintf("FAKE_CODE=%d", c.code)}
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.ok {
				t.Fatalf("guard exit %v, want ok=%v:\n%s", err, c.ok, out)
			}
			if b, _ := os.ReadFile(args); !strings.Contains(string(b), "test -tags docker -count=1") {
				t.Errorf("the script ran go %q, want go test -tags docker -count=1", b)
			}
		})
	}
}

// The wheels are built from this tag's archives alone, each verified as
// install.sh verifies it. The step runs here as release.yml has it, with gh
// and python3 faked. Mutation: dropping the verification builds a wheel from
// an archive the release did not attest.
func TestWheelsComeFromAttestedArchives(t *testing.T) {
	b, err := os.ReadFile(".github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?ms)- name: The wheels, .*?run: \|\n(.*?)^      - uses`).FindSubmatch(b)
	if m == nil {
		t.Fatal("release.yml has no step that builds the wheels")
	}
	const gh = `#!/bin/sh
echo "gh $*" >> "$RUNNER_TEMP/log"
case "$1 $2" in
"release download") mkdir "$RUNNER_TEMP/dist" && touch "$RUNNER_TEMP/dist/shuntman_1.2.3_linux_amd64.tar.gz" "$RUNNER_TEMP/dist/shuntman_1.2.3_linux_arm64.tar.gz" ;;
"attestation verify") case "$3" in *"$FAKE_UNATTESTED"*) exit 1 ;; esac ;;
esac
`
	for _, c := range []struct {
		unattested string
		ok         bool
	}{{"none", true}, {"amd64", false}, {"arm64", false}} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "bin", "gh"), gh, 0o755)
		write(t, filepath.Join(dir, "bin", "python3"), "#!/bin/sh\necho \"python3 $*\" >> \"$RUNNER_TEMP/log\"\n", 0o755)
		cmd := exec.Command("bash", "-e", "-c", string(m[1]))
		cmd.Env = []string{"PATH=" + filepath.Join(dir, "bin") + ":/usr/bin:/bin", "RUNNER_TEMP=" + dir, "FAKE_UNATTESTED=" + c.unattested,
			"GITHUB_REF_NAME=v1.2.3", "GITHUB_REF=refs/tags/v1.2.3", "GITHUB_REPOSITORY=shuntman/shuntman"}
		out, err := cmd.CombinedOutput()
		log, _ := os.ReadFile(filepath.Join(dir, "log"))
		built := strings.Contains(string(log), "python3 -I scripts/wheel.py")
		if (err == nil) != c.ok || built != c.ok {
			t.Errorf("unattested %s: %v, wheels built %v, want %v\n%s%s", c.unattested, err, built, c.ok, out, log)
		}
		if !strings.Contains(string(log), "--pattern shuntman_1.2.3_*.tar.gz") {
			t.Errorf("the archives are not this tag's alone:\n%s", log)
		}
		for l := range strings.Lines(string(log)) {
			if strings.HasPrefix(l, "gh attestation verify ") && !strings.HasSuffix(l, " --repo shuntman/shuntman --signer-workflow shuntman/shuntman/.github/workflows/release.yml --source-ref refs/tags/v1.2.3 --deny-self-hosted-runners\n") {
				t.Errorf("not verified as install.sh does: %s", l)
			}
		}
	}
}

// A platform's archive missing from the release stops the job: without this
// the other wheels are published and nothing says that one is not. Mutation:
// dropping the check builds the rest.
func TestWheelsNeedEveryPlatform(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	dir := t.TempDir()
	args := []string{"-I", "scripts/wheel.py", filepath.Join(dir, "wheels")}
	for _, p := range []string{"darwin_amd64", "linux_amd64", "linux_arm64"} {
		args = append(args, filepath.Join(dir, "shuntman_1.2.3_"+p+".tar.gz"))
	}
	out, err := exec.Command(python, args...).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "no archive for darwin_arm64") {
		t.Fatalf("%v\n%s", err, out)
	}
}

// The binary holds other modules' code, whose licences ask that their text
// goes with it. The file is what scripts/licenses.py finds in the build, and
// both the archives and the wheels carry it. Mutations: a linked module left
// out of the file; the file left out of .goreleaser.yaml or of wheel.py; a
// kind of license left out of the wheels' expression.
func TestDocsThirdPartyLicenses(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	const name = "THIRD_PARTY_LICENSES.md"
	cmd := exec.Command(python, "-I", "scripts/licenses.py")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	want, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr.String())
	}
	if got, err := os.ReadFile(name); err != nil || string(got) != string(want) {
		t.Errorf("%s is not what the build links (%v): run python3 -I scripts/licenses.py > %s", name, err, name)
	}
	for file, line := range map[string]string{
		".goreleaser.yaml": "\n    files:\n      - LICENSE\n      - " + name + "\n",
		"scripts/wheel.py": "\nLICENSES = [\"LICENSE\", \"" + name + "\"]\n",
	} {
		if b, err := os.ReadFile(file); err != nil || !strings.Contains(string(b), line) {
			t.Errorf("%s does not carry %s (%v)", file, name, err)
		}
	}
	wheel, err := os.ReadFile("scripts/wheel.py")
	if err != nil {
		t.Fatal(err)
	}
	expression := regexp.MustCompile(`License-Expression: ([^\\]+)`).FindStringSubmatch(string(wheel))
	rows := regexp.MustCompile(`(?m)^\| \S.* \| (.+) \|$`).FindAllStringSubmatch(string(want), -1)
	if expression == nil || len(rows) < 3 {
		t.Fatalf("expression %q, %d rows", expression, len(rows))
	}
	for _, row := range rows[1:] { // below the header
		for _, kind := range strings.Split(row[1], " and ") {
			if !slices.Contains(strings.Split(expression[1], " AND "), kind) {
				t.Fatalf("the wheels' license expression %q lacks %s", expression[1], kind)
			}
		}
	}
}

// The licenses are looked up for the systems .goreleaser.yaml builds, and
// nothing is read from the Go that runs the script: a new Go must not turn
// every pull request red. Mutations: a list of systems in the script; Go's
// license from GOROOT.
func TestLicensesFollowTheReleaseTargets(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	dir := t.TempDir()
	for _, name := range []string{"scripts/licenses.py", "third_party/GO_LICENSE", ".goreleaser.yaml"} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, name), strings.Replace(string(b), "      - darwin\n", "      - darwin\n      - plan9\n", 1), 0o644)
	}
	write(t, filepath.Join(dir, "bin", "go"), "#!/bin/sh\n[ \"$1\" = list ] && echo \"$GOOS/$GOARCH\" >> \"$LOG\"\n", 0o755)
	cmd := exec.Command(python, "-I", filepath.Join(dir, "scripts", "licenses.py"))
	cmd.Env = []string{"PATH=" + filepath.Join(dir, "bin") + ":/usr/bin:/bin", "LOG=" + filepath.Join(dir, "log")}
	out, err := cmd.CombinedOutput()
	log, _ := os.ReadFile(filepath.Join(dir, "log"))
	if want := "darwin/arm64\ndarwin/amd64\nplan9/arm64\nplan9/amd64\nlinux/arm64\nlinux/amd64\n"; err != nil || string(log) != want {
		t.Fatalf("%v, looked at:\n%swant:\n%s%s", err, log, want, out)
	}
}
