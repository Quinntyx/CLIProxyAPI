# Routing after the fork

The server no longer switches algorithms based on `routing.strategy`. Existing values still parse. Nonpositive credential weights disable selection. Positive weights no longer promise a traffic ratio. Explicit credential priority still groups eligible accounts within a funding class. The SDK still exposes selectors for applications that supply their own policy.

## Before upgrading

Classify API keys in `routing.resources`. Use the credential ID or the provider key, for example `openai-compatible-local`. An ID overrides the provider setting. The server treats unclassified API keys as purchased and ordinary OAuth accounts as subscriptions. OpenRouter always counts as purchased, including a compatibility provider with an `openrouter.ai` base URL.

```yaml
routing:
  session-affinity: true
  session-affinity-subagents: false
  resources:
    openai-compatible-local: subscription
    my-included-credit-key: bundled
  bridges:
    - id: finish-build-17
      session: "codex:build-17"
      attempts: 3
      expires: "2026-01-01T12:00:00Z"
```

The example grant has expired. To authorize a manual prompt or a short continuation, choose a fresh ID, set a deadline and supply the explicit session identity. `Session-Id: build-17` maps to `codex:build-17`. Only grant access on a trusted client boundary. Session IDs identify requests, not people. The proxy cannot tell how close a task is to completion or whether a person typed a message.

The proxy tries subscription capacity before bundled credit and purchased credit last. Model routes retain their configured order within each class. Without a grant, a paid-only request fails with `402`. A grant allows 1–100 executor attempts, **not a dollar amount**. Use a provider spending limit to cap the bill. A failed attempt still counts. Paid duplex streams cannot open multiple turns on a single grant slot. Forks and sessions with parent references cannot inherit a grant.

The proxy claims each slot by creating a directory under `<auth-dir>/.bridges/`. Keep the same absolute auth directory across restarts. Replicas need a shared filesystem with atomic directory creation or they will have separate allowances. Do not clear the directory while a grant is active. Remove expired grants from the config.

## How the server picks an account

A request specifies a model and a minimum speed. An unsupported Fast or Ultrafast request fails instead of running at standard speed. A regular Codex OAuth request can run at Fast when both the weekly and five-hour windows have fresh surplus. Capped accounts and downstream WebSockets skip automatic upgrades. User payload rules still run last. Check for rules that remove or replace `service_tier` or `speed` before enabling Fast in a client.

The router excludes exhausted windows, cooldowns and accounts outside their configured caps. It scores the remaining accounts on quota pressure, account preference and outstanding work. [Burn urgency](burn-deadline-routing.md) contributes to the quota score. A new session draws from accounts close to the best score, using logarithmic weights. Selection records the outstanding request before another draw can run. Streaming requests keep that load until the stream ends.

Enable `session-affinity` to retain a binding across a wider score gap than a new request would accept. By default children make independent draws. A cached WebSocket delta cannot migrate to another account. If the account becomes unavailable, the client needs to replay full context.

## Model discovery

The server starts Codex OAuth discovery alongside its catalog readers. No separate timer or login script is required. Look for `Codex account discovery started` and `refreshed Codex account models` in the logs. A failed refresh keeps the last good account snapshot in memory and retries on the next minute tick. A restart begins with the configured catalog. New logins join on the next tick.

Only native Codex OAuth accounts use the ChatGPT discovery endpoint. Custom base URLs and API keys retain their configured catalogs. Home delegates discovery to the control plane. `--local-model` disables remote Codex discovery.
