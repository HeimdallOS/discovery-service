<!-- BEGIN GENERATED FROM HeimdallOS/.github/agent-conventions. DO NOT EDIT THIS BLOCK BY HAND. -->
<!-- Edit the sources there and run generate.py apply. -->

# Working on HeimdallOS

HeimdallOS is a community fork of Talos Linux: an immutable operating system that runs Kubernetes and is managed through an API. It keeps the Talos API and machine configuration format compatible, so a change must not break existing clusters, `talosctl` or machine configs.

## Where the code is

| Repository | What it is |
|---|---|
| `heimdall` | The operating system, `talosctl` and the build. Also the issue tracker for the whole organization |
| `discovery-service` | An open service that lets nodes of one cluster find each other |
| `heimdallos.github.io` | The website |
| `.github` | The organization profile and these agent conventions |
| `skills` | Procedures for agents, loaded by Claude Code as skills: design documents, config documents, controllers, integration tests, scenarios, end-to-end runs, documentation, triage, review and the Go code style |

File issues in `HeimdallOS/heimdall`, whichever repository the change lands in.

## Licensing

- Every new source file starts with an Apache-2.0 header:

  ```
  // SPDX-License-Identifier: Apache-2.0
  // Copyright The HeimdallOS Authors.
  ```

- Files that came from Talos keep their MPL-2.0 notice. Do not remove or change it, and do not move MPL code into a new Apache file.
- Never read, copy or paraphrase code under the Business Source License, such as `siderolabs/discovery-service` or `siderolabs/omni`. Work from the public API definitions and client behaviour instead.
- `LICENSING.md` in `heimdall` describes how an MPL file is replaced under Apache-2.0.

## Commits and pull requests

- Sign off every commit with `git commit -s`. The `dco-and-licenses` check verifies it.
- Do not pass `-S`, and do not change git signing settings.
- Write the pull request title as a Conventional Commit subject: `fix(network): ...`, `feat(cli): ...`, `docs: ...`.
- Reference an issue in the body: `Fixes HeimdallOS/heimdall#N` when the pull request completes it, `Part of HeimdallOS/heimdall#N` when it is one step. If no issue fits, file one first, describing the problem the change solves.
- Say in the body that AI was used and whether a person read the code before the pull request was opened. See `AI_POLICY.md`.
- Keep a pull request small and about one thing. Never push to the default branch, never force-push someone else's branch.
- Add a test for any change in behaviour. A change to boot, install or upgrade needs a boot in QEMU, because unit tests cannot show that a node boots.
- When a third-party package needs a fix, send it upstream. Carry a patch here only while upstream reviews it, as a file with a header that says what breaks, where the fix went and when to drop the patch.

## Writing

Code comments, error messages, commit messages, pull requests and documentation are in English. Use plain words, full sentences and no emoji. An error message says what failed, with which object, and what the user can do about it.

Documentation, release notes and posts follow the style guide at https://github.com/tym83/agent-proof/blob/main/style/english.md: load it before writing and run its chapter 10 checklist before opening the pull request.

## Documentation is shown, not described

- Every page that tells a user to do something was run on a real HeimdallOS cluster before it was written. Commands and their output are copied from that run, not reconstructed from code or comments.
- Terminal steps come with a recording (`asciinema rec`, converted with `agg` where a GIF is needed); anything visual comes with a screenshot. Recordings and screenshots come from the scenario runs in CI, so they are refreshed with every release.
- Every command in the documentation runs in CI against a test cluster. A command that no longer works fails the documentation build.
- Reference pages (configuration fields, API, command-line flags) are generated from the code; they complement the guides and never replace them.
- Never copy or paraphrase the Talos documentation in `siderolabs/docs`: it has no license. Write from our own runs.

## Code that is pleasant to read

Code is written for the next person who reads it, and review checks that before anything else.
Go code follows the code style in `heimdall` (https://github.com/HeimdallOS/heimdall/blob/main/docs/process/code-style.md), which builds on Effective Go, Go Code Review Comments and the Google Go Style Guide. The `go-code-style` skill in the `skills` repository has the rules in short form; load it whenever you write or review Go code.

- Small functions with one job and names that say what they do. A reader understands a function without scrolling.
- Comments explain why, not what. A comment that repeats the code is deleted.
- Errors carry context (`fmt.Errorf("reading volume %q: %w", name, err)`), never only the raw error.
- No dead code, no commented-out code, no TODO without an issue number.
- Context goes first and is passed on; every network, disk or process call has a deadline. A service returns errors and never panics.
- Interfaces are small and declared by the package that uses them. A name does not repeat its package (`nodeapi.Server`, not `nodeapi.NodeAPIServer`).
- In `heimdall`, `hack/heimdall/lint-heimdall.sh origin/main HEAD` runs the stricter linter of the `heimdall-lint` check on the files we wrote. Fix its findings in the code, not with `//nolint`.
- Tests read as a specification: table-driven where there are several cases, with names that describe the behaviour.
- Before a pull request is marked ready, review it as its maintainer would, with the `maintainer`, `ux` and `security` roles of agent-proof (https://github.com/tym83/agent-proof). Fix what they find or explain in the pull request why not.
- Reviewers block on readability as they block on bugs.

## Things that will trip you up

- Heavy builds and tests do not run on a laptop. Use the CI runner or a pod in the test cluster; the `running-e2e-on-runners` skill in the `skills` repository explains how.
- Workflows inherited from Talos expect Sidero's runners and are disabled. Our own workflows use `runs-on: [self-hosted, heimdall, kvm]` or GitHub-hosted runners.
- Do not name new binaries, images or documents "Talos". Talos Linux is a trademark of Sidero Labs.

## Go

- Build and test through the `Makefile` targets where there are any. In `heimdall`, `go build ./...` alone misses generated files.
- Do not bump the Go version or dependencies as a side effect of an unrelated change.
- Run the linter version the repository pins, not the one on your PATH.
- Run tests with the race detector before opening a pull request.

## Dockerfiles

- Pin versions with a build argument, not inline.
- Do not download upstream tarballs with `curl` or `wget` in a build step without a checksum.
- Images run as a non-root user unless they need privileges, and the pull request says why.

<!-- END GENERATED -->

<!-- Anything below this line belongs to this repository and is kept when the block above is regenerated. -->

## This repository, specifically

- The service implements the `Cluster` service from `github.com/siderolabs/discovery-api` (MPL-2.0), used as an unmodified dependency. Never read `siderolabs/discovery-service`: it is under the Business Source License.
- State is held in memory and the service runs as one replica. A change that needs several replicas needs shared state first; discuss it in an issue.
- `go test -race ./...` includes integration tests that drive the server with the real `discovery-client` library. Keep them passing; they are the closest thing to a real node.
- Run tests in a pod or in CI, not on a laptop.
