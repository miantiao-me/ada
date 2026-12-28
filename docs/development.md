# Development

## Build

Ada uses Go 1.26, a pure-Go SQLite driver and MoeJS. Build a local checkout with Go and Git. The CLI builds with `CGO_ENABLED=0`.

```sh
make build                # build/ada (build/ada.exe on Windows)
make test                 # Go tests
make staticcheck          # staticcheck with Ada's patched MoeJS module
make smoke                # offline CLI and ACP smoke test
```

Run `./build/ada` for a line-based conversation or `./build/ada acp` to serve an editor over stdio. If you keep API keys in the checkout's Git-ignored `.env.local`, use a subshell to load them for the local build.

```sh
(
  set -a
  . ./.env.local && exec ./build/ada
)
```

Use these commands to build and run from Windows PowerShell.

```powershell
go run ./third_party/moejs
$env:CGO_ENABLED = '0'
go build -modfile=build/ada.mod -trimpath -o build/ada.exe ./cmd/ada
.\build\ada.exe
```

Set `VERSION` on the Make command line to stamp a build. Run `make prepare` to generate `build/ada.mod` with the patched MoeJS dependency. For cross-compilation, set `GOOS` and `GOARCH`, then run `CGO_ENABLED=0 go build -modfile=build/ada.mod ./cmd/ada`. See [Platforms](platforms.md) for the release targets.

## Performance

`make bench-startup` times local startup and ACP initialization. `make bench` also measures file tools, session lists, history loading and continuation with a scripted model. Results go to `build/bench.json` and `build/bench-go.txt`. The initial prompt estimate uses one token per four UTF-8 bytes of system and tool definitions. CI publishes results for review.

Run `make bench-check BASELINE=path/to/previous.json` on the same host and build settings. The comparison allows 20% for median time, 15% for peak resident memory, 5% for binary size and 10% for estimated initial tokens.

## Website and documentation

The homepage and documentation share one TanStack Start app in `website/`. Fumadocs uses the first heading of each `docs/*.md` file as its page title. Keep relative Markdown links so they work on GitHub too. `development.md` stays in the repository. The website build exposes the public chapters as `/docs/<slug>.md`, with an index at `/llms.txt` and the complete text at `/llms-full.txt`.

Use Node.js 24 and npm from the repository root.

```sh
npm install
npm run dev
npm run typecheck -w website
npm run build
npm run smoke -w website     # Chrome or Chromium
npm run preview -w website
```

Installation commands and social previews use `https://ada.agi.li` by default. Set `ADA_SITE_URL` to override this origin. Set `ADA_VERSION` and `ADA_BINARY_BYTES` to display the release version and the Linux x64 binary size. Chrome or Chromium renders the share image from `website/og/og.html`. Set `CHROME_BIN` for a custom browser path. For a local build without a browser, use `ADA_SITE_URL="" npm run build`.

## Testing

The Go tests use SQLite and offline model scripts. Run `make e2e` on Linux or macOS to test the CLI and ACP with isolated settings, mock providers and local MCP servers. The sandbox checks use Landlock on Linux and Seatbelt on macOS.

The suite needs Python 3, `timeout`, curl and SQLite.

A mock script line with `"agent": "<profile>"` answers that sub-agent. The mock streams text blocks and saves the complete response, including thinking blocks, for session replay. `delay_ms` delays completion so parallel sub-agents can finish in a known order. `{"error": "...", "status": 400}` returns a provider error immediately. `ADA_MOCK_RECORD` writes the model requests to a file.

Set `ADA_MOCK_SCRIPT` to use scripted replies from a JSON Lines file smaller than 64 MiB. Selecting `"provider": "mock"` in config or setting `ADA_PROVIDER=mock` requires a script. `ADA_PROVIDER` takes precedence over config files and the script's implied provider. A value such as `anthropic` uses the configured model.

## Releases

A version tag such as `v2.0.0-beta.1` or `v2.0.0` sets the binary and npm versions. The release workflow runs the Linux end-to-end suite and tests both the standalone and npm installations on each of the five target platforms. GitHub Releases includes binaries, checksums, the update manifest and a model catalog snapshot. Run `ada --licenses` to list license names. Deploy the homepage and documentation together from `website/dist/client/`.

Keep the original binary names for existing clients, Homebrew and mise. The standalone installers and `ada update` prefer a `.gz` download when listed in `checksums.txt`. They verify both the archive and the extracted binary against the manifest. Older releases and Unix hosts without gzip use the original binary.

### npm packages

To test a release locally, place the five binaries from the workflow's `binaries` artifact in `dist/`. Use the version printed by `ada --version`, or `dev` for an untagged build.

```sh
npm run pack:cli -- 2.0.0-beta.1
npm run smoke:cli
```

The archives and manifest live in `build/npm/`. The smoke test serves them from a temporary loopback registry, installs with lifecycle scripts disabled, and checks the CLI and ACP with an isolated prefix and cache.

The `npm` job uses npm trusted publishing. Configure each package for GitHub Actions, repository `miantiao-me/ada`, workflow `release.yml`. For a new platform package, first publish its tested prerelease archive with `npm publish <archive> --access public --tag next` using an authorized npm session. Configure trust just before the first automated publish. Reuse the same workflow artifacts on retry.

The workflow publishes the five `@agili/ada-*` packages before `ada`. It checks each archive against the registry and stops on a conflicting version. Prereleases use `next` and stable releases use `latest`. The 1.x line belongs to the previous frontend build tool.

## SDK checks

Build the executable, then use it for all three client suites.

```sh
make build
export ADA_SDK_TEST_BINARY="$PWD/build/ada"
node --test npm/sdk.test.js
PYTHONPATH=python python3 -m unittest discover -s python
go test -race ./sdk
```
