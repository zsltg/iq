# Contributing

Thank you for your interest in `iq`. This page tells you how to get a change
merged. The full developer guide (every gate and its settings, CI, releasing,
the architecture) is [DEVELOPMENT.md](DEVELOPMENT.md).

- A bug or a driver request: open an issue with the matching
  [issue form](https://github.com/zsltg/iq/issues/new/choose).
- A security problem: do not open an issue. Report it privately, see
  [SECURITY.md](SECURITY.md).

## Before you start

- Go 1.27.5 or newer (matches `go.mod`).
- Docker, for the integration tests. `go test -short ./...` needs no Docker.
- [gofumpt](https://github.com/mvdan/gofumpt),
  [goimports](https://pkg.go.dev/golang.org/x/tools/cmd/goimports) and
  [golangci-lint](https://golangci-lint.run) v2.13 or newer on `PATH`.
- [shellcheck](https://www.shellcheck.net), optional. `make check` uses it to lint
  the `run:` blocks of the workflow files when it is on `PATH`.
- [uv](https://docs.astral.sh/uv/), only for the docs site and `make security`.
- Run `make hooks` once in your checkout. The hooks make sure that your commits
  carry the email address that is set in your git config.

## Build and test

```bash
go build -o iq .       # build the binary
go test -short ./...   # fast unit tests, no external services
go test ./...          # full suite, the backends start in containers
make e2e               # black-box tests of the built binary
```

The full suite starts each backend in a throwaway container. HBase is the
exception: its tests run only when `IQ_HBASE_URL` points at the compose cluster
(`docker compose up -d --wait hbase`), and they skip without it. To use a
running server for any other backend, set `IQ_<BACKEND>_URL` (see
`.env.example` and [Test backends](DEVELOPMENT.md#test-backends)).

## Testing

Test policy: a pull request that adds or changes behavior adds or updates the
tests for it in the same pull request. A bug fix adds a test that fails without
the fix. The mutation gate checks that these tests assert the behavior on the
changed lines that tests cover: a mutant that survives on such a line fails the
pull request, unless it is an accepted equivalent in `mutago-baseline.json`. A
changed line that no test covers is outside the gate, so reviewers treat a
behavior change without a test as a finding (see `REVIEW.md`).

## Before you open a pull request

Run the gates locally. CI runs them again, but a pull request that fails them
locally costs review time.

```bash
make check                      # format, vet, build, lint, workflow lint, dead code, short tests
make cover                      # full suite and the coverage floor (needs Docker)
make security                   # vulnerabilities, licenses, secrets, workflow audit, SBOM
make e2e                        # focused black-box run (full make cover includes e2e)
bash scripts/mutation-gate.sh   # mutation gate on the lines you changed
make capabilities               # only when go.mod, go.sum or the capslock pin changed
```

Run full `make cover` or `make e2e` after relevant changes.
With the same tree and backend configuration, a passing full `make cover` needs no separate `make e2e` run.
Follow [the end-to-end prerequisites](DEVELOPMENT.md#end-to-end-validation) and report skipped live flows.

The mutation gate mutates only the lines that your branch changed.
Investigate each survivor. Strengthen tests for real behavior gaps.
Accept only a genuine equivalent with a baseline entry and a written reason.
Gate procedures and settings are in [DEVELOPMENT.md](DEVELOPMENT.md#quality-gates).
To prove on CI that a test kills a mutant, use the manual `mutant-proof`
workflow, see [DEVELOPMENT.md](DEVELOPMENT.md#prove-one-mutant-on-ci).

## Commits

- Trunk-based: `main` always buildable; short-lived branches prefixed
  `feat/`, `fix/`, `chore/`, `test/`, `ci/`, `docs/`; one atomic task per branch.
- Code follows the Coding Conventions in [AGENTS.md](AGENTS.md). `make check`
  enforces formatting (`gofumpt`, `goimports`) and lint (`golangci-lint`), and
  [REVIEW.md](REVIEW.md) lists what reviewers look for.
- Open a pull request against `main`, fill in the template, and give it a
  Conventional Commits title: the pull request is squash-merged, and its title
  becomes the commit message on `main`. Open it as a draft: the reviews run, and
  CI runs the fast checks only. Mark it ready for review when the review rounds
  settle, which starts the full CI. Push review fixes as new commits, do not
  force-push, and push the fixes of one review round together. Answer each review comment, with a fix commit or a reply. The pull
  request merges when the `ci-ok` check passes and every review thread is
  resolved.
- A pull request from a fork: GitHub runs its CI only after a maintainer
  approves the first run of a new contributor. After your first merged pull
  request, CI starts by itself. A fork pull request runs with a read-only token
  and no repository secrets, so the Codecov upload can fail for it without
  failing CI. The maintainer can ask CodeRabbit to review it. Only the
  maintainer merges.
- Developer Certificate of Origin: sign off every commit with `git commit -s`.
  The `Signed-off-by:` line certifies that you may contribute the change under
  the project license, as the [DCO](https://developercertificate.org/) says. The
  email address in it must be the commit's author address. The CI `dco` job
  checks each commit of a pull request (`bash scripts/dco.sh origin/main HEAD`
  runs the same check locally). The check covers only the commits of a pull
  request, so the older commits on `main`, from before this rule, need none. If
  a commit has no sign-off, fix it in one of two ways. When you are the author
  of every such commit, sign off every commit again with
  `git rebase --signoff origin/main` and force-push the branch (the one case
  where a force-push is correct): the rebase signs off with your git identity.
  Or, for each commit that has no sign-off, its author pushes a signed-off empty
  commit with this line:
  `I, <name> <author email>, hereby add my Signed-off-by to this commit: <sha>`.
  The failed `dco` job prints both commands.
  Do not type an email address into a commit message. Every address in it must
  be the commit's author or committer address, or a no-reply address (see
  `scripts/commit-emails.sh`). The `commit-msg` hook and the `dco` job enforce
  this, and `git commit -s` adds the sign-off for you.
  When authorized to commit, agents use the signed-off empty corrective commit by default.
  Agents need explicit authorization for the author-only rebase and force-push
  exception. It does not apply to review fixes or newer `main`.
- [Conventional Commits](https://www.conventionalcommits.org/):
  `<type>(<scope>): <description>`, lowercase imperative.
- If AI contributed to a commit, end its message with a `Co-Authored-By:`
  trailer naming the model and version, for example
  `Co-Authored-By: Claude Fable 5 <noreply@anthropic.com>`.

The maintainer process is in [the workflow policy](.agents/workflow.md).
That process does not grant permission to commit, publish, merge, or release.

## Release notes

The maintainer writes the text of each GitHub release by hand. Do not paste the
GoReleaser commit list. Use this format:

- The first line is the heading `# iq vX.Y.Z`.
- Then come these `##` sections, in this order: Security, Breaking changes,
  Features, Fixes, Drivers, Project. Leave out a section that has no content. A
  patch release uses only the sections that it needs.
- In Security, Breaking changes, Features and Fixes, each bullet starts with a
  bold subject: `- **Subject.** Plain sentences.` An advisory ID follows the
  subject after a comma, for example `**Subject, GO-2026-6278.**`.
- In Drivers and Project, each bullet is plain sentences, with no bold subject.
- Each bullet ends with its pull request numbers, for example `(#262)` or
  `(#258, #264)`.
- Give the new version of a module, for example "moves to v1.48.0", not the old
  one. Give the Go toolchain from the `go` directive in `go.mod`, for example "This
  release is built with Go 1.27.5".
- Wrap the text at about 88 columns.
- The text ends with this line, a `---` rule, and the footer:
  `The full list is in [CHANGELOG.md](https://github.com/zsltg/iq/blob/main/CHANGELOG.md).`
  and `_Generated by [Claude Code](https://claude.ai/code)_`.

The v0.42.1 release is a full example:
`gh release view v0.42.1 --repo zsltg/iq`.

## AI-assisted contributions

`iq` itself is built with AI assistance, so AI-assisted pull requests are
welcome. They meet the same bar as any other change, and three rules apply:

- Disclose it. Every commit that an AI tool helped with ends with the
  `Co-Authored-By:` trailer above. The squash merge keeps the trailers in the
  commit on `main`.
- Run the gates locally before you open the pull request (the list above). The
  mutation gate is diff-scoped by default, and a full package scan is not
  required.
- Own the diff. You can explain every line, why the tests prove it, and why a
  surviving mutant is a real equivalent before it enters the baseline.

A pull request that breaks one of these rules is closed with a pointer to this
section, not reviewed line by line.

## More

- [DEVELOPMENT.md](DEVELOPMENT.md): the developer guide and command catalogue:
  the local stack, the gates, CI, the docs and demo, releasing, the architecture.
- [REVIEW.md](REVIEW.md): what reviewers check.
- [AGENTS.md](AGENTS.md): the coding rules, binding for humans and AI agents.
- [SECURITY.md](SECURITY.md): how to report a vulnerability.
