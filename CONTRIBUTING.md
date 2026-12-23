# Contributing to Haliphron

Thanks for taking the time to contribute. Bug reports, documentation fixes and
code changes are all welcome.

## Before you start

1. For anything bigger than a small fix, open an issue first and describe the
   problem and the change you have in mind. It saves you from writing code that
   conflicts with the design or with work already under way.
2. Read [CLAUDE.md](CLAUDE.md): it lists the architecture and the invariants
   that are easy to break (the pull model, epochs and attempts, fencing,
   generated artifacts).
3. `docs/contracts/*.md` are normative. A change to behaviour that a contract
   describes changes the contract document in the same pull request.

## Workflow

1. Fork the repository and create a branch from `main` in your fork.
2. Make the change, with tests (see below).
3. Open a pull request against `main` and fill in the template.
4. CI runs on every pull request. The first run for a new contributor waits for
   a maintainer to approve it.
5. A pull request is merged once CI is green and a maintainer has approved it.

## Building and testing

Everything builds and tests inside containers: you need Docker and `make`, not
a Go or Node toolchain. The full list of targets is in the
[README](README.md#building-and-testing).

Before you open a pull request, run what CI runs:

```sh
make verify           # generated artifacts are up to date
make fake-test
make image-test
make dockerhost-test
make frontend-check
make chart-lint
```

and the suites for the parts you changed, for example `make test`,
`make backend-test`, `make controller-test` or `make db-test`.

## Conventions

1. **Generated files are never edited by hand.** Change the Go types or the
   `+kubebuilder:` markers, run `make generate chart-gen` and commit the result.
   `make verify` fails on a stale artifact.
2. **Tests are named as full sentences**, for example
   `TestAControllersLocalRetryIsANewAttemptAndNotANewEpoch`.
3. **The fakes in `fake/` are a deliverable.** A change to a contract changes
   the fake that implements it, including the failure rules.
4. **Naming on the wire:** machine contracts (Cluster API, CRDs, pod webhook)
   use camelCase; the public REST API uses snake_case.
5. **Commit messages and pull request titles** are one imperative sentence that
   says what the change does, for example
   `Let an admin limit the repositories runs may name`.
6. One pull request, one change. Unrelated refactoring goes in its own pull
   request.

## Reporting a security issue

Do not open a public issue for a vulnerability. Report it privately through
[GitHub security advisories](https://github.com/javdet/haliphron/security/advisories/new).

## License

By contributing, you agree that your contributions are licensed under the
[Apache License, Version 2.0](LICENSE), the license of this project.
