# One self-hosted runner for several repositories of a personal account

GitHub has no runner for a whole personal account. A self-hosted runner belongs to
[one repository, an organization or an enterprise](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/add-runners).
Your account's settings have no page for it, even though answers on the web sometimes send you there.
There are three ways around that.

| | Good when | The price |
|---|---|---|
| [One runner for each repository](#one-runner-for-each-repository) | You have two or three repositories | Every one is set up and looked after by itself, and they do not know of each other |
| [An organization](#an-organization) | You do not mind moving the repositories | They leave your personal account |
| [A pool that registers for each repository](#a-pool) | You want to keep the repositories where they are | One more program on your machine, and Docker |

Keep all three to private repositories. In a public one, a stranger's pull request could run code on
your machine.

## One runner for each repository

One machine can hold several runners, each in a folder of its own. In each repository, open Settings,
Actions, Runners, New self-hosted runner. Follow the commands there, with another folder and another
runner name each time. For the repository `alpha`, start with this and go on with what GitHub shows:

```sh
mkdir ~/runner-alpha && cd ~/runner-alpha
```

For `beta` it is `~/runner-beta`, and so on.

`./svc.sh install` and `./svc.sh start` in each folder make it a service on a Mac. On Linux it is
`sudo ./svc.sh install` and `sudo ./svc.sh start`.

- Every runner takes one job at a time, whatever the others do. Four of them can start four builds at
  once on a machine that has memory for two.
- The jobs run as your user and share your home folder, with its caches and its files.
- A new repository means one more folder.

## An organization

An organization can have [runners that several of its repositories use](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/add-runners).
Create one, transfer the repositories to it, and add the runner in the organization's settings. Every
organization has [a default runner group](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/manage-access),
which private repositories can use.

The repositories then have a new address and the organization's plan and settings. Look first at what
depends on the old owner: secrets, access of other people, deployments, package names.

## A pool

[shuntman](../README.md) is a pool for this case: private repositories of one personal account, on
machines that you own. It uses the `gh` login of the machine, finds the repositories that asked for it,
and registers for each of them.

A repository asks with one file on its default branch, `.github/shuntman.json`:

```json
{ "dockerfile": "ci/Dockerfile", "inputs": ["ci"] }
```

The file names the image in which the jobs run. Within ten minutes the pool serves the repository, and
nothing has to be done on the machine for the next one.

- **One limit for all.** The machine has a number of [slots](../README.md#slots), and all
  repositories share them. A job without a free slot waits.
- **A container for each job,** removed when it ends. The job does not run as your user and does not
  see your files. [SECURITY.md](../SECURITY.md) says what it can still reach.
- **Several machines** can serve the same repositories.
- **When no machine is awake,** the jobs can go to GitHub's runners:
  [how that works](fallback-to-github-hosted-runners.md).

It is not for organizations or public repositories, and it runs Linux jobs only, also on a Mac. The
list of limits is in the README under [What does not work](../README.md#what-does-not-work), and the
[Quick Start](../README.md#quick-start) has the steps.
