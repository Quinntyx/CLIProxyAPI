# v8 Management API

The base path is `/v8/management`. Configuration endpoints follow the structure in
[config.example.yaml](../config.example.yaml); operational endpoints are grouped
by function. The existing `/v0/management` API remains supported. Its reference is
available in the [management API guide](https://help.router-for.me/management/api).

## Access

The v8 endpoints use the same management key and remote-access policy as v0.
Send `Authorization: Bearer <management-key>` or `X-Management-Key: <management-key>`.
OAuth callbacks validate a pending login state and do not require a management-key
header. Home mode disables local management endpoints for both versions.

## Configuration endpoints

All paths below are relative to `/v8/management`.

| Path | Methods | Description |
| --- | --- | --- |
| `/config` | GET, PUT, PATCH | Read, replace, or merge the complete configuration as JSON. |
| `/config.yaml` | GET, PUT | Read or replace the complete configuration as YAML. |
| `/config/<section>/<field>` | GET, PUT, PATCH, DELETE | Read or modify a section or field using its path in the v8 tree. |

GET renders the persisted configuration in the v8 layout without migrating the
file or adding omitted runtime defaults. Successful v8 configuration writes save
the latest layout; reads and rejected writes leave the file unchanged.
Historical v8 paths and request bodies remain accepted as aliases.

JSON writes accept the value directly, without a `{ "value": ... }` envelope.
PUT replaces its target. PATCH merges objects and replaces lists and scalars.
Scalar field updates retain existing comments; complete replacements use the submitted document.
DELETE removes a field. Paths identify mapping keys, not array indexes; replace
an entire list to change its entries. Optional per-key `null` overrides inherit
the corresponding group value. Legacy field names are rejected by v8 writes.

| Example path | Value or purpose |
| --- | --- |
| `/config/access/api-keys` | Client authentication keys, for example `["client-key"]`. |
| `/config/api-keys` | All upstream provider groups. |
| `/config/api-keys/codex` | Codex upstream groups. |
| `/config/client/codex/optimize-multi-agent-v2` | Boolean, default `false`; applies to Codex clients across OAuth and API-key routes. |
| `/config/observability/logs/debug` | A boolean, for example `true`. |
| `/config/routing/retry/request-retry` | A number, for example `0`. |
| `/config/plugins/configs/<id>` | A plugin configuration object. |

For example, `PATCH /v8/management/config` with this body disables additional
request retries while preserving other settings:

```json
{
  "routing": {
    "retry": {
      "request-retry": 0
    }
  }
}
```

JSON reads omit TURN usernames and credentials under
`oauth.providers.codex.live-media-relay.ice-servers`; YAML reads include them.
The Home-owned revision fields
`credentials.concurrency.lifecycle-config-revision`,
`credentials.concurrency.observation-barrier-revision`, and `plugins.auth-revision`
cannot be changed through these endpoints.

### Codex multi-agent configuration migration

`client.codex.optimize-multi-agent-v2` is the sole runtime setting. Loading older
YAML accepts `providers.codex.optimize-multi-agent-v2`,
`oauth.providers.codex.optimize-multi-agent-v2`, and the flat
`codex.optimize-multi-agent-v2` path. The client path always wins conflicts,
including explicit `false` or `null`. If it is absent, the historical OAuth path
wins over `providers`, which wins over the flat path.

These aliases now have client-wide semantics, not OAuth-only scope. Loading does
not rewrite legacy-only settings; normalization removes aliases conflicting with
the client path. A successful v8 write migrates the aliases while preserving their
comments. Historical API paths remain usable. Home configuration publishers
need matching client schema support before emitting the new path; older YAML
payloads remain readable.

## Operational endpoints

All paths below are relative to `/v8/management`. Request and response bodies
retain the corresponding business operation's fields.

| Path | Methods | Description |
| --- | --- | --- |
| `/config/upstream/<provider>` | GET, PUT, PATCH, DELETE | Manage shared provider settings. |
| `/providers` | GET | List configured upstream providers. |
| `/providers/<id>/usage` | GET | Get normalized subscription usage for one provider. |
| `/models` | GET | List the exposed model catalog, including model routes. |
| `/server/latest-version` | GET | Get latest release information. |
| `/requests/api-call` | POST | Make an authenticated upstream call. |
| `/routing/cooldown/reset` | POST | Clear credential cooldown. |
| `/routing/model-definitions/<channel>` | GET | Get model definitions. |
| `/observability/logs` | GET, DELETE | Read or clear application logs. |
| `/observability/logs/errors` | GET | List error-log files. |
| `/observability/logs/errors/<name>` | GET | Download an error-log file. |
| `/observability/logs/requests/<id>` | GET | Get a request log. |
| `/observability/usage/api-keys` | GET | Get API-key usage. |
| `/observability/usage/queue` | GET | Get queued usage events. |
| `/credentials` | GET, POST, DELETE | List, upload, or delete credential files. |
| `/credentials/models` | GET | Get credential models. |
| `/credentials/download` | GET | Download a credential file. |
| `/credentials/status` | PATCH | Change credential status. |
| `/credentials/fields` | PATCH | Change credential fields. |
| `/credentials/refresh` | POST | Refresh credentials. |
| `/oauth/import?provider=vertex` | POST | Import a Vertex service account using a multipart `file` upload. |
| `/oauth/auth-url?provider=<provider>` | GET | Start built-in or plugin OAuth. |
| `/oauth/status?state=<state>` | GET | Get login status. |
| `/oauth/session?state=<state>` | DELETE | Cancel a login session. |
| `/oauth/callback` | GET, POST | Submit an OAuth callback. |
| `/plugins` | GET | List installed plugins. |
| `/plugins/<id>` | DELETE | Delete a plugin. |
| `/plugins/store` | GET | List the plugin store. |
| `/plugins/store/<id>/install` | POST | Install or update a plugin. |
| `/plugins/<id>/quota` | GET, POST, DELETE | Read, fetch, or reset plugin quota. |

## Providers, usage, and models

`GET /v8/management/providers` lists configured OpenAI-compatible providers and
every built-in or plugin provider with registered credentials. Credentials are
never returned.

```json
{"providers":[{"id":"mistral","name":"mistral","disabled":false,"model_ids":["deepseek-v4.1-flash"],"usage_supported":true}]}
```

`id` is the stable provider id: the lower-cased `openai-compatibility` name or the
built-in provider key (for example `codex`). It is also the `provider` value of a
model-route target. `model_ids` are exposed proxy model ids served by the provider,
including model-route aliases with a target on it. `usage_supported` means a usage
adapter exists, not that the credential is valid.

`GET /v8/management/providers/<id>/usage` reports each credential separately.
Unknown providers return 404.

```json
{"provider_id":"mistral","accounts":[{"id":"1a2b3c4d5e6f7a8b","status":"ok","plan":"Pro","checked_at":"2026-11-14T03:00:00Z","windows":[{"id":"vibe","label":"Vibe","used_percent":40,"used":8,"limit":20,"remaining":12,"unit":"eur","resets_at":"2026-12-01T00:00:00Z"},{"id":"api","label":"API","used":3.75,"remaining":11.25,"unit":"usd","resets_at":"2026-12-01T00:00:00Z"}]}]}
```

Account `status` is `ok`, `unsupported`, `unavailable`, or `error`; failed or
unsupported accounts have empty `windows` and a short `error`. One account's
failure does not affect the others. Window values the vendor does not report are
omitted rather than shown as zero or unlimited. Currency amounts are money in
`unit`, not tokens.

A window with `used_percent` or a positive `limit` is an allowance. A window with
only `used` and/or `remaining` in a currency `unit` is a plain money amount with no
allowance, such as OpenRouter key spend when the key has no limit. OpenRouter
`credits` is a prepaid balance: `used` is total spend and `remaining` is the
balance still available, with no `limit` or `used_percent`. The Mistral `api`
budget is likewise reported as money: `used` and `remaining` with `resets_at`, and
no `limit` or `used_percent`, while `vibe` stays an allowance. If Mistral omits the
budget size or the usage percentage there is no amount to compute, and the `api`
window keeps whichever of `limit` or `used_percent` was reported. For an OpenRouter key
with a limit, `used` is the spend counted against that limit
(`limit - limit_remaining`) when `limit_remaining` is reported, because a key
limit may reset periodically; otherwise it stays the key's all-time spend.

| Provider | Source | Windows |
| --- | --- | --- |
| Mistral (`api.mistral.ai`) | `<base-url>/billing/budget`, `/billing/subscription` | `vibe`, `api` |
| OpenCode Go (`opencode.ai/zen/go`) | `<base-url>/usage` | `rolling`, `weekly`, `monthly` |
| OpenRouter (`openrouter.ai`) | `<base-url>/key`, `/credits` when the key may read it | `key`, `key-daily`, `key-weekly`, `key-monthly`, `credits` |
| Codex, Claude | Passive quota headers from earlier responses; no polling | `five-hour`, `weekly` |

OpenAI-compatible adapters are selected by base-url host, or by the provider names
`mistral`, `opencode-go`, and `openrouter` for proxied endpoints. They only call
the provider's own configured base URL with its own key. Other providers report
`unsupported`. Subscription usage is separate from proxy token accounting under
`/observability/usage`.

`GET /v8/management/models` returns the same catalog as `/v1/models` in OpenAI
list form, without requiring a client API key.

### Model routes

`model-routes` (see [config.example.yaml](../config.example.yaml)) exposes an alias
backed by an ordered list of provider/model targets, which may be unrelated models.
Targets are tried in order with each provider's own credentials, retries, and
cooldowns. Credential, quota, availability, and upstream errors move to the next
target; caller request errors and cancellation stop. A streamed response that has
produced output is never switched. Responses, usage records, and payload rules keep
the alias, without a speed tier suffix, as the requested model, and the alias appears
in model catalogs while one of its targets is available. Target `params` are applied before `requests.payload`
rules on OpenAI-compatible providers.

### Service tiers

A model entry in `/v1/models` and `GET /v8/management/models` lists the speed tiers
it supports in `service_tiers`, and has no `service_tiers` field when it has none:

```json
{"id": "deepseek-v4.1-flash", "object": "model", "owned_by": "mistral",
 "service_tiers": [{"id": "fast", "name": "Fast"}, {"id": "ultrafast", "name": "Ultrafast"}]}
```

Each tier is `{"id", "name", "description"?}`. Codex models list the tiers of the
Codex client catalog (`priority`, plus `ultrafast` where the catalog offers it) when
Codex is the only provider serving them. Claude models with fast mode list `fast`.
A route alias `X` lists `fast` while a route `X:fast` is also configured and has an
available target. A paired `X:fast` alias, or `X:ultrafast`, is left out of both
lists, and of the Codex client catalog, and stays routable. The Codex client
catalog lists the same tiers for `X`. An `X:fast` route without an `X` route is an
ordinary alias.

A request asks for a tier either way:

- slug: `"model": "X:fast"` or `"X:ultrafast"`;
- body: `service_tier` `fast` or `priority` (Fast), `ultrafast`, or Anthropic
  `speed: "fast"`. `default`, `auto`, `flex` or no field mean no speed tier.

When both are present and disagree, the slug wins. A provider's own model ID
ending in `:fast` or `:ultrafast` remains a literal ID, as does an unpaired route.
Plugin model routers see the original request. Their chosen target runs with
the resolved model and tier.

The [example configuration](../config.example.yaml) offers two speed tiers for DeepSeek V4.1 Flash.

- Request `deepseek-v4.1-flash:fast` or set `"service_tier": "fast"` on
  `deepseek-v4.1-flash`. The `opencode-go` provider maps the Fast alias to
  [OpenCode Go’s `deepseek-v4.1-flash-fast` model](https://opencode.ai/zen/go/v1/models).
  The model ID selects Fast, so the proxy omits `service_tier` and `speed` upstream.
- Request `deepseek-v4.1-flash:ultrafast` or set `"service_tier": "ultrafast"`.
  The proxy sends `deepseek/deepseek-v4.1-flash-1214` to OpenRouter with
  `service_tier` set to `ultrafast`. It restricts `provider.only` and
  `provider.order` to `fireworks/ultrafast` and disables provider fallback.

The server tries subscription capacity before bundled credit. It uses purchased
credit only when the requested model and tier have no included target.
Within each class it tries `X:<tier>` before `X`. A base target must support
the requested speed. See [routing](reset-pressure-routing.md) for retry
protection and automatic upgrades.
Routed requests never carry the client's `speed`, or a `service_tier` that names a
tier, to a target; a Codex target keeps a non-tier value such as `flex`. Each
executor writes the tier in its upstream's form: Codex receives
`service_tier: "priority"`, or `"ultrafast"` where its catalog lists it. Claude
models with fast mode receive `speed: "fast"`. Without a tier, native Messages
bodies go out as sent, and translated ones lose a `service_tier` Anthropic does not
accept. For OpenAI-compatible targets, the proxy strips client tier fields on
routed requests. A target can declare its upstream tier in `params.service_tier`.
The executor applies those parameters before user payload rules. Direct requests
keep the client's fields. Token counting drops the tier.
On a Responses websocket each follow-up turn is read with its own or its
inherited model and gets its own tier; a turn that dispatches to a different route
target than the open upstream connection is replayed. Responses, usage
records and payload rules see the base model `X`; a payload rule for a tier route's
traffic matches that route's target model. Usage records the client's
`service_tier` value when it names the tier, otherwise the canonical tier (`fast`,
`ultrafast`). With Home enabled, CLIProxyAPIHome owns routing and catalogs, and requests pass
through without tier resolution.

## OAuth

The login URL is shared by all providers. Set the required `provider` query
parameter to `claude`, `codex`, `antigravity`, `kimi`, `kimi-ai`, `xai`, `devin`,
`meta`, or a registered plugin provider ID. For example:

```http
GET /v8/management/oauth/auth-url?provider=codex
Authorization: Bearer <management-key>
```

Keep any provider-specific login parameters in the query string. The login
response includes the authorization URL and a session `state`. Use that state
for status queries and cancellation.

Callbacks accept `provider`, `state`, `code`, and `error` as GET query parameters
or POST JSON fields. POST also accepts `redirect_url` containing the complete
callback URL. If `provider` is omitted, it is inferred from the pending state;
an explicit provider must match that state. Poll until the status is `ok` or
`error`; `wait` means the login is still pending. Callback acceptance alone does
not mean credential exchange and persistence have completed.

Import uses `POST /v8/management/oauth/import?provider=vertex`. The `provider`
query parameter is required; Vertex is currently the supported import provider.

## v0 compatibility

The `/v0/management` endpoints keep their original paths and payloads, including
provider-specific OAuth login URLs, callbacks, status queries, and cancellation.
For example, `GET /v0/management/codex-auth-url` and
`GET /v8/management/oauth/auth-url?provider=codex` start the same login flow.

Legacy flat configuration endpoints such as `/debug`, `/request-retry`, and
`/codex-api-key` exist under `/v0/management` only.
`/v0/management/api-keys` continues to manage client authentication keys; the v8
equivalent is `/v8/management/config/access/api-keys`.

Legacy-only configuration files keep their layout until a successful v8
configuration write. When both layouts specify a field, the new field takes
precedence and its legacy equivalent is removed. V0 setters keep legacy-only
files in their original layout; existing v8 files are saved in the latest v8
layout. `PUT /v0/management/config.yaml` still replaces the complete file and
accepts legacy, new, or mixed layouts, normalizing v8 documents on save.

Plugin OAuth uses the shared v8 login endpoint. Other plugin-defined HTTP
extensions retain their declared `/v0/management` routes.
