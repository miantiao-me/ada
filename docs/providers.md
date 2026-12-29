# Providers

Run `ada models` to find IDs such as `deepseek/deepseek-flash`. Filter with `ada models QUERY` or browse everything with `ada models --all`. Bare IDs resolve to first-party providers.

Ada bundles definitions for Anthropic, OpenAI, Google, DeepSeek, OpenCode Zen, OpenRouter, Ollama and LM Studio. The [Ada catalog](https://ada.agi.li/v1/models.json) adds models, APIs and fast tiers from [models.dev](https://models.dev).

Use `ada models --refresh` for an immediate update, `ADA_MODELS_URL` for another catalog or `ADA_OFFLINE=1` to skip downloads. Remote inference still needs a connection.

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

Use `ADA_MODEL` to choose a model independently of the keys you set. For example, with `OPENAI_API_KEY` exported, run `ADA_MODEL=openai/gpt-6.2-sol ada acp`. When an editor launches Ada, make sure it passes the variables to the agent.

- Use `/provider <provider>` to check status. Use `ada logout` or `/logout` to list accounts and stored keys. Specify the provider to remove a credential, for example `ada logout grok` or `/logout grok`.
- Without a keychain, Ada reports the fallback to `~/.local/share/ada/secrets.json`, readable only by your user. Set `ADA_KEYCHAIN_FILE` to choose a file for keys, sign-ins and keychain references.
- Anthropic also accepts `ANTHROPIC_AUTH_TOKEN` when neither a configured key nor `ANTHROPIC_API_KEY` is available.
- Local Ollama and LM Studio need no key. OpenCode Zen allows free models without a key.

## Subscriptions

| Provider | Sign in | Plans |
|---|---|---|
| `codex` | `ada login codex` | ChatGPT Plus, Pro, Business, Enterprise or Edu |
| `grok` | `ada login grok` | SuperGrok or X Premium |

Follow the browser link. Append `--device` over SSH or set `ADA_NO_BROWSER=1` to print the URL. If your default lacks credentials, select a model by number in the terminal or press Enter to skip. A working default stays in place. Choose `-m provider/model` for one run, `/model provider/model` for the session or `/model provider/model --global` to save a default.

| Action | ChatGPT | Grok |
| --- | --- | --- |
| Update the model list | `ada models codex --refresh` | `ada models grok --refresh` |
| Check limits | `ada usage codex` | `ada usage grok` |
| Sign out | `ada logout codex` | `ada logout grok` |

Use `ada login` to check accounts, `/login codex` or `/login grok` in a conversation and `/usage` to check limits. `ada usage grok --json` returns the provider's report. Grok subscription credits and UTC resets are separate from xAI API balances. Sign in again for a missing account ID.

Configure gateways in personal settings. Projects cannot redirect billing requests. Disable accounts in [Plugins](plugins.md#official-plugins). Claude Pro, Claude Max and Copilot subscriptions are unsupported.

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
| `provider.jev` | `typesafe-system-one` | Named choices at `/systemone` |

For [permission reviews](permissions.md#auto-mode) or plugin decisions, set `model_routes.decision` to `typesafeai/jev` with `TYPESAFE_API_KEY`. Keep a chat model on the main route.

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
- Later definitions replace the same provider ID. Models can override `api` and `base_url`. Unlisted models inherit both. Use `provider/` for a server-selected default.
- Models support `name`, `context`, `max_output`, `reasoning`, `efforts`, `images` and `temperature` (`false` disables it). Set `cost` per million tokens in USD for `input`, `output`, `cache_read` and `cache_write`. [Fast mode](#fast-mode) accepts `"fast": {"tier":"priority","factor":2}`.
- Override built-in endpoints with `ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL` or `GOOGLE_GEMINI_BASE_URL`.

Set `http_proxy`, `https_proxy` or the fallback `all_proxy`. Lowercase wins over uppercase. `no_proxy` accepts hosts, IPs, CIDRs and ports. Include `localhost,127.0.0.1,::1` for local servers.

Before launch, set `SSL_CERT_FILE` to a PEM bundle or `SSL_CERT_DIR` to certificate directories for private CAs. Separate directories with `:` on macOS and Linux or `;` on Windows.

## Switching models

Use `/model` or `-m` mid-session. History carries over. Hidden reasoning and replay data stay with their original API and model. `ada -c` resumes with the last selection. `/effort` and `--effort` use supported levels.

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
