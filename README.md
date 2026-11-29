# cpa-decision

A native [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) v8 plugin that does two things:

1. **Serves decision (classifier) models through CLIProxyAPI** using the standard
   [System One](https://docs.typesafe.ai/api) protocol — the protocol of TypeSafe Jev,
   Perplexity Decider, Cloudflare Clef and the other decision models on OpenRouter.
   The upstream key stays on the proxy, clients use their ordinary CLIProxyAPI key,
   and every call lands in CLIProxyAPI's normal usage statistics.
2. **Resolves model family aliases** — `opus`, `sonnet`, `haiku`, `fable`, `gpt-astra`,
   `gpt-sol`, `gpt-terra`, `gpt-luna` — to the newest model currently registered, so
   clients never hard-code a version that will be retired.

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
- The response body is passed through unchanged. Its `usage.input_tokens` /
  `output_tokens` are read by CLIProxyAPI's usage parser; failures are recorded too.
- Upstream errors keep their HTTP status (403, 429, ...). The plugin **never fails over
  to another decision model**: a decision must stay attributable to the model that made it.
- No streaming: decision models do not stream. Responses are capped at 4 MiB.

Clients that speak System One with a configurable base URL (for example Pi's built-in
`typesafe-system-one` API) work unchanged once the edge rewrite exists. Without it,
send the System One body to `/v1/chat/completions` directly.

## How aliases resolve

On a request for an alias the plugin reads the registered models of all credentials
(`host.auth.models`, cached for one minute), keeps the ids matching the alias pattern,
and picks the highest version. Patterns are anchored, so variants such as
`claude-opus-5-5-thinking` or `gpt-6.2-sol-mini` never shadow the base model. On equal
versions `provider_preference` decides. The request is then routed through the normal
provider path — priorities, session affinity and quota handling all still apply.

| Alias | Pattern | Example result |
|---|---|---|
| `opus` | `^claude-opus-(\d+)(?:-(\d+))?$` | `claude-opus-5-5` |
| `sonnet` | `^claude-sonnet-(\d+)(?:-(\d+))?$` | `claude-sonnet-5-5` |
| `haiku` | `^claude-haiku-(\d+)(?:-(\d+))?$` | `claude-haiku-5-5` |
| `fable` | `^claude-fable-(\d+)(?:-(\d+))?$` | `claude-fable-5-2` |
| `gpt-astra` | `^gpt-(\d+)(?:\.(\d+))?-astra$` | `gpt-6.2-astra` |
| `gpt-sol` | `^gpt-(\d+)(?:\.(\d+))?-sol$` | `gpt-6.2-sol` |
| `gpt-terra` | `^gpt-(\d+)(?:\.(\d+))?-terra$` | `gpt-6.1-terra` |
| `gpt-luna` | `^gpt-(\d+)(?:\.(\d+))?-luna$` | `gpt-6-luna` |

Aliases are matched case-insensitively. A concrete model id is never treated as an alias.

## Configuration

See [`config.example.yaml`](config.example.yaml). All fields live under
`plugins.configs.decision` and are hot-reloaded.

| Field | Default | Meaning |
|---|---|---|
| `enabled` | `true` | Turn the plugin off without unloading it |
| `upstream_url` | OpenRouter `/api/v1/systemone` | Any System One endpoint |
| `api_key` | — | Upstream key |
| `timeout_seconds` | `30` | Upstream timeout |
| `models` | — | Decision models: client id → upstream id (`""` = same) |
| `aliases` | built-ins | Extra or overriding aliases; an empty pattern disables one |
| `disable_default_aliases` | `false` | Drop all built-in aliases |
| `provider_preference` | `[claude, codex]` | Tie-break between providers |

## Build and install

```sh
make build          # vet + tests + decision.so (cgo, Debian toolchain in Docker)
cp decision.so /path/to/CLIProxyAPI/plugins/decision-v0.1.0.so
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

Built against CLIProxyAPI `v8.1.8`, plugin schema 6, C ABI 1. The plugin uses the
`model_router` and `executor` capabilities and the `host.auth.models` callback.
