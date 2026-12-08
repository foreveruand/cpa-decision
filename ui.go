package main

// uiHTML is the plugin page served at /v0/resource/plugins/decision/ui.
// It is fully self-contained: no external scripts, styles or fonts, so the page
// obeys the CSP the handler sends and works on an air-gapped proxy.
const uiHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Decision models</title>
<style>
  :root { color-scheme: light dark; --bg:#ffffff; --fg:#1c1c1e; --muted:#6b7280; --border:#d1d5db; --card:#f9fafb; --accent:#2563eb; --danger:#dc2626; --ok:#059669; }
  @media (prefers-color-scheme: dark) { :root { --bg:#111827; --fg:#f3f4f6; --muted:#9ca3af; --border:#374151; --card:#1f2937; --accent:#60a5fa; --danger:#f87171; --ok:#34d399; } }
  * { box-sizing: border-box; }
  body { margin:0; padding:16px; background:var(--bg); color:var(--fg); font:14px/1.5 system-ui, -apple-system, "Segoe UI", Roboto, sans-serif; }
  h1 { font-size:18px; margin:0 0 4px; }
  h2 { font-size:15px; margin:20px 0 8px; }
  .muted { color:var(--muted); font-size:12px; }
  .bar { display:flex; flex-wrap:wrap; gap:8px; align-items:center; margin:12px 0; }
  .grow { flex:1; min-width:160px; }
  input, select { width:100%; padding:7px 9px; border:1px solid var(--border); border-radius:6px; background:var(--bg); color:var(--fg); font:inherit; }
  input:focus, select:focus { outline:2px solid var(--accent); outline-offset:-1px; }
  input[type="checkbox"] { width:auto; }
  button { padding:7px 14px; border:1px solid var(--border); border-radius:6px; background:var(--card); color:var(--fg); font:inherit; cursor:pointer; }
  button:hover { border-color:var(--accent); }
  button.primary { background:var(--accent); border-color:var(--accent); color:#fff; }
  button.danger { color:var(--danger); }
  .card { border:1px solid var(--border); border-radius:8px; padding:12px; margin:10px 0; background:var(--card); }
  .row { display:grid; grid-template-columns: repeat(auto-fit, minmax(150px, 1fr)); gap:8px; align-items:end; }
  .row > button { justify-self: start; }
  label.field { display:flex; flex-direction:column; gap:3px; font-size:12px; color:var(--muted); }
  .login { display:flex; gap:8px; align-items:end; }
  .login .field { flex:1; }
  .login button { flex:none; }
  .tag { display:inline-block; padding:1px 7px; border-radius:999px; font-size:11px; border:1px solid var(--border); color:var(--muted); }
  .tag.ok { color:var(--ok); border-color:var(--ok); }
  .tag.bad { color:var(--danger); border-color:var(--danger); }
  .msg { padding:9px 12px; border-radius:6px; margin:8px 0; display:none; }
  .msg.show { display:block; }
  .msg.err { background:color-mix(in srgb, var(--danger) 15%, transparent); color:var(--danger); }
  .msg.ok { background:color-mix(in srgb, var(--ok) 15%, transparent); color:var(--ok); }
  table { width:100%; border-collapse:collapse; margin-top:6px; }
  th, td { text-align:left; padding:6px 8px; border-bottom:1px solid var(--border); vertical-align:top; font-size:13px; }
  th { color:var(--muted); font-weight:600; font-size:12px; }
  .hidden { display:none; }
  .stack { display:flex; flex-direction:column; gap:6px; }
</style>
</head>
<body>
<h1>Decision models</h1>
<div class="muted">Providers, models and aliases for the System One decision plugin. Changes are saved to the plugin's own store file and apply on the next request; saving also reloads the host so the published model catalog matches immediately.</div>

<div id="msg" class="msg"></div>

<div class="card">
  <div class="login">
    <label class="field">Management key
      <input id="mgmtKey" type="password" autocomplete="off" placeholder="Paste the CLIProxyAPI management key">
    </label>
    <button id="loadBtn" class="primary">Load</button>
  </div>
  <div class="muted">The key is kept only in this browser tab's session storage. It is sent only to this proxy's management API.</div>
</div>

<div id="editor" class="hidden">
  <div class="bar">
    <label style="display:flex;gap:6px;align-items:center;font-size:13px;"><input id="enabled" type="checkbox"> Plugin enabled</label>
    <span class="grow"></span>
    <button id="reloadBtn">Reload</button>
    <button id="saveBtn" class="primary">Save configuration</button>
  </div>

  <h2>Providers <span class="muted">— priority: higher wins</span></h2>
  <div id="providers"></div>
  <div class="bar"><button id="addProvider">+ Add provider</button></div>

  <h2>Models <span class="muted">— a model may be assigned to several providers; the highest-priority keyed one serves it</span></h2>
  <div id="models"></div>
  <div class="bar"><button id="addModel">+ Add model</button></div>

  <h2>Aliases</h2>
  <div id="aliases"></div>
  <div class="bar"><button id="addAlias">+ Add alias</button></div>
</div>

<script>
"use strict";
const MGMT = "/v0/management/plugins/decision";
// The plugin endpoints avoid /config: the host owns PUT/GET
// /v0/management/plugins/<id>/config and would store our payload in config.yaml.
const STATE_PATH = "/state";
const KEY_STORE = "cpa-decision-mgmt-key";
const state = { enabled: true, providers: [], models: [], aliases: [] };

const $ = (id) => document.getElementById(id);
const el = (tag, cls, text) => { const n = document.createElement(tag); if (cls) n.className = cls; if (text != null) n.textContent = text; return n; };

function message(kind, text) {
  const box = $("msg");
  box.className = "msg show " + kind;
  box.textContent = text;
  if (kind === "ok") setTimeout(() => { box.className = "msg"; }, 4000);
}

function managementKey() { return sessionStorage.getItem(KEY_STORE) || ""; }

async function api(method, path, body) {
  const headers = { "Authorization": "Bearer " + managementKey() };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const resp = await fetch(MGMT + path, { method, headers, cache: "no-store", body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await resp.text();
  let payload = null;
  if (text) { try { payload = JSON.parse(text); } catch (_) { payload = null; } }
  if (!resp.ok) {
    const detail = payload && payload.error && (payload.error.message || payload.error);
    throw new Error(detail ? (typeof detail === "string" ? detail : JSON.stringify(detail)) : "Request failed (" + resp.status + ")");
  }
  return payload;
}

function blankProvider() { return { id: "", base_url: "", api_key: "", timeout_seconds: 30, priority: 0 }; }
function blankModel() { return { id: "", provider: state.providers[0] ? state.providers[0].id : "", upstream_id: "" }; }
function blankAlias() { return { id: "", model: state.models[0] ? state.models[0].id : "" }; }

function field(labelText, control) {
  const wrap = el("label", "field");
  wrap.appendChild(el("span", null, labelText));
  wrap.appendChild(control);
  return wrap;
}

function textInput(value, placeholder, oninput) {
  const input = el("input");
  input.value = value == null ? "" : value;
  if (placeholder) input.placeholder = placeholder;
  input.addEventListener("input", () => oninput(input.value));
  return input;
}

function numberInput(value, onchange) {
  const input = el("input");
  input.type = "number";
  input.value = value == null ? 0 : value;
  input.addEventListener("change", () => onchange(Number(input.value) || 0));
  return input;
}

function renderProviders() {
  const host = $("providers");
  host.textContent = "";
  if (!state.providers.length) { host.appendChild(el("div", "muted", "No providers yet. Add one before adding models.")); return; }
  state.providers.forEach((p, index) => {
    const card = el("div", "card");
    const row = el("div", "row");
    row.appendChild(field("ID", textInput(p.id, "openrouter", (v) => {
      const old = p.id; p.id = v.trim();
      state.models.forEach((m) => { if (m.provider === old) m.provider = p.id; });
    })));
    row.appendChild(field("Base URL", textInput(p.base_url, "https://openrouter.ai/api/v1/systemone", (v) => { p.base_url = v.trim(); })));
    row.appendChild(field("API key", (() => {
      const input = el("input");
      input.type = "password";
      input.placeholder = p.has_api_key ? "Set — leave blank to keep" : "sk-...";
      input.addEventListener("input", () => { p.api_key = input.value; });
      return input;
    })()));
    row.appendChild(field("Timeout (s)", numberInput(p.timeout_seconds, (v) => { p.timeout_seconds = v; })));
    row.appendChild(field("Priority", numberInput(p.priority, (v) => { p.priority = v; })));
    const remove = el("button", "danger", "Remove");
    remove.addEventListener("click", () => {
      state.providers.splice(index, 1);
      state.models = state.models.filter((m) => state.providers.some((x) => x.id === m.provider));
      renderAll();
    });
    row.appendChild(remove);
    card.appendChild(row);
    if (p.has_api_key) { const t = el("span", "tag ok", "key set"); t.style.marginTop = "8px"; card.appendChild(t); }
    host.appendChild(card);
  });
}

// models are grouped by model id: one card per id with a checkbox per provider, so
// one model can be declared on several providers and priority decides which serves it.
function groupedModels() {
  const groups = [];
  const byID = new Map();
  state.models.forEach((m) => {
    if (!byID.has(m.id)) {
      const group = { id: m.id, upstream_id: m.upstream_id, providers: new Set() };
      byID.set(m.id, group);
      groups.push(group);
    }
    const group = byID.get(m.id);
    if (!group.upstream_id && m.upstream_id) group.upstream_id = m.upstream_id;
    group.providers.add(m.provider);
  });
  return groups;
}

function renderModels() {
  const host = $("models");
  host.textContent = "";
  const groups = groupedModels();
  if (!groups.length) { host.appendChild(el("div", "muted", "No decision models yet.")); return; }
  groups.forEach((group, index) => {
    const card = el("div", "card");
    const row = el("div", "row");
    row.appendChild(field("Model id (client)", textInput(group.id, "pplx-decider", (v) => {
      const old = group.id; group.id = v.trim();
      state.models.forEach((m) => { if (m.id === old) m.id = group.id; });
      state.aliases.forEach((a) => { if (a.model === old) a.model = group.id; });
    })));
    row.appendChild(field("Upstream id", textInput(group.upstream_id, "empty = same as model id", (v) => {
      group.upstream_id = v.trim();
      state.models.forEach((m) => { if (m.id === group.id) m.upstream_id = group.upstream_id; });
    })));
    const remove = el("button", "danger", "Remove");
    remove.addEventListener("click", () => {
      state.models = state.models.filter((m) => m.id !== group.id);
      state.aliases = state.aliases.filter((a) => state.models.some((x) => x.id === a.model));
      renderAll();
    });
    row.appendChild(remove);
    card.appendChild(row);

    const providers = el("div", "stack");
    providers.style.marginTop = "8px";
    providers.appendChild(el("div", "muted", "Providers (checked = can serve this model):"));
    state.providers.forEach((p) => {
      const label = el("label", "field");
      label.style.flexDirection = "row";
      label.style.alignItems = "center";
      label.style.gap = "8px";
      const check = el("input");
      check.type = "checkbox";
      check.checked = group.providers.has(p.id);
      check.addEventListener("change", () => {
        if (check.checked) {
          if (!group.providers.has(p.id)) group.providers.add(p.id);
          if (!state.models.some((m) => m.id === group.id && m.provider === p.id)) {
            state.models.push({ id: group.id, provider: p.id, upstream_id: group.upstream_id });
          }
        } else {
          group.providers.delete(p.id);
          state.models = state.models.filter((m) => !(m.id === group.id && m.provider === p.id));
        }
      });
      const text = el("span", null, (p.id || "(unnamed)") + " (priority " + (p.priority || 0) + ")");
      text.style.color = "var(--fg)";
      label.appendChild(check);
      label.appendChild(text);
      providers.appendChild(label);
    });
    card.appendChild(providers);
    host.appendChild(card);
  });
}

function renderAliases() {
  const host = $("aliases");
  host.textContent = "";
  if (!state.aliases.length) { host.appendChild(el("div", "muted", "No aliases. Aliases are routing names; they are not added to the model catalog.")); return; }
  state.aliases.forEach((a, index) => {
    const card = el("div", "card");
    const row = el("div", "row");
    row.appendChild(field("Alias (client)", textInput(a.id, "opus", (v) => { a.id = v.trim(); })));
    row.appendChild(field("Target model", (() => {
      const select = el("select");
      state.models.forEach((m) => { const opt = el("option", null, m.id || "(unnamed)"); opt.value = m.id; if (m.id === a.model) opt.selected = true; select.appendChild(opt); });
      select.addEventListener("change", () => { a.model = select.value; });
      return select;
    })()));
    const remove = el("button", "danger", "Remove");
    remove.addEventListener("click", () => { state.aliases.splice(index, 1); renderAll(); });
    row.appendChild(remove);
    card.appendChild(row);
    host.appendChild(card);
  });
}

function renderAll() {
  $("enabled").checked = !!state.enabled;
  renderProviders();
  renderModels();
  renderAliases();
}

// toPayload builds the PUT body. Stored API keys never reach the browser, so a
// provider whose key field is left blank omits api_key and the server keeps the
// stored value; a typed key replaces it.
function toPayload() {
  return {
    enabled: !!state.enabled,
    providers: state.providers.map((p) => {
      const item = { id: p.id, base_url: p.base_url, timeout_seconds: Number(p.timeout_seconds) || 30, priority: Number(p.priority) || 0 };
      const key = (p.api_key || "").trim();
      if (key) item.api_key = key;
      return item;
    }),
    models: state.models.map((m) => ({ id: m.id, provider: m.provider, upstream_id: m.upstream_id })),
    aliases: state.aliases.map((a) => ({ id: a.id, model: a.model })),
  };
}

async function load() {
  const payload = await api("GET", STATE_PATH);
  const cfg = payload.config || payload;
  let storeError = false;
  if (payload.store_error) {
    storeError = true;
    const where = payload.store_error.recovered_to ? " The damaged file was kept at " + payload.store_error.recovered_to + "." : "";
    message("err", "The store file could not be read and defaults were loaded: " + payload.store_error.message + where);
  }
  state.enabled = !!cfg.enabled;
  state.providers = (cfg.providers || []).map((p) => ({ id: p.id || "", base_url: p.base_url || "", api_key: "", has_api_key: !!p.has_api_key, timeout_seconds: p.timeout_seconds || 30, priority: p.priority || 0 }));
  state.models = (cfg.models || []).map((m) => ({ id: m.id || "", provider: m.provider || "", upstream_id: m.upstream_id || "" }));
  state.aliases = (cfg.aliases || []).map((a) => ({ id: a.id || "", model: a.model || "" }));
  renderAll();
  $("editor").classList.remove("hidden");
  return storeError;
}

// save writes the store, then bumps a host-owned counter in plugins.configs.decision.
// The host saves config.yaml and reloads it; that reload re-runs plugin.reconfigure
// and model.register, so the model catalog picks up the new store without a restart.
// The plugin declares config_revision but ignores its value.
async function save() {
  const payload = toPayload();
  await api("PUT", STATE_PATH, payload);
  let reloadFailed = false;
  try {
    // /config here is the host's own plugin config route, not ours.
    await api("PATCH", "/config", { config_revision: Date.now() });
  } catch (error) {
    reloadFailed = true;
  }
  if (!(await load())) {
    message(reloadFailed ? "err" : "ok", reloadFailed
      ? "Configuration saved. The model catalog could not be refreshed; reload the proxy to publish it."
      : "Configuration saved and the model catalog refreshed.");
  }
}

$("loadBtn").addEventListener("click", async () => {
  const key = $("mgmtKey").value.trim();
  if (!key) { message("err", "Enter the management key first."); return; }
  sessionStorage.setItem(KEY_STORE, key);
  try { if (!(await load())) message("ok", "Configuration loaded."); }
  catch (error) { message("err", error.message); }
});
$("reloadBtn").addEventListener("click", async () => { try { if (!(await load())) message("ok", "Reloaded."); } catch (error) { message("err", error.message); } });
$("saveBtn").addEventListener("click", async () => { try { await save(); } catch (error) { message("err", error.message); } });
$("enabled").addEventListener("change", () => { state.enabled = $("enabled").checked; });
$("addProvider").addEventListener("click", () => { state.providers.push(blankProvider()); renderAll(); });
$("addModel").addEventListener("click", () => { state.models.push(blankModel()); renderAll(); });
$("addAlias").addEventListener("click", () => { state.aliases.push(blankAlias()); renderAll(); });

$("mgmtKey").value = managementKey();
if (managementKey()) { load().then((bad) => { if (!bad) message("ok", "Configuration loaded."); }).catch((error) => message("err", error.message)); }
</script>
</body>
</html>
`
