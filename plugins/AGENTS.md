# Built-in plugins

- Register each tool group in `tools/manifest.json` and each model protocol in `providers/manifest.json`. Each entry loads the matching `.js` file by name.
- Edit `profiles.json` for built-in profiles, `providers/catalog.json` for bundled models and `providers/defaults.json` for routing defaults.
- Pair each entry in `providers/subscriptions.json` with `providers/<name>.js`. Only embedded modules may declare where the host sends subscription credentials.
- Test new subscriptions against a local service through login, refresh, model discovery, inference, usage reporting and logout. See `tests/fixtures/fake_subscription.py` at the repository root.
- Rebuild the CLI before testing changes. `runtime.go` embeds the JavaScript, JSON and prompt files at compile time.
