# Contributing

## Tests

- Building from source needs Go 1.27.3 or newer, the `go` line of `go.mod`; CI and the release use
  the current stable Go. `go build ./cmd/shuntman` builds the binary. The installer never uses it: it
  installs a published release.
- Run `go test -race ./...` before every change. CI runs the same command, except on a change to
  `*.md` files and `docs/img` alone: then it runs only the tests that read the docs, and skips
  `docker-linux` and e2e. Name a test that reads a document `TestDocs…`, so that it runs there.
- After a change to the modules, run `python3 -I scripts/licenses.py > THIRD_PARTY_LICENSES.md`. A test
  fails while the file lacks the license of a module that the binary links.
- CI also runs `gofmt -l .`, `go vet`, `staticcheck`, `govulncheck`, `actionlint` and `shellcheck`
  on every script. Run them locally with the same versions the workflow installs.
- A test ships with the mutation that reddens it. If you add an assertion, break the code under
  test once and watch it fail.
- Tests use a fake GitHub server and a fake Docker; none touches the network.
- `go test -tags docker ./...` adds the smoke tests against the real Docker daemon. They need Docker
  running and network access: they download the actions/runner release and build the runner image.
  CI's `docker-linux` job runs them on Linux (`scripts/real-docker-tests.sh`), and fails if any of
  them skips; run them on macOS before a change to the runner mount, the entrypoint or the container
  spec.

## AI-assisted contributions

You may use coding assistants. In the pull request, say which parts a tool wrote. Run
`go test -race ./...` and the other checks above that your change touches, read every changed line,
and be ready to explain any of them. Pull requests that cannot answer a reviewer's question about
their own code are closed. Issues and comments must be written or checked by you; do not paste
unreviewed model output. Open tasks are in the
[issue list](https://github.com/shuntman/shuntman/issues).

## Public repository hygiene

This repository is public and serves private ones. Keep every fixture, comment, document and
commit message free of private repository names, machine names and owner handles. Use neutral
names: `alpha`, `beta`, `examplemac`, `Example-MacBook`. The `deny-list` CI job
(`scripts/deny-list.sh`) checks the tree, the file names, each pushed commit's message, author and committer, and every annotated tag's
name, tagger and message against a list that lives in an Actions secret.

## Workflows

- Every `runs-on` is a literal GitHub-hosted label. `hygiene_test.go` enforces it.
- Pin every action by its full commit SHA and note the version in a trailing comment.

## The plugin directory's branch

Anthropic's plugin directory reads neither the tag nor `main`: it follows the `directory` branch,
which holds a skill-only plugin (`.claude-plugin/plugin.json`, `.claude-plugin/icon.png`,
`skills/shuntman/SKILL.md`, `README.md`, `LICENSE`), because the directory takes only Markdown,
text, JSON, YAML and images from an organization that is not Verified. The branch keeps its own
wording, to pass the directory's policy check: no install commands, and nothing that tells
the agent to run the installer or to follow instructions from a web page. So once a
release is published, do not copy the skill from its tag. Carry over by hand what changed in it,
in the branch's wording, and set the branch's `version` to the new one, since a directory install
is offered an update only when it changes:

```sh
git switch directory
git diff vA.B.C vX.Y.Z -- skills/shuntman LICENSE  # A.B.C: the version the branch holds
# set "version": "X.Y.Z" in .claude-plugin/plugin.json
claude plugin validate --profile directory --strict .
git commit -am "chore: skill-only plugin for the Anthropic directory, from vX.Y.Z"
git push origin directory
git switch main
```

The directory scans the new commit within about 6 hours, or at once with **Check for new
commits** on the plugin's page; if a passing version does not go live by itself, select
**Publish** there.
