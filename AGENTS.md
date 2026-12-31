# Ada development

Use English for documentation, code comments and user-facing messages. Preserve multilingual search aliases and test fixtures.

## Build from the repository root

- Use Go 1.27, Make and a C compiler. Run `go mod download`, `make build` and `./build/ada --version` (`build/ada.exe` on Windows).
- Use the Makefile to enable CGO and select SQLite. macOS links system SQLite via Xcode Command Line Tools. Linux and Windows bundle SQLite. Linux also needs a static libc.
- Use Node.js 24 and `npm install` for the website and npm packaging. A fresh checkout has no lockfile for `npm ci`. `npm run build` builds the website.

## Runtime boundaries

- The CLI and ACP share the Go host in `src/`. Keep sessions, permissions, credentials, transport and OS access there. `kernel/` runs turns and schedules tools using only the standard library.
- Plugins and Codemode use native MoeJS pinned in `go.mod`. Leave JS built-ins and errors to the engine. Go authorizes side effects and keeps raw tokens out of scripts.
- Ada owns its APIs and storage formats. Changing `storeVersion` in `src/store.go` makes existing sessions unreadable without a migration. Test schema changes with a temporary `ADA_DB`.

## Verification

- Reproduce through the affected entry point and add a regression test. Isolate home and config directories and use local mock services.
- Run `make test` after runtime changes. Use `make staticcheck` for Go lint and `make test TESTFLAGS=-race` to match CI. For Python, run `ruff check benchmarks python tests`.
- Run one test with `make test TESTFLAGS='-run ^TestTurn$$ -count=1'`. Make passes `$$` to Go as a single end anchor.
- Run `make e2e` for changes spanning the CLI and ACP. It rebuilds the CLI and needs Bash, Python 3, `timeout`, `curl` and `sqlite3`. Run from the physical checkout path (`cd -P .`) so terminal restore paths match.
- For ACP protocol changes, run `make build` and test all three stdio clients against that binary. The Go SDK skips integration tests without `ADA_SDK_TEST_BINARY`.

```sh
export ADA_SDK_TEST_BINARY="$PWD/build/ada"
node --test npm/sdk.test.js
PYTHONPATH=python python3 -m unittest discover -s python
go test -race -count=1 ./sdk
```

## Documentation and distribution

- Keep `README.md` and `docs/` user-facing. Preserve relative links and heading anchors. The site publishes every `docs/*.md` file, so keep internal notes in ignored `memos/` and never link to them from public pages.
- For `docs/` or `website/` changes, run `npm run typecheck -w website` and `npm run build`. Run `npm run test:build` for Markdown, model catalog or packaging changes.
- Keep generated artifacts out of Git. Follow [the release skill](.agents/skills/ada-release/SKILL.md) for release notes, annotated tags, packages and Homebrew checks.
