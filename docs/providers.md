# Providers

Models are named `provider/model`, such as `anthropic/claude-opus-5-5` or `openai/gpt-6.2-sol`. A bare model id resolves to its first-party provider. Run `ada models` to see the current provider and other providers you can use. Add a query to search the catalog or use `ada models --all` to list every model.

Ada includes definitions for Anthropic, OpenAI, Google, DeepSeek, OpenCode Zen, OpenRouter, Ollama and LM Studio. You can browse these offline. Inference requires access to the selected endpoint. The [Ada model catalog](https://ada.agi.li/v1/models.json) adds providers and models from [models.dev](https://models.dev), along with their supported APIs and fast tiers.

Run `ada models --refresh` to update the list now. Ada checks for updates automatically. Set `ADA_MODELS_URL` to use a different catalog or `ADA_OFFLINE=1` to skip catalog downloads. A remote model still needs a connection.

## API keys

Pass the key on stdin to `ada secret set <provider>`. Ada stores it in the OS keychain. Use `/provider <provider>` to check its status during a conversation.

Type `/logout` followed by a space to list saved provider keys and accounts. A saved key appears even when an environment variable supplies the active credential. Use `/logout <name>` to remove a key you saved under a custom name.

On a machine without a keychain (a container, a VM, a server with no secret service), Ada stores the key in `~/.local/share/ada/secrets.json` instead, a file only your user can read, and tells you so. Sign-ins and `{"keychain": "name"}` references use the same file there. Set `ADA_KEYCHAIN_FILE=<path>` to always use a file of your choice.

Ada also reads each provider's usual environment variable, such as `GEMINI_API_KEY`. A key set in config wins over the environment, which wins over the keychain.

- For Anthropic, `ANTHROPIC_AUTH_TOKEN` supplies Bearer authorization when there is no configured key or `ANTHROPIC_API_KEY`.
- Ollama and LM Studio on localhost need no key.
- OpenCode Zen without a key uses its free tier, which only allows free models.

## Subscriptions

A ChatGPT or Grok subscription works instead of an API key:

| Provider | Sign in | Plans |
|---|---|---|
| `codex` | `ada login codex` | ChatGPT Plus, Pro, Business, Enterprise or Edu |
| `grok` | `ada login grok` | SuperGrok or X Premium |

Follow the sign-in link in your browser. Over SSH, append `--device` to the sign-in command to use a one-time code on another device. Set `ADA_NO_BROWSER=1` to print the URL without opening it.

Choose a model from the sign-in output. Use `ada -m provider/model` for one run or `/model provider/model` to save your choice in a conversation. Signing in leaves your default unchanged.

| Action | ChatGPT | Grok |
| --- | --- | --- |
| Update the model list | `ada models codex --refresh` | `ada models grok --refresh` |
| Check limits | `ada usage codex` | `ada usage grok` |
| Sign out | `ada logout codex` | `ada logout grok` |

Use `ada login` to check saved accounts. During a conversation, try `/login codex`, `/login grok` or `/usage`. Specify `/usage grok` to check Grok while using another model. Add `--json` to the CLI usage command for the provider's billing response.

Grok shows the share of included credits used and the weekly or monthly reset time in UTC when available. Your xAI API balance is separate. If Ada reports a missing account ID, run `ada login grok` again. If a model is unavailable, refresh the list and select a model offered on your plan.

Configure subscription gateways in your own settings. Project settings cannot redirect billing queries. You can disable individual subscriptions in [Plugins](plugins.md#official-plugins). Claude Pro, Claude Max and Copilot subscriptions are unsupported.

## Magpie

Start [Magpie](https://github.com/yetone/magpie) and enable at least one chat model or routing group. Run `ada login magpie` or enter `/login magpie` in a conversation.

Press Enter twice to use the local gateway at `http://127.0.0.1:3425/v1` and the token `magpie`. Ada picks up a custom port from Magpie’s `settings.json`. For a shared gateway, enter its base URL and the API token issued by its owner. Use HTTPS when connecting over a network.

Ada checks the model list before saving the sign-in. Run `ada models magpie` to discover new models or `ada models magpie --json` for context and output limits, reasoning levels, input types and tool support. If the gateway is unavailable, Ada keeps the last successful list. Use `ada models magpie --refresh` to require a fresh list.

Copy the full ID, including `magpie/`. For example, if Magpie lists `group/fast`, run `ada -m magpie/group/fast` or enter `/model magpie/group/fast` to save it as your default.

Sign-in also shows today’s gateway usage, the latest balances and quota windows saved by Magpie, and any key budgets. Gateway totals can include other apps. A restricted token may only reveal its own budget. Use `ada usage magpie` or `/usage magpie` to request fresh readings. Add `--json` to the CLI command for the original `usage`, `quotas` and `limit` reports and a list of unavailable reports.

Run `ada logout magpie` to remove the saved connection and model list. To disable the plugin, set `"provider.magpie": { "enabled": false }` in [plugins](plugins.md#official-plugins).

## Protocol plugins

For a custom server, choose the `api` value that matches its protocol. Use the plugin key in [settings](plugins.md#official-plugins) to disable a protocol across providers.

| Plugin | API | Purpose |
| --- | --- | --- |
| `provider.anthropic` | `anthropic-messages` | Messages |
| `provider.responses` | `openai-responses` | Responses |
| `provider.completions` | `openai-completions` | Chat Completions and compatible servers |
| `provider.gemini` | `google-generative-ai` | Gemini |
| `provider.jev` | `decisions` or `jev` | Named choices at `/decisions` |
| `provider.jev` | `typesafe-system-one` | Named choices at `/systemone` |

To use Jev for [permission reviews](permissions.md#auto-mode) and plugin decisions, set `model_routes.decision` to `typesafeai/jev` and provide `TYPESAFE_API_KEY`, or configure a compatible endpoint. Keep a chat model as the main route.

## Custom providers

Add any OpenAI-, Anthropic- or Gemini-compatible server under `providers` in config:

```json
{ "model": "vllm/qwen3-coder",
  "providers": { "vllm": { "api": "openai-completions", "base_url": "http://gpu:8000/v1",
      "api_key": { "env": "VLLM_KEY" }, "headers": { "X-Team": "infra" },
      "models": { "qwen3-coder": { "context": 262144, "max_output": 32768, "reasoning": true,
                                   "cost": { "input": 0.5, "output": 1.5 } } } } } }
```

- Choose the `api` from the [protocol table](#protocol-plugins). Use a decision endpoint only for choice questions.
- A model takes `name`, `context`, `max_output`, `reasoning`, `efforts` (the levels it accepts), `temperature` (`false` if it rejects one), `images`, `cost` (USD per million tokens: `input`, `output`, `cache_read`, `cache_write`), `fast` (`{"tier": "priority", "factor": 2}`; see [Fast mode](#fast-mode)), and its own `api` and `base_url` when they differ from the provider's. Ada's catalog uses the same fields.
- `api_key` is `{"env": "VAR"}` or `{"keychain": "name"}`. Plaintext keys are rejected.
- `"cache_control": true` turns on prompt caching for a Claude proxy.

Provider IDs accumulate across config files. A later definition for the same ID replaces the earlier definition. If a model defines its own API or endpoint, requests use that route.

An unlisted model uses the provider's API and endpoint. Use `provider/` if your endpoint selects a default from an empty model ID.

`ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL` and `GOOGLE_GEMINI_BASE_URL` override the built-in endpoints.

Ada supports HTTP and HTTPS proxies for provider requests. Set `http_proxy` or `https_proxy` for the corresponding scheme, or `all_proxy` as a fallback. Lowercase names take precedence over their uppercase equivalents. Use `no_proxy` or `NO_PROXY` to bypass the proxy for hostnames, IP addresses, CIDR ranges or specific ports. Include `localhost,127.0.0.1,::1` to connect directly to local providers.

Set `SSL_CERT_FILE` to a PEM bundle or `SSL_CERT_DIR` to one or more certificate directories to add private CAs to the system trust roots. Separate directories with `:` on macOS and Linux or `;` on Windows. Set these variables before launching Ada.

## Switching models

Switch any time with `/model` or `-m`, even mid-session. Conversation history carries over. Hidden reasoning and native replay data stay with the API and model that produced them. `ada -c` resumes on the model the session last used.

Effort (`/effort`, `--effort`) is clamped to the levels each model supports.

## Fast mode

Use `/fast` in a conversation or `--fast` at launch to request faster responses on supported models. Set `"fast": true` in your configuration to make this the default.

Faster responses can cost more or use subscription limits faster. Ada uses standard pricing in its estimate when the provider falls back to the standard tier. Models without a fast tier ignore this setting.

## Prompt caching

Providers that support prompt caching can reuse parts of a conversation. Check the footer after each answer to see how much input was cached.

```
4.0k in / 49 out · 40% cached · $0.0087
```

Set `prompt_cache` to `5m` (default), `1h` for sessions with long pauses between turns, or `off`.

## Install a provider or router

Place a trusted provider script in `~/.config/ada/providers/` and restart Ada. Use the provider ID supplied by its author. For a provider named `myapi`, run `ada login myapi`, `ada models myapi` and `ada -m myapi/echo`. Run `ada usage myapi --json` if the provider offers usage information. Use `ada logout myapi` to remove its saved token and model cache. The token is tied to the registered endpoint. Changing the endpoint requires a new sign-in.

A router script can choose a model from a list you approve. For a router named `smart`, add the following to your own settings and run `ada -m router/smart`.

```json
{
  "model_routes": {
    "allowed": ["myapi/echo", "openai/gpt-6.2-sol"],
    "check_quota": true
  }
}
```

Choose only providers that may receive the conversation. Ada checks tool and image requirements before accepting a selection. With `check_quota` enabled it can also query the usage endpoints of installed providers once per turn. Missing usage remains unknown. A router selects before the request. A [fallback](tasks.md) handles temporary failures after a selection. Include any router fallbacks in `allowed` too. Ada skips a router fallback if it cannot handle the tools or images in the request. Use `--no-plugins` to skip external provider and router scripts for a run.
