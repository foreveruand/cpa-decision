# cpa-decision

A native [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) v8 plugin that
**serves decision (classifier) models through CLIProxyAPI** using the standard
[System One](https://docs.typesafe.ai/api) protocol — the protocol of TypeSafe Jev,
Perplexity Decider, Cloudflare Clef and the other decision models on OpenRouter.
The upstream key stays on the proxy, clients use their ordinary CLIProxyAPI key,
and every call lands in CLIProxyAPI's normal usage statistics.

Free software under the [MIT license](LICENSE): use it, change it and redistribute it,
commercially or not, without asking.

## How a decision call flows

CLIProxyAPI has no `/v1/systemone` route, and plugins cannot add public POST routes.
The plugin therefore claims System One bodies that arrive on `/v1/chat/completions`:

```
client ── POST /v1/systemone {model, state, questions}
            │  (optional: an edge rewrite, e.g. a Cloudflare URL Rewrite rule,
            │   maps /v1/systemone -> /v1/chat/completions; the body is untouched)
            ▼
CLIProxyAPI /v1/chat/completions   ← client key check, request log, usage statistics
            │  model is a configured decision model and the body has `questions`
            ▼
decision plugin (ModelRouter -> own executor)
            │  rewrites `model` to the upstream id, forwards the body as is
            ▼
upstream System One endpoint (default: OpenRouter /api/v1/systemone)
            │  {answers, usage} returned unchanged
            ▼
client receives a standard System One response
```

Behaviour worth knowing:

- Only requests whose model is listed under `models` **and** whose body carries
  `questions` (and no `messages`) are claimed. Chat requests are never touched.
- The router runs on every request, so it reads only the requested model and source
  format; the body is inspected only for a configured decision model on the OpenAI format.
- The response body is passed through unchanged. Its `usage.input_tokens` /
  `output_tokens` are read by CLIProxyAPI's usage parser; failures are recorded too.
- Upstream errors keep their HTTP status (403, 429, ...). The plugin **never fails over
  to another decision model**: a decision must stay attributable to the model that made it.
- No streaming: decision models do not stream. Responses are capped at 4 MiB.

Clients that speak System One with a configurable base URL (for example Pi's built-in
`typesafe-system-one` API) work unchanged once the edge rewrite exists. Without it,
send the System One body to `/v1/chat/completions` directly.

## Configuration

See [`config.example.yaml`](config.example.yaml). All fields live under
`plugins.configs.decision` and are hot-reloaded.

| Field | Default | Meaning |
|---|---|---|
| `enabled` | `true` | Turn the plugin off without unloading it |
| `store.version` | — | Pins the `.so` the host loads (`decision-v<version>.so`) |
| `store.file` | `plugins/cpa-decision-state.json` | Plugin-owned state file; relative to the proxy directory |
| `priority` | — | Host plugin priority (ignored by this plugin) |

Provider, model and alias configuration lives in the **store file**, not in
`config.yaml`, so it can be edited from the browser page without restarting the proxy:

```json
{
  "enabled": true,
  "providers": [
    {"id": "openrouter", "base_url": "https://openrouter.ai/api/v1/systemone",
     "api_key": "sk-or-...", "timeout_seconds": 30, "priority": 10}
  ],
  "models": [
    {"id": "pplx-decider", "provider": "openrouter",
     "upstream_id": "perplexity/pplx-decider-v1.3:free"}
  ],
  "aliases": [
    {"id": "opus", "model": "pplx-decider"}
  ]
}
```

- **Providers**: one entry per upstream System One endpoint. `priority` orders them
  (higher first) for display and sorting; each model pins exactly one provider.
- **Models**: `id` is what clients send; `upstream_id` is what the provider receives
  (`""` forwards the same id). Every model is published under its provider in the
  model catalog.
- **Aliases**: alternate client ids that resolve to a model. Aliases are **not**
  registered in the catalog; key-billing rules therefore match catalog model ids.

### Compatibility with 0.2.x configs

A flat 0.2.x block (`upstream_url`, `api_key`, `timeout_seconds`, `models`) is still
read: on first start it seeds the store file, so an existing deployment keeps working.
Once `store.file` exists it is authoritative and the flat keys are ignored. The 0.1.x
keys `aliases`, `disable_default_aliases` and `provider_preference` remain ignored.

## Management page

The plugin exposes a self-contained page at `/v0/resource/plugins/decision/ui` (linked
from the management UI menu as **Decision models**). It lists and edits providers,
models and aliases and saves them to the store file. Data calls go through
`/v0/management/plugins/decision/...` and need the CLIProxyAPI management key, which
the page asks for once and keeps in the tab's session storage. Upstream API keys are
never sent to the browser: a blank key field keeps the stored value.

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/v0/management/plugins/decision/state` | Read providers/models/aliases (keys hidden) |
| `PUT` | `/v0/management/plugins/decision/state` | Validate and save the whole config |
| `GET` | `/v0/management/plugins/decision/providers` | List providers |
| `GET` | `/v0/management/plugins/decision/models` | List models |
| `GET` | `/v0/management/plugins/decision/aliases` | List aliases |

The plugin's routes avoid `/v0/management/plugins/decision/config` on purpose: that
path belongs to the host (`GET/PUT/PATCH .../plugins/:id/config`), which writes
`plugins.configs.decision` in `config.yaml`. Plugin management routes only run from
the host's catch-all route, so a plugin handler there would never be called.

Saving the store takes effect on the next request. To also refresh the published
**model catalog**, the page then sends `PATCH .../plugins/decision/config` with
`{"config_revision": <counter>}`. The host saves `config.yaml`, reloads it, re-runs
`plugin.reconfigure` and `model.register`, so new models appear in `/v1/models` without
a restart. `config_revision` is declared by the plugin and its value is ignored. If that
reload fails (for example, the host has no management secret configured), the store is
still saved and the page says the catalog needs a manual reload.


## Install

Release builds target Linux amd64. Run this from the CLIProxyAPI directory (the one
containing `config.yaml` and `plugins/`):

```sh
curl -LsSf https://raw.githubusercontent.com/foreveruand/cpa-decision/main/install.sh | sh
```

The script downloads the latest release, verifies its SHA-256, and installs
`plugins/decision-v<version>.so`. Set the same version in the plugin config (or remove
the pin), then restart CLIProxyAPI:

```yaml
plugins:
  configs:
    decision:
      store:
        version: 0.3.0   # must match the installed decision-v<version>.so
```

## Build from source

```sh
make build          # vet + tests + decision.so (cgo, Debian toolchain in Docker)
cp decision.so /path/to/CLIProxyAPI/plugins/decision-v0.3.0.so
```

Then add the `decision` block to `config.yaml`. A new plugin is loaded on the config
hot reload; replacing an already loaded build needs a new versioned file name
(`decision-v<version>.so` plus `store.version`) and a host restart.

## Example call

```sh
curl -s https://<proxy>/v1/chat/completions \
  -H "Authorization: Bearer <client key>" -H "Content-Type: application/json" \
  -d '{"model":"pplx-decider","state":{"prompt":"Plan a zero-downtime split of the scheduling service"},
       "questions":{"tier":{"type":"choice","instructions":"Which model tier fits the task?",
       "criteria":{"simple":"lookup or mechanical step","standard":"routine code",
                   "complex":"architecture or risky migration","review":"independent review"}}}}'
```

## Benchmark

`bench/so-bench.py` scores decision models on 15 labelled software tasks (simple,
standard, complex, review). Results on 2026-11-29, OpenRouter free tier:

| Model | Tier accuracy | p50 latency |
|---|---|---|
| `perplexity/pplx-decider-v1.3:free` | 15/15 | 0.30 s |
| `perplexity/pplx-decider-flash-v1.3:free` | 13/15 | 0.23 s |
| `antdigital/lingdt-decision-fast-1.0:free` | 13/15 | 0.62 s |

## Compatibility

Version 0.3.0. Built against CLIProxyAPI `v8.1.8`, plugin schema 9, C ABI 1. The plugin
uses the `model_router`, `executor`, `model_registrar` and `management_api` capabilities
and makes no host callbacks.

0.3.0 adds multiple providers, provider-priority ordering, model aliases and the
management page. Configuration moved to the plugin-owned store file; a 0.2.x flat config
seeds it on first start. Aliases are routing names only and are not added to the model
catalog, so key-billing rules match catalog model ids. Streaming is still unsupported
and a decision never fails over to another model.
