---
title: Authentication and connections
description: Use subscriptions, API keys, and local models with Kent.
---

Kent ships built-in multi-account with load balancing and sticky sessions. Supported providers:

- ChatGPT
- Any API-Key Responses-compatible
- Grok Build
- OpenCode Go and OpenCode Console
- Local model servers
- GLM Coding plan

Anthropic and Gemini subscriptions will not be supported as they forbid usage of third party harnesses.

- Each sign-in is called a connection.
- Use `/login` in TUI to add connections (sign in on Desktop is in development). Call it multiple time to populate account credentials.
- Edit the `config.toml` to assign connection rotation and usage of connection by your Agent Roles.
- You can specify a connection for Supervisor requests (rotation is not supported there as supervisor requests are bound to the Session)
- Changing the default connection applies to new sessions. See [connection sets](#share-work-across-equivalent-connections) to change the connection in an existing session.

## API keys and background services

To securely authenticate via API keys in public repos and support remote control, your API keys are environment variables, so config knows only their names.

During setup, enter the **name** of an environment variable, such as `MY_PROVIDER_KEY`. Set its value in the Kent server's environment or in `~/.kent/.env`:

```dotenv
MY_PROVIDER_KEY=your-provider-key
```

When using a custom persistence root, place `.env` in that root. For a remote server, configure the key on the server machine.

A background service reads this file independently of your terminal shell. A variable already present in the server's launch environment takes precedence, including an empty value. Restart the server after changing either source.

The OpenAI and Grok API-key choices use their official endpoints. DeepSeek API key defaults to `https://api.deepseek.com`, and its endpoint can be changed. Choose Generic to supply a different Responses endpoint.

## OpenCode Go and Console

Select your workspace in OpenCode Console and [create a personal API key](https://opencode.ai/docs/console/harnesses/#get-an-api-key). Set `OPENCODE_API_KEY` to that key on the Kent server using the [API-key setup above](#api-keys-and-background-services).

Run `/login` and pick **OpenCode Go** to use an active Go subscription or **OpenCode Console** to pay from the workspace balance independently of Go. Name the connection and enter `OPENCODE_API_KEY` as the environment variable. In `config.toml`, set `connection` to that name and `model` to the model ID.

To configure both connections from the global `config.toml`, use:

```toml
connection = "opencode-go"
model = "deepseek-v4.1-flash"

[connections.opencode-go]
protocol = "opencode-go"
environment_variable = "OPENCODE_API_KEY"

[connections.opencode-balance]
protocol = "opencode-console"
environment_variable = "OPENCODE_API_KEY"
```

For new sessions paid from the balance, set `connection = "opencode-balance"` and `model = "kimi-k3.1-pro"`. For other models, choose an ID from the [Go catalog](https://opencode.ai/inference/go/v1/models) or [Console catalog](https://opencode.ai/inference/v1/models) for your connection.

If privacy settings restrict access to `deepseek-v4.1-flash`, ask a workspace owner or admin to select **Global** under **Settings → Privacy → Regions** in OpenCode Console.

### Go limits and billing

For **OpenCode Go**, check the percentage left and time until reset for the five-hour, weekly, and monthly limits in **Auth** under `/status`. In Desktop, open the context meter in chat or **Subscription usage** in navigation. Reopen the view to refresh the limits, or use the retry icon in Desktop if a lookup fails.

To pay from the workspace balance after reaching a Go limit, turn on **Use balance** on the Go subscription page in OpenCode Console. To limit spending to the subscription, turn off **Use balance** and select only the Go connection. Including Console in a connection set can charge the balance from the first request of a new session.

If OpenCode returns HTTP `402`, open [OpenCode Console Billing](https://opencode.ai/docs/console/billing/) to check the workspace balance, credit limit, or overdue invoices.

## OpenRouter

Set `OPENROUTER_API_KEY` in the server environment or `.env`, then configure `config.toml`:

```toml
model = "z-ai/glm-5.3-flash"
connection = "openrouter"
thinking_level = "low"
compaction_mode = "local" # OpenRouter does not support server-side compaction.
web_search = "off" # Native web search is unsupported on this connection.
store = false # OpenRouter requires stateless requests with full history.

[connections.openrouter]
protocol = "responses"
endpoint = "https://openrouter.ai/api/v1"
environment_variable = "OPENROUTER_API_KEY"
```

Supported model IDs include `z-ai/glm-5.3-flash`, `deepseek/deepseek-v4-flash`, `x-ai/grok-build-0.1`, and `anthropic/claude-haiku-5.5`.

## Grok support

There are 2, both semi-official, modes of using your subscription in Grok: CLI Proxy and OAuth API. First emulates the official CLI, used by e.g. OpenClaw. OAuth API is the official path, but does not have a Free Plan.

## Configure connections and roles

Declare connections in the global `config.toml`. Workspace settings, agent roles, and the supervisor can select them by name:

```toml
connection = "codex-1"

[connections.codex-1]
protocol = "chatgpt-codex"

[connections.codex-2]
protocol = "chatgpt-codex"

[connections.api]
protocol = "responses"
endpoint = "https://api.openai.com/v1"
environment_variable = "MY_PROVIDER_KEY"

[connections.grok]
protocol = "grok-oauth-api"

[connections.xai]
protocol = "grok-api-key"
environment_variable = "XAI_API_KEY"

[connections.deepseek]
protocol = "deepseek-api-key"
environment_variable = "DEEPSEEK_API_KEY"

[connections.local]
protocol = "responses"
endpoint = "http://127.0.0.1:8000/v1"

[subagents.worker]
connection = ["codex-1", "codex-2"]
model = "gpt-6.3-astra"

[reviewer]
connection = "api"
```

DeepSeek models accept `thinking_level` values `low`, `high`, `max`, or `none`.

:::tip

Kent won't replace your model just because a connector doesn't offer it, so it's your responsibility to declare a model and settings that are supported by all the connections you use when load-balancing.
i

:::

### Share work across equivalent connections

Set the default or a session-producing role's `connection` to an array of connection names:

```toml
connection = ["account-a", "account-b"]

[connections.account-a]
protocol = "chatgpt-codex"

[connections.account-b]
protocol = "chatgpt-codex"
```

New sessions select the member with the lowest estimated usage over the past week. On resume, Kent uses the saved connection if it still exists. To use a different model or connection in an unlocked session, configure an agent role with that `model` and `connection`, then select it with `/agent`.

To allow automatic switching after the provider confirms allowance or credit exhaustion, include compatible connections for the same model in the agent role's connection set. Set `connection_usage_fallback_seconds = 0` in the global `config.toml` to turn off automatic usage fallback.

`reviewer.connection` is an exclusion - it only accepts one connection. When omitted, the supervisor uses the main session's connection.
