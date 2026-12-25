# Fall back to GitHub-hosted runners when your self-hosted runner is offline

GitHub Actions has no setting for this. While your machine is off, a job for its label waits in the
queue, and after 24 hours it
[fails](https://docs.github.com/en/actions/reference/runners/self-hosted-runners). To fall back, the
workflow has to find out whether the machine is there before it places the jobs. A short first job can
look and hand the right label to the others. That works with any runner, and this page shows it.

With shuntman's own pool, `runs-on` can also read the machines' heartbeats itself, without that job and
with fewer guarantees: [Run with no hosted job](routing.md#run-with-no-hosted-job).

## What does not work

`runs-on: [self-hosted, ubuntu-24.04]` does not mean "one or the other". A runner has to have
[all the labels in the list](https://docs.github.com/en/actions/how-tos/write-workflows/choose-where-workflows-run/choose-the-runner-for-a-job),
so with GitHub's own label in it the job usually waits for a runner that does not exist. People have
asked for a fallback [since 2022](https://github.com/orgs/community/discussions/20019).

`timeout-minutes` does not help either. It counts from the start of a job, and this one has not started.

## The pattern

```yaml
jobs:
  route:
    runs-on: ubuntu-slim        # always at GitHub, takes seconds
    outputs:
      label: ${{ steps.route.outputs.label }}
    steps:
      - id: route
        run: echo "label=..." >> "$GITHUB_OUTPUT"      # your check goes here
  test:
    needs: route
    runs-on: ${{ needs.route.outputs.label }}
    steps:
      - run: echo "on $RUNNER_NAME"
```

The check can work in two ways:

| | Ask GitHub | Read a sign of life |
|---|---|---|
| How | The job lists the repository's runners through [the REST API](https://docs.github.com/en/rest/actions/self-hosted-runners) and looks for one that is `online` | The machine writes the time into a repository variable every few minutes, and the job compares it with the clock |
| Secret in the repository | Yes. The call needs admin access to the repository, which the workflow's own `GITHUB_TOKEN` [cannot be given](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#permissions) | No. The job reads `vars`. Only the machine needs the right to write the variable |
| When the machine loses power | GitHub has to notice first | The sign gets too old. You choose the limit |

Either way, a machine can vanish just after the check. Jobs already sent to its label then wait for it:
cancel the run and start it again.

## With the `route` action, for any runner

This repository has the second way ready to use, and it works with a plain self-hosted runner. You do
not need shuntman's pool for it.

On the machine, run [`route/heartbeat.sh`](../route/heartbeat.sh) every two minutes, from launchd or
cron. The header of the script has an example of both, and says which token it needs:

```sh
route/heartbeat.sh --repo OWNER/NAME --machine MYMAC --slots 2 --arch arm64 --check 'pgrep -f "[R]unner.Listener" >/dev/null'
```

If the command after `--check` fails, nothing is written. Here that is the case when no runner of
GitHub's is running on the machine. Keep the brackets: without them, `pgrep` on Linux finds the
heartbeat's own command line and always succeeds. With several runners on one machine, put the folder of
this one into the pattern, such as `"[r]unner-alpha/bin/Runner.Listener"`.

The workflow:

```yaml
jobs:
  route:
    runs-on: ubuntu-slim
    outputs:
      label: ${{ steps.route.outputs.label }}
      skip: ${{ steps.route.outputs.skip }}
    steps:
      - id: route
        uses: shuntman/shuntman/route@<40-hex sha>
        with:
          vars-json: ${{ toJSON(vars) }}
          identity: alpha
          local-label: my-mac
          hosted-label: ubuntu-24.04-arm
          hosted-shards: 1
  test:
    needs: route
    if: needs.route.outputs.skip != 'true'
    runs-on: ${{ needs.route.outputs.label }}
    steps:
      - run: echo "on $RUNNER_NAME"
```

- `identity` is the repository's name in small letters, with every run of other characters than
  `a-z` and `0-9` turned into one `-`, and none at the ends: `My_Repo.js` becomes `my-repo-js`. `local-label` is the label of your runner.
- `hosted-label` is GitHub's. `ubuntu-24.04-arm` matches an Apple silicon Mac, `ubuntu-24.04` a PC.
- `<40-hex sha>` is the commit of the latest release. [How to look it up](routing.md#routing).

A sign of life counts for five minutes. After that, new runs go to GitHub, and the `route` job says so
in a notice. Private repositories only: the script refuses a public one, because a stranger's pull
request could then run code on your machine.

## With shuntman's pool

The pool writes the sign of life itself, for every repository it serves, with the `gh` login of the
machine. A Mac that goes to sleep takes it back at once, so the next run does not wait for five minutes
to pass. Each job runs in a container of its own. The [Quick Start](../README.md#quick-start) has the steps.

## When you do not want GitHub's runners

The input `fallback` of the `route` step decides what happens while no machine is there:

| `fallback` | The jobs |
|---|---|
| `hosted` (the default) | run on GitHub's runners |
| `wait` | wait for a machine of yours, 24 hours at most |
| `skip` | are skipped, if they have the `if:` line of the workflow above and the `route` job passes `skip` on, as it does there. If either is missing, they run on GitHub's runners |

`mode: hosted` sends everything to GitHub, for instance while you repair the machine.

## What this does not do

- **It does not overflow.** While a machine is there but busy, further jobs wait for it.
- **The two sides differ.** GitHub's image has many tools installed that your machine may not have. Run
  the workflow once with `mode: hosted`, so that you see it pass there before you need it.
- **The `route` job itself runs at GitHub.**

All inputs, outputs and messages: [routing.md](routing.md).
