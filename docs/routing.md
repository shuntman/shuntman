# Routing

The reference for the `route` action: the sharded workflow, every input and output, the heartbeat,
and how to route to a runner that is not this pool. The
[README](../README.md#routing-and-fallback-to-github-hosted-runners) has the minimal workflow and
what a run says when it [falls back](../README.md#what-happens-when-no-machine-is-awake).

Every machine that serves a repository in the container class registers two scale sets.
One carries its own name and `<identity>-local`, shared by all of those machines; the other carries
`<identity>-local-<arch>`, for the jobs tied to its architecture, `arm64` or `amd64` (for the identity `alpha` on an
Apple silicon Mac: `alpha-local` and `alpha-local-arm64`). The docker class registers
`<identity>-docker` instead, and neither `-local` label. The `route` action emits
`<identity>-local` when at least one machine has a fresh heartbeat, and the hosted label you pass
otherwise. With `arch`, it counts only the machines of that architecture and emits
`<identity>-local-<arch>` (see [below](#tie-a-job-to-one-architecture)).

```yaml
jobs:
  route:
    runs-on: ubuntu-slim
    outputs:
      label: ${{ steps.route.outputs.label }}
      shards: ${{ steps.route.outputs.shards }}
      local: ${{ steps.route.outputs.local }}
    steps:
      - id: route
        uses: shuntman/shuntman/route@<40-hex sha>
        with:
          vars-json: ${{ toJSON(vars) }}
          identity: alpha
          hosted-label: ubuntu-24.04-arm
          hosted-shards: 4

  test:
    needs: route
    runs-on: ${{ needs.route.outputs.label }}
    strategy:
      matrix:
        # `shards` is 1 to 4 from the pool, and `hosted-shards` when it falls back:
        # this map has entries up to 4, so keep `hosted-shards` at 4 or less
        # (or extend the map) or the matrix is null exactly on fallback.
        shard: ${{ fromJSON('{"1":[1],"2":[1,2],"3":[1,2,3],"4":[1,2,3,4]}')[needs.route.outputs.shards] }}
    steps:
      - run: echo "shard ${{ matrix.shard }} of ${{ needs.route.outputs.shards }}"
```

`ubuntu-24.04-arm` runs the same architecture as an Apple silicon Mac, so where every machine of the
repository is one, a job runs on the same instructions whether it lands on a Mac or falls back, and
it costs less than the x64 label. It was available to a private repository of a personal account on
2026-10-28. Where your account has no arm runners, or every machine is an Intel Mac or an amd64
Linux or WSL2 machine, pass `hosted-label: ubuntu-24.04` instead; the Linux installer prints the
label that matches the machine. Where machines of both architectures serve the repository, a step
without `arch` can land on either: a job that needs one architecture takes its label from a step
with `arch` and that architecture's hosted label (see
[Tie a job to one architecture](#tie-a-job-to-one-architecture)).

Pin the action by its full commit SHA; Renovate's `github-actions` manager keeps it current. Take the
SHA of the latest release:

```sh
gh api "repos/shuntman/shuntman/commits/$(gh release view --repo shuntman/shuntman --json tagName --jq .tagName)" --jq .sha
```

| Input | Meaning |
|---|---|
| `vars-json` | `${{ toJSON(vars) }}`, the repository variables, which carry the heartbeats |
| `identity` | the repository identity, which is also the label prefix: 1 to 40 of `[a-z0-9-]` |
| `hosted-label` | the label to use when no machine is fresh: 1 to 64 of `[a-z0-9.-]` |
| `hosted-shards` | the shard count to use when no machine is fresh: 1 to 99 |
| `arch` | empty (default) counts every machine; `arm64` or `amd64` counts only the machines of that architecture. Anything else, GitHub's `ARM64` and `X64` included, fails the step |
| `local-label` | the label to use when a machine is fresh, 1 to 64 of `[a-z0-9.-]`; default `<identity>-local`, or `<identity>-local-<arch>` with `arch` (see [below](#use-the-routing-with-another-runner)) |
| `mode` | `auto` (default), or `hosted` to force the hosted label |
| `fallback` | what `auto` does when no machine is fresh: `hosted` (default) emits the hosted label; `wait` emits the local label with `shards` 1, so the jobs wait for a machine; `skip` emits the hosted label and `skip: true`. Each says so in a notice |

| Output | Meaning |
|---|---|
| `label` | use it directly in `runs-on`, without `fromJSON` |
| `shards` | how many parallel shards to run: the sum of the fresh machines' slots, at most 4, or `hosted-shards` (1 to 99) when no machine is fresh |
| `local` | `true` when the local label was emitted (a fresh machine, or `fallback: wait`), `false` otherwise |
| `skip` | `true` only when no machine is fresh and `fallback` is `skip`; gate the jobs on it with `if:` |

`mode` forces a route whatever the heartbeats say; `fallback` applies only in `auto`, and only when
no machine is fresh.

A heartbeat is the variable `SHUNTMAN_HB_<MACHINE>` with the value
`"<unix epoch> <slots> <free> <arch>"`, for example `"1796916768 3 2 arm64"`: `<slots>` is 1 to 8,
`<free>` (0 to 8) is the slots that machine would fill now, and `<arch>` is `arm64` or `amd64`. The
routing counts the slots alone. It is fresh when it is at most 300 seconds old and at most 30 seconds
in the future. Epoch `0` is a heartbeat the machine withdrew, asleep or stopped. Keys and values that do not match that shape are ignored.

When it falls back, `route` says so in an annotation. With `arch`, `<a>` below is the architecture
and a space, and the newest heartbeat is the newest of that architecture; without it, `<a>` is
empty:

```
::notice title=shuntman::no <a>heartbeat found; running on <label>
::warning title=shuntman::no fresh <a>heartbeat (the newest, SHUNTMAN_HB_EXAMPLEMACBO, is 1d 18h old); running on <label>
::warning title=shuntman::no fresh <a>heartbeat (the newest, SHUNTMAN_HB_EXAMPLEMACBO, is in the future); running on <label>
::warning title=shuntman::no fresh <a>heartbeat (the newest, SHUNTMAN_HB_EXAMPLEMACBO, is asleep or stopped); running on <label>
::notice title=shuntman::no fresh <a>machine; jobs wait for one on <label>
::notice title=shuntman::no fresh <a>machine; skip is true
```

## Tie a job to one architecture

A job whose label comes from a step without `arch` runs on any fresh machine, of either
architecture. A job that needs one takes its label from a step with `arch`, and falls back to that
step's own `hosted-label` when no machine of that architecture is fresh. A workflow with both kinds
runs the action twice in its `route` job, with no extra job:

```yaml
  route:
    runs-on: ubuntu-slim
    outputs:
      any: ${{ steps.any.outputs.label }}
      arm64: ${{ steps.arm64.outputs.label }}
    steps:
      - id: any
        uses: shuntman/shuntman/route@<40-hex sha>
        with: { vars-json: "${{ toJSON(vars) }}", identity: alpha, hosted-label: ubuntu-24.04-arm, hosted-shards: 1 }
      - id: arm64
        uses: shuntman/shuntman/route@<40-hex sha>
        with: { vars-json: "${{ toJSON(vars) }}", identity: alpha, arch: arm64, hosted-label: ubuntu-24.04-arm, hosted-shards: 1 }
```

A tied job then has `runs-on: ${{ needs.route.outputs.arm64 }}`, and an untied one
`runs-on: ${{ needs.route.outputs.any }}`.

## Run with no hosted job

The `route` job is hosted. It costs a minute per run, and when GitHub refuses the account's hosted jobs
over billing it cannot start, so the jobs behind it never run. A workflow can do without it in two ways.

**Name the machines' label.** The jobs run on your machines or wait for one:

```yaml
jobs:
  test:
    runs-on: ${{ vars.CI_RUNS_ON || 'alpha-local' }}
```

`runs-on: alpha-local` alone does the same; the variable is there to move the jobs without a commit.
`gh variable set CI_RUNS_ON --body ubuntu-24.04-arm` sends them to hosted runners, and
`gh variable delete CI_RUNS_ON` brings them back. A job that is already queued keeps its label: cancel
the run and re-run it.

**Let `runs-on` read the heartbeats.** The jobs go to hosted runners once every machine named
there has withdrawn its heartbeat. A machine does so when its pool stops, when Docker is down there or the
project is unhealthy on it, and, on a Mac only, before it sleeps. A Linux or WSL2 machine that sleeps
withdraws nothing. Its old heartbeat stays, and while no other machine is awake the jobs wait, so this form
suits Macs, and machines that do not sleep. Name each machine's variable, as `gh variable list` shows it:

```yaml
jobs:
  test:
    runs-on: ${{ (startsWith(vars.SHUNTMAN_HB_EXAMPLEMACBO, '1') || startsWith(vars.SHUNTMAN_HB_EXAMPLEPC, '1')) && 'alpha-local' || 'ubuntu-24.04-arm' }}
```

A heartbeat starts with the Unix time, so with `1` until 2033, and with `0` once the machine withdrew
it. A pool older than 1.1.0 withdraws nothing.

| | `route` | the label | the heartbeats in `runs-on` |
|---|---|---|---|
| Hosted jobs per run | one, then none while a machine is fresh | none | none while a machine is awake |
| One machine asleep or gone, another awake | the other takes the jobs | the same | the same |
| Every machine withdrew its heartbeat: a Mac asleep, a pool stopped, Docker down | `fallback` decides | the jobs wait | hosted |
| No machine is awake, and one or more went silent: Linux or WSL2 asleep, power or network lost, a pool killed | `fallback` decides, once the newest heartbeat is 5 minutes old | the jobs wait | the jobs wait: an expression has no clock |
| Shards from the free machines, and a notice that says why | yes | no | no |

A waiting job fails after 24 hours in the queue. None of the three makes the pool ask GitHub for more.
A job tied to an architecture uses `alpha-local-arm64` or `alpha-local-amd64` the same way, with only
the machines of that architecture in the condition.

What is known about a billing block: GitHub's documentation says that
[usage is blocked](https://docs.github.com/en/billing/concepts/product-billing/github-actions) once the
included amount is used up without a valid payment method, that a
[budget](https://docs.github.com/en/billing/concepts/budgets-and-alerts) can stop usage too, and that
self-hosted runners are free. It does not say in so many words that they keep running. In
December 2026 one owner of a personal account
[reported](https://github.com/FelipeMalacarne/gielinor/pull/66) a self-hosted job that finished while hosted
jobs were still refused, and another
[moved a refused repository](https://github.com/PersiaF04/slop-factory/pull/65) to a self-hosted runner,
where its jobs ran. In early 2025, some free organizations
were [refused self-hosted jobs too](https://github.com/orgs/community/discussions/151956), which GitHub's
support called a fault. This pool has not been run during a block. During one, the hosted side of the
second form is refused as well: once every machine has withdrawn its heartbeat, those jobs fail
instead of waiting.

## Use the routing with another runner

The `route` action does not care what serves the local label. For a runner that is not this pool
(deckhand, runscaler, mac-runner, a plain self-hosted runner), pass the label it registers with as
`local-label`, and publish the heartbeat with [`route/heartbeat.sh`](../route/heartbeat.sh):

```yaml
        with:
          vars-json: ${{ toJSON(vars) }}
          identity: alpha
          local-label: my-mac
          hosted-label: ubuntu-24.04-arm
          hosted-shards: 4
```

```sh
route/heartbeat.sh --repo OWNER/NAME --machine MYMAC --slots 2 --arch arm64 --check 'docker info >/dev/null'
```

It sets `SHUNTMAN_HB_<MACHINE>` to `"<unix epoch> <slots> 0 <arch>"`; run it every two minutes, from
launchd or cron. `--arch` is required, so that a step with `arch` (and an explicit `local-label`, which
is used as given) counts the machine only for its architecture. If `--check` fails, nothing is
written and the routing falls back. The script's header has the launchd and cron examples and the
token it needs ([SECURITY.md](../SECURITY.md#the-routing-and-the-heartbeat-variables)).
