# Contributing to Workbench

Thanks for your interest in improving Workbench! This document explains how to
build, test, and submit changes to
[`github.com/sovereignty-labs/hirdforge-workbench`](https://github.com/sovereignty-labs/hirdforge-workbench).

## Code of Conduct

This project follows a Contributor Covenant code of conduct — see
[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) for the full text.

## Prerequisites

- **Go 1.24+** (the toolchain version pinned in `go.mod` is fetched
  automatically by the Go toolchain) and **git**
- **Node.js 22+** and npm — only needed to build or change the web UI; the
  built UI is committed under `web/dist/` and embedded into the binary
- Optional: `gitleaks` for secret scanning, and Docker for container work

## Local build

Build the server binary (the web shell is embedded from `web/dist/`):

```sh
go build ./cmd/workbench-server
./workbench-server
```

If you changed anything under `web/`, rebuild the shell first:

```sh
cd web && npm ci && npm test && npm run build
```

## Tests and gates

Run the full Go test suite (race detector included — please don't skip it):

```sh
go test -race ./...
```

Before opening a pull request, run every gate:

1. **Web tests and build** (if `web/` changed):
   `cd web && npm ci && npm test && npm run build`
2. **OSS hygiene check** — scans every tracked file for private hostnames,
   operator names, internal paths, and LAN addresses that must never ship in
   a public repository:

   ```sh
   scripts/oss-hygiene-check.sh --strict
   ```

   This must exit 0.
3. **Secret scanning with gitleaks** — no credential may be committed, even
   in docs or examples:

   ```sh
   gitleaks detect --no-git --redact --exit-code 1 .
   ```

4. **Formatting** — Go files must be gofmt-clean:

   ```sh
   gofmt -l . | grep -v web/dist || true   # must print nothing
   ```

## Pull request checklist

- [ ] `go test -race ./...` passes
- [ ] `cd web && npm ci && npm test && npm run build` passes (if `web/` changed)
- [ ] `scripts/oss-hygiene-check.sh --strict` exits 0
- [ ] `gitleaks` reports no findings
- [ ] No private hostnames, internal paths, operator names, or personal data
      anywhere in the diff
- [ ] New environment variables are documented in `docs/SELF_HOSTING.md`
- [ ] User-facing behavior changes are noted in `CHANGELOG.md`
- [ ] Commits are focused and describe the why, not just the what

## Reporting security vulnerabilities

**Please do not open a public issue for security vulnerabilities.**
Follow the disclosure process in [SECURITY.md](SECURITY.md) so the issue can
be fixed before it is public.

## License

By contributing to this project you agree that your contributions will be
licensed under the **Apache License, Version 2.0** — the same license that
covers the project (see [LICENSE](LICENSE)). If you add new files, include
the standard license header used by the surrounding code.

## Questions?

Open a GitHub issue or discussion. Small, focused pull requests that fix one
thing are reviewed fastest.
