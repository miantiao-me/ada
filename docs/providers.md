# Providers

Models are named `provider/model`, such as `anthropic/claude-opus-5-5` or `openai/gpt-6.2-sol`. A bare model id resolves to its first-party provider. Run `ada models` to see the current provider and other providers you can use. Add a query to search the catalog or use `ada models --all` to list every model.

Anthropic, OpenAI, Google, DeepSeek, OpenCode Zen, OpenRouter, Ollama and LM Studio are built in and work offline. The model catalog adds providers and models from [models.dev](https://models.dev), along with their supported APIs and fast tiers. Stable releases fetch `models.json` from the latest Ada release. Prereleases use the catalog from their own tag. Source builds use the [Oi model catalog](https://oi.egoist.dev/v1/models.json). Releases fall back to it when the Ada catalog is missing, blocked, rate-limited, or temporarily unavailable.

Ada checks the catalog in the background at launch and when you open a model list. It checks again after an hour, or retries after five minutes if the download fails. Run `ada models --refresh` to fetch it immediately, set `ADA_MODELS_URL` to use another catalog, or set `ADA_OFFLINE=1` to disable fetching. Add providers that require an account-specific URL, such as Azure, Bedrock, Vertex and Cloudflare, in your config.

Catalog downloads follow up to three redirects to absolute HTTP or HTTPS URLs. A running Ada process merges updates into its current catalog, so models removed upstream stay available until restart.

## API keys

Pass the key on stdin to `ada secret set <provider>`. Ada stores it in the OS keychain. Use `/provider <provider>` to check its status during a conversation.

Type `/logout` followed by a space to list saved provider keys and subscription sign-ins. A saved key appears even when an environment variable supplies the active credential. Use `/logout <name>` to remove a key you saved under a custom name.

On a machine without a keychain (a container, a VM, a server with no secret service), ada stores the key in `~/.local/share/ada/secrets.json` instead, a file only your user can read, and tells you so. Sign-ins and `{"keychain": "name"}` references use the same file there. Set `ADA_KEYCHAIN_FILE=<path>` to always use a file of your choice.

ada also reads each provider's usual environment variable, such as `GEMINI_API_KEY`. A key set in config wins over the environment, which wins over the keychain.

- For Anthropic, `ANTHROPIC_AUTH_TOKEN` supplies Bearer authorization when there is no configured key or `ANTHROPIC_API_KEY`.
- Ollama and LM Studio on localhost need no key.
- OpenCode Zen without a key uses its free tier, which only allows free models.

## Subscriptions

A ChatGPT or Grok subscription works instead of an API key:

| Provider | Sign in | Plans |
|---|---|---|
| `codex` | `ada login codex` | ChatGPT Plus, Pro, Business, Enterprise or Edu |
| `grok` | `ada login grok` | SuperGrok or X Premium |

A browser opens to sign in. During a conversation, use `/login codex` or `/login grok`. On remote, SSH or headless machines without a local browser redirect, pass `--device` (`ada login codex --device` or `ada login grok --device`) to print a URL and one-time code to enter on another device. `ADA_NO_BROWSER=1` only prints the browser login URL.

```sh
ada login codex              # or `ada login codex --device` over SSH / headless
ada models codex
ada -m codex/gpt-6.2-sol     # substitute a model shown for your account
ada login            # which subscriptions are signed in
ada usage            # the ChatGPT plan's limits and when they reset
ada logout codex
```

Signing in lists the models your plan includes. Select one with `ada -m provider/model` or `/model provider/model`. The default remains `deepseek/deepseek-flash` until you change it. Run `ada models codex --refresh` or `ada models grok --refresh` to reload your account's models directly. Run `ada usage` to check your ChatGPT plan's limits.

For automatic model discovery through a custom subscription gateway, set its base URL in your user configuration.

When you first use Grok Build without a saved model list, Ada fetches the models available to your account. If the list offers `grok/grok-4.7` in place of `grok/grok-build`, either `grok-build` or `grok/grok-build` selects Grok 4.7, including when you resume an older session. If the service returns HTTP 404 or reports that the legacy model is unavailable, Ada refreshes the list and retries once with `grok/grok-4.7` when your account offers it.

The tokens are stored in your OS keychain as `login:codex` and `login:grok`. Run `ada login` to see each sign-in and its token's remaining time. Ada refreshes the token on use if it is missing or about to expire. A refresh token works only once, so a lock keeps two ada processes from refreshing at the same time. These are the public sign-in clients of the Codex and Grok CLIs.

Claude Pro/Max and Copilot subscriptions are not supported.

## Custom providers

Add any OpenAI-, Anthropic- or Gemini-compatible server under `providers` in config:

```json
{ "model": "vllm/qwen3-coder",
  "providers": { "vllm": { "api": "openai-completions", "base_url": "http://gpu:8000/v1",
      "api_key": { "env": "VLLM_KEY" }, "headers": { "X-Team": "infra" },
      "models": { "qwen3-coder": { "context": 262144, "max_output": 32768, "reasoning": true,
                                   "cost": { "input": 0.5, "output": 1.5 } } } } } }
```

- `api` is `anthropic-messages`, `openai-responses`, `openai-completions` or `google-generative-ai`.
- A model takes `name`, `context`, `max_output`, `reasoning`, `efforts` (the levels it accepts), `temperature` (`false` if it rejects one), `images`, `cost` (USD per million tokens: `input`, `output`, `cache_read`, `cache_write`), `fast` (`{"tier": "priority", "factor": 2}`; see [Fast mode](#fast-mode)), and its own `api` and `base_url` when they differ from the provider's. ada's catalog has the same shape.
- `api_key` is `{"env": "VAR"}` or `{"keychain": "name"}`. Plaintext keys are rejected.
- `"cache_control": true` turns on prompt caching for a Claude proxy.

Provider IDs accumulate across config files. A later definition for the same ID replaces the earlier definition. If a model defines its own API or endpoint, requests use that route.

An unlisted model uses the provider's API and endpoint. Use `provider/` if your endpoint selects a default from an empty model ID.

`ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL` and `GOOGLE_GEMINI_BASE_URL` override the built-in endpoints.

Ada supports HTTP and HTTPS proxies for provider requests. Set `http_proxy` or `https_proxy` for the corresponding scheme, or `all_proxy` as a fallback. Lowercase names take precedence over their uppercase equivalents. Use `no_proxy` or `NO_PROXY` to bypass the proxy for hostnames, IP addresses, CIDR ranges or specific ports. Include `localhost,127.0.0.1,::1` to connect directly to local providers.

Set `SSL_CERT_FILE` to a PEM bundle or `SSL_CERT_DIR` to one or more certificate directories to add private CAs to the system trust roots. Separate directories with `:` on macOS and Linux or `;` on Windows. Set these variables before launching Ada or opening a C kernel.

## Switching models

Switch any time with `/model` or `-m`, even mid-session. Conversation history carries over. Hidden reasoning and native replay data stay with the API and model that produced them. `ada -c` resumes on the model the session last used.

Effort (`/effort`, `--effort`) is clamped to the levels each model supports.

## Fast mode

Fast mode (`/fast`, `--fast`, `"fast": true`) runs the same model faster at premium pricing, where the provider serves it. ada's catalog lists each model's faster tier per provider, from models.dev, the way opencode reads it, and ada asks for it in the provider's own words:

| Where | Request |
|---|---|
| Messages API (`anthropic`, OpenCode Zen's Claude), tier `fast` | `speed: "fast"` |
| OpenAI-style APIs (`openai`, `xai`, OpenCode Zen's GPT, ...), tier `priority` | `service_tier: "priority"` |
| `vercel` (AI Gateway over Chat Completions) | `providerOptions.gateway.serviceTier: "priority"` |
| `codex` (ChatGPT plans) | `service_tier: "priority"`: faster use of the plan's limits |

OpenRouter lists no faster tiers, so ada sends nothing there; neither does it to any model the catalog lists none for. A custom provider's model gets fast mode from its `fast` entry. The premium (the tier's `factor`, 2× when none is listed) is charged only when the provider confirms the call ran fast (`usage.speed`, `service_tier`, or Vercel's `provider_metadata.gateway`); a request that falls back to standard is billed as standard.

## Prompt caching

ada keeps the start of every request identical for the whole session, so each provider can cache it. The turn footer shows how much was cached:

```
4.0k in / 49 out · 40% cached · $0.0087
```

Set `prompt_cache` to `5m` (default), `1h` for sessions with long pauses between turns, or `off`.
