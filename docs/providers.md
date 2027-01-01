# Providers

Connect with an [API key](#api-keys), a [ChatGPT or Grok subscription](#subscriptions), [Magpie](#magpie) or a [local model](#local-models).

```sh
ada models
ada -m deepseek/deepseek-flash "Summarize README.md"
```

Use `-m provider/model` to select a model for one run. The example uses `DEEPSEEK_API_KEY`. Search with `ada models QUERY` or include disconnected providers with `ada models --all`. Check the model, endpoint and credentials with `ada doctor models`.

`ada models --refresh` downloads the [Ada catalog](https://ada.agi.li/v1/models.json) built from [models.dev](https://models.dev). `ADA_MODELS_URL` selects another catalog. `ADA_OFFLINE=1` skips downloads. Remote models still need a connection.

## API keys

Set the provider's environment variable or pass a key on stdin to `ada secret set <provider>`. A configured credential takes precedence over the environment, then the OS keychain.

| Provider | Environment variable |
|---|---|
| DeepSeek | `DEEPSEEK_API_KEY` |
| OpenAI | `OPENAI_API_KEY` |
| Anthropic | `ANTHROPIC_API_KEY` |
| Google | `GEMINI_API_KEY`, `GOOGLE_API_KEY` or `GOOGLE_GENERATIVE_AI_API_KEY` |
| OpenCode Zen | `OPENCODE_API_KEY` |
| OpenRouter | `OPENROUTER_API_KEY` |
| Ollama | `OLLAMA_API_KEY` (optional) |
| LM Studio | `LMSTUDIO_API_KEY` (optional) |

A key grants access. Select the model separately with `-m` or `ADA_MODEL`. For example, with `OPENAI_API_KEY` exported, run `ada -m openai/gpt-6.2-sol`. [Editors](integrations.md#acp) must pass the variables to Ada.

- Anthropic also accepts `ANTHROPIC_AUTH_TOKEN` if no configured key or `ANTHROPIC_API_KEY` is available. OpenCode Zen allows free models without a key.
- Check access with `/provider openai`. Run `ada logout` to list stored credentials or `ada logout openai` to remove one. Environment variables remain in effect.
- Without a keychain, Ada reports the fallback to `~/.local/share/ada/secrets.json`, readable only by your user. `ADA_KEYCHAIN_FILE` selects a file for keys, sign-ins and keychain references.

## Local models

Start the local server and use its model ID, even if `ada models` doesn't list it. Replace `MODEL_ID` with the name your server reports.

| Server | Default endpoint | Start Ada |
| --- | --- | --- |
| Ollama | `http://127.0.0.1:11434/v1` | `ada -m ollama/MODEL_ID` |
| LM Studio | `http://127.0.0.1:1234/v1` | `ada -m lmstudio/MODEL_ID` |

Both accept local connections without a key by default. For another address, [configure a custom provider](#custom-providers).

## Subscriptions

| Subscription | ChatGPT | Grok |
| --- | --- | --- |
| Supported plans | Plus, Pro, Business, Enterprise or Edu | SuperGrok or X Premium |
| Sign in | `ada login codex` | `ada login grok` |
| Refresh models | `ada models codex --refresh` | `ada models grok --refresh` |
| Check limits | `ada usage codex` | `ada usage grok` |
| Sign out | `ada logout codex` | `ada logout grok` |

- Follow the sign-in link. Over SSH, add `--device`. Set `ADA_NO_BROWSER=1` to print the URL. If prompted, choose a default model by number or press Enter to skip.
- Check accounts with `ada login`. In a conversation, use `/login codex`, `/login grok` or `/usage`.
- Run `ada usage grok --json` for Grok's report. Subscription credits and UTC resets are separate from xAI API balances. Sign in again if the account ID is missing.
- Configure gateways in personal settings. Projects cannot redirect billing requests. See [account controls](plugins.md#official-plugins) and [unsupported subscriptions](platforms.md#limitations).

## Magpie

1. Start [Magpie](https://github.com/yetone/magpie) with a chat model or routing group. Run `ada login magpie` or `/login magpie`.
2. Press Enter twice for the local gateway (`http://127.0.0.1:3425/v1`, token `magpie`). Ada reads custom ports from Magpie's `settings.json`. For a shared gateway, supply its HTTPS URL and token.
3. Run `ada models magpie` and keep the full prefix, for example `ada -m magpie/group/fast`. Add `--json` for capabilities or `--refresh` to require live results instead of cached models.

`ada usage magpie` and `/usage magpie` refresh usage, quotas and balances. Gateway totals may include other apps. Restricted keys may show only their own budget. Add `--json` to see `usage`, `quotas`, `limit` and unavailable reports.

`ada logout magpie` removes the connection and cached list. To disable the [plugin](plugins.md#official-plugins), set `"provider.magpie": { "enabled": false }`.

## Protocol plugins

Match a custom server's `api` to its protocol. Disable a protocol across providers by plugin key in [settings](plugins.md#official-plugins).

| Plugin | API | Purpose |
| --- | --- | --- |
| `provider.anthropic` | `anthropic-messages` | Messages |
| `provider.responses` | `openai-responses` | Responses |
| `provider.completions` | `openai-completions` | Chat Completions and compatible servers |
| `provider.gemini` | `google-generative-ai` | Gemini |
| `provider.jev` | `decisions` or `jev` | Named choices at `/decisions` |
| `provider.jev` | `system-one` | Named choices through TypeSafe Jev, System One or Cloudflare Workers AI |

For [permission reviews](permissions.md#auto-mode) or plugin decisions, set `model_routes.decision` to `typesafeai/jev` with `TYPESAFE_API_KEY`. Keep a chat model on the main route.

To review actions with [Cloudflare Clef](https://developers.cloudflare.com/workers-ai/concepts/decision-models/), replace `ACCOUNT_ID` with your account ID and set `CLOUDFLARE_API_TOKEN`.

```json
{
  "providers": {
    "cloudflare": {
      "api": "system-one",
      "base_url": "https://api.cloudflare.com/client/v4/accounts/ACCOUNT_ID/ai/run/@cf/cloudflare",
      "api_key": { "env": "CLOUDFLARE_API_TOKEN" }
    }
  },
  "model_routes": { "decision": "cloudflare/clef-flash" }
}
```

Change the model name to `clef`, `clef-2` or `clef-omni` to switch models. For a [System One](https://docs.system-one.dev/en/docs/api) compatible service, use its base URL and model ID. Ada adds `/v1/systemone` once. A complete `/systemone` or Workers AI model URL is used as supplied. Only named `choice` questions are supported.

## Custom providers

Add a server under `providers`. Use credential references, never plaintext keys.

```json
{
  "model": "vllm/qwen3-coder",
  "providers": {
    "vllm": {
      "api": "openai-completions",
      "base_url": "http://127.0.0.1:8000/v1",
      "api_key": { "env": "VLLM_KEY" },
      "models": {
        "qwen3-coder": { "context": 262144, "max_output": 32768, "reasoning": true }
      }
    }
  }
}
```

- Pick an [API](#protocol-plugins). Set `api_key` to `{"env":"VAR"}` or `{"keychain":"name"}`. Use `headers` for custom fields and `cache_control: true` for Claude proxy caching.
- For a custom endpoint that accepts anonymous requests, set `"api_key": false`. Use a provider ID separate from any [subscription](#subscriptions). Ada skips environment and stored keys and omits the automatic authentication header. Explicit `headers` still apply. Public services may log prompts and tool results.
- Later definitions replace the same provider ID. Models can override `api` and `base_url`. Unlisted models inherit both. Custom and unlisted models default to 16,384 output tokens. Use `provider/` for a server-selected default.
- Models support `name`, `context`, `max_output`, `reasoning`, `efforts`, `images` and `temperature` (`false` disables it). Set `cost` per million tokens in USD for `input`, `output`, `cache_read` and `cache_write`. [Fast mode](#fast-mode) accepts `"fast": {"tier":"priority","factor":2}`.
- Override built-in endpoints with `ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL` or `GOOGLE_GEMINI_BASE_URL`.

Set `http_proxy`, `https_proxy` or the fallback `all_proxy`. Lowercase wins over uppercase. `no_proxy` accepts hosts, IPs, CIDRs and ports. Include `localhost,127.0.0.1,::1` for local servers.

Before launch, set `SSL_CERT_FILE` to a PEM bundle or `SSL_CERT_DIR` to certificate directories for private CAs. Separate directories with `:` on macOS and Linux or `;` on Windows.

## Switching models

Press **Ctrl+G** or enter `/model provider/model`. Add `--global` to the command to [save a default](configuration.md). Set the reasoning level with `/effort` or `--effort`.

The new provider receives conversation history. Hidden reasoning and replay data stay with their original API and model. `ada -c` resumes with the last selection when available.

## Fast mode

Use `/fast`, `--fast` or `"fast": true`. Fast tiers can cost more or consume quota faster. Unsupported models ignore the setting. A standard-tier response uses standard pricing.

Plugin model calls bound to a session follow its Fast setting. Calls outside a session use the default.

## Prompt caching

Check the answer footer for cached input. Set `prompt_cache` to `5m` (default), `1h` for longer pauses or `off`.

## Install a provider or router

Place trusted scripts in `~/.config/ada/providers/` and restart Ada. For `myapi`, use `ada login myapi`, `ada models myapi` and `ada -m myapi/echo`. Check supported usage with `ada usage myapi --json`. Changing the endpoint requires sign-in again. `ada logout myapi` clears the token and model cache.

For a router named `smart`, approve destinations in personal settings and run `ada -m router/smart`.

```json
{
  "model_routes": {
    "allowed": ["myapi/echo", "openai/gpt-6.2-sol"],
    "check_quota": true
  }
}
```

Include only models allowed to receive this conversation, including router fallbacks. Ada skips disabled accounts and protocols and checks tool and image support before offering candidates to the router. `check_quota` can query installed providers once per turn. Missing usage stays unknown. Routing happens before a request. [Fallbacks](tasks.md) handle temporary failures afterward. Use `--no-plugins` to skip external providers and routers.
