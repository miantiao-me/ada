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

## Website and documentation

The homepage and documentation share one TanStack Start app in `website/`. Fumadocs uses the first heading of each `docs/*.md` file as its page title. Keep relative Markdown links so they work on GitHub too. `development.md` stays in the repository.

Use Node.js 24 and npm from the repository root.

```sh
npm install
npm run dev
npm run typecheck -w website
npm run build
npm run smoke -w website     # Chrome or Chromium
npm run preview -w website
```

Set `ADA_SITE_URL` to the deployed website origin for installation commands and social previews. Set `ADA_VERSION` and `ADA_BINARY_BYTES` to display the release version and the Linux x64 binary size. With `ADA_SITE_URL` set, the documentation build needs Chrome or Chromium to render the share image from `website/og/og.html`. Set `CHROME_BIN` if the browser is installed in a custom location. A local build can skip the image when no browser is installed.

## Testing

The Go tests use SQLite and offline model scripts. Run `make e2e` on Linux or macOS to test the CLI and ACP with isolated settings, mock providers and local MCP servers. The sandbox checks use Landlock on Linux and Seatbelt on macOS.

The suite needs Python 3, `timeout`, curl and SQLite.

A mock script line with `"agent": "<profile>"` answers that sub-agent. The mock streams text blocks and saves the complete response, including thinking blocks, for session replay. `delay_ms` delays completion so parallel sub-agents can finish in a known order. `{"error": "...", "status": 400}` returns a provider error immediately. `ADA_MOCK_RECORD` writes the model requests to a file.

Set `ADA_MOCK_SCRIPT` to use scripted replies from a JSON Lines file smaller than 64 MiB. Selecting `"provider": "mock"` in config or setting `ADA_PROVIDER=mock` requires a script. `ADA_PROVIDER` takes precedence over config files and the script's implied provider. A value such as `anthropic` uses the configured model.

## Releases

A `v*` tag triggers Linux end-to-end tests and native smoke tests for the five CLI targets. The release ships the binaries, checksums, update manifest, model catalog and license notices. Prereleases use a tag suffix. Deploy the homepage and documentation together from `website/dist/client/`.
