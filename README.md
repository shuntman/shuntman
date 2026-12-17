# shuntman skill

shuntman turns the Macs and Linux machines you already own into self-hosted GitHub Actions runners
for the private repositories on your personal GitHub account; Windows PCs join through WSL2. Each
job runs in a throwaway Docker container, no token goes into the repository, and when none of your
machines is awake a fallback you choose sends the jobs to GitHub-hosted runners, makes them wait or
skips them. The project lives at [shuntman/shuntman](https://github.com/shuntman/shuntman).

This plugin holds one Agent Skill,
[`skills/shuntman/SKILL.md`](skills/shuntman/SKILL.md). It has your agent check that the
repository and the machine fit, write the marker and the `route` job, run the installer with your
consent on macOS, and check that a job runs on the machine. It asks before every commit and push to
your repository.

## It needs the shuntman pool

The skill drives `gh`, Docker and the shuntman pool. The pool is installed by the project's
`install.sh`, which the skill runs on macOS once you agree; on Linux and WSL2 it needs `sudo`, so
you run it yourself:

```sh
gh repo clone shuntman/shuntman && cd shuntman
git checkout "$(gh release view --json tagName --jq .tagName)"
./install.sh
```

The [Quick start](https://github.com/shuntman/shuntman#quick-start) has every step and its
requirements: `gh` 2.68 or newer, and Docker (Docker Desktop on a Mac with Apple silicon, Docker
Engine 28 or newer on Ubuntu 24.04).

## Privacy

The skill is a set of instructions and holds no code, hooks or MCP servers. The shuntman pool runs
on your machines and has no service of its own in the middle: it talks to GitHub as your `gh`
login, to register runners, write its heartbeat variables into the repositories you mark and
download the GitHub Actions runner release, and Docker pulls the images your jobs use. It never
passes your token to a job and sends no telemetry.

## License

[MIT](LICENSE)
