# Contributing

Thank you for looking at the controller.
It applies machine configuration to Talos nodes with administrative credentials, and a mistake can reboot or misconfigure a production node.
The rules below exist for that reason.

Report a security problem privately, as [SECURITY.md](SECURITY.md) describes, never in an issue.

## 1. Before you start

Read [docs/architecture.md](docs/architecture.md) and the parts of [docs/plan.md](docs/plan.md) that touch your change.
[docs/decisions.md](docs/decisions.md) records why the controller behaves as it does; a change to one of those decisions needs a new entry there first.
For anything larger than a fix, open an issue to agree on the approach before you write code.

## 2. Building and testing

You need Go as pinned in `go.mod`, and Docker for the image and the end-to-end tests.
The Makefile installs its other tools into `bin/tools` at pinned versions.

| Target | Does |
| :--- | :--- |
| `make test` | Unit tests and envtest, with the race detector. |
| `make lint` | golangci-lint with `.golangci.yml`. |
| `make generate manifests` | DeepCopy methods, CRDs and RBAC. Commit the output; CI fails when it differs. |
| `make test-e2e` | A disposable Talos cluster in Docker, `talosctl` and `kubectl` required. See [test/e2e/README.md](test/e2e/README.md). |
| `make test-e2e-standalone` | `oneshot` against one Talos VM without Kubernetes. QEMU required, root not. |

Run `make test` and `make lint` before you open a pull request.
Run `make test-e2e` when you change how the controller talks to Talos or Kubernetes: envtest runs as cluster administrator and fakes Talos, so RBAC, cache scope and Talos behaviour only show there.

Tests use `github.com/stretchr/testify/assert` and `require`, with the expected value before the actual one.
Use `require` when the test cannot go on after a failed check, and `assert` otherwise.

- Test `rollout.Decide` with table-driven unit tests; it needs no fakes.
- Use envtest for CRD validation, reconciliation, conditions, watches and leases.
- Use the fake Talos and Kubernetes clients for timeouts, partial failures, restarts and revision changes during a rollout.
- A bug fix comes with a test that fails without it.

## 3. Safety rules

These hold for every change.
A change that breaks one of them needs a decision in [docs/decisions.md](docs/decisions.md) first.

- Never log, record in status, or emit in an event a machine configuration, a resolved value, or the content of any Secret. Log digests, node names and field paths.
- There is no automatic reboot path. A reboot happens only for a rollout whose digest is approved, under `rebootPolicy: Manual`.
- Never retry a failed apply in another mode.
- Treat a configuration path the classifier does not know as needing a reboot.
- Keep `rollout.Decide` pure: no I/O, no clock, no clients.
- Persist status before executing actions, and keep every action safe to repeat.
- Never force-delete a pod. Drain through the Eviction API only.
- Uncordon only a node the controller cordoned.
- Never reboot the node the controller runs on, or the only control-plane node of the cluster it runs in.
- A Talos upgrade needs the same approval and gates as a reboot. Never upgrade to an older version.

## 4. The contract package

`pkg/machineconfig` is imported by other programs that write configuration, and [docs/contract.md](docs/contract.md) describes it.
A change to its exported API, the on-disk layout, the token grammar or the list of secret-bearing fields is a breaking change: mark it with `!` in the commit subject.
Keep tokenization and resolution on the same list of fields, keep composition deterministic, and never need a real secret to compose.

## 5. Code comments

Comment only what the code cannot say: why a choice was made, a Talos or Kubernetes constraint, a safety reason, or a trap.
Do not restate the code or narrate its steps.
A doc comment says what the thing does in one sentence.
When a change makes a comment stale, fix or delete it.

## 6. Commits and pull requests

Commit subjects follow [Conventional Commits](https://www.conventionalcommits.org/), with an optional scope, such as `fix(rollout): keep the try deadline across restarts`.

| Type | For |
| :--- | :--- |
| `feat` | A new capability for users of the controller or the package. |
| `fix` | A bug fix. |
| `docs` | Documentation only. |
| `test` | Tests only. |
| `refactor` | A change to code that changes no behaviour. |
| `chore` | Build, CI, dependencies and everything else. |

Mark a breaking change with `!` before the colon, such as `feat(api)!: rename spec.rollout.cooldown`.
Pull requests are squash-merged, so the title becomes the subject on `main`, and the subjects decide the release number: `!` bumps the major version, `feat` the minor, anything else the patch.
Choose the type for what the change does to whoever uses the controller, not for how much work it was.

- Write the title in the imperative, naming what the change does, in about 70 characters. Keep one idea per title.
- Write the commit body, when there is one, about why the change is needed. Wrap it at 72 characters.
- Open the pull request body with one to three plain sentences on what changes and why, then `Changes`, `Why` and `Testing` headings. Under `Testing`, list the commands that ran and what they showed.
- Keep a pull request to one change. Split unrelated changes.
- Update `docs/` in the same pull request as the code. Record a behaviour choice in [docs/decisions.md](docs/decisions.md).
- Documentation under `docs/` uses plain US English, one sentence per line, numbered headings and reference-style links.
- Never put a real secret, machine configuration, host name or address of a real installation into a commit, an issue or a pull request.
- A maintainer reviews and merges every pull request. Approval by a code owner is required.

## 7. Licence

By contributing you agree that your contribution is licensed under the [Apache License 2.0](LICENSE), the licence of this project.
