# Routing after the fork

The server no longer switches algorithms based on `routing.strategy`. Existing values still parse. Nonpositive credential weights disable selection. Positive weights no longer promise a traffic ratio. Explicit credential priority still groups eligible accounts within a funding class. The SDK still exposes selectors for applications that supply their own policy.

## Paid requests and failover

Classify API keys in `routing.resources`. Use the credential ID or the provider key, for example `openai-compatible-local`. An ID overrides the provider setting. The server treats unclassified API keys as purchased and ordinary OAuth accounts as subscriptions. OpenRouter always counts as purchased, including a compatibility provider with an `openrouter.ai` base URL.

```yaml
routing:
  session-affinity: true
  session-affinity-subagents: false
  resources:
    openai-compatible-local: subscription
    my-included-credit-key: bundled
    openai-compatible-openrouter: purchased
```

Request a paid-only model or tier directly. For example, `deepseek-v4.1-flash:ultrafast` selects Fireworks through OpenRouter. The server checks which credentials support the requested model and tier before it considers cooldowns or quota. If any included credential qualifies, the proxy tries subscriptions and then bundled credit. It returns an error when they run out. It never adds a purchased fallback to that request.

For two minutes after an included request fails, the proxy returns HTTP 402 if a client resends the same turn to a paid endpoint. A new turn can use paid capacity immediately. The proxy matches the caller, session (including `X-Opencode-Session` and `Session-Id`), and a fingerprint of the last turn. Without a session ID it uses the caller and turn fingerprint. A manual replay of the same turn can match too. A client that changes the session or rewrites the prompt can evade this check.

Each proxy process keeps up to 4,096 fingerprints in memory. Restarting clears them. The retry check does not limit what direct paid requests can spend.

## How the server picks an account

A request specifies a model and a minimum speed. An unsupported Fast or Ultrafast request fails instead of running at standard speed. A regular Codex OAuth request can run at Fast when both the weekly and five-hour windows have fresh surplus. Capped accounts and downstream WebSockets skip automatic upgrades. User payload rules still run last. Check for rules that remove or replace `service_tier` or `speed` before enabling Fast in a client.

The router excludes exhausted windows, cooldowns and accounts outside their configured caps. It scores the remaining accounts on quota pressure, account preference and outstanding work. [Burn urgency](burn-deadline-routing.md) contributes to the quota score. A new session draws from accounts close to the best score, using logarithmic weights. Selection records the outstanding request before another draw can run. Streaming requests keep that load until the stream ends.

Enable `session-affinity` to retain a binding across a wider score gap than a new request would accept. By default children make independent draws. A cached WebSocket delta cannot migrate to another account. If the account becomes unavailable, the client needs to replay full context.

## Model discovery

The server starts Codex OAuth discovery alongside its catalog readers. No separate timer or login script is required. Look for `Codex account discovery started` and `refreshed Codex account models` in the logs. A failed refresh keeps the last good account snapshot in memory and retries on the next minute tick. A restart begins with the configured catalog. New logins join on the next tick.

Only native Codex OAuth accounts use the ChatGPT discovery endpoint. Custom base URLs and API keys retain their configured catalogs. Home delegates discovery to the control plane. `--local-model` disables remote Codex discovery.
