// agentctl dashboard. No dependencies; every piece of agent-supplied text is
// inserted with textContent, never as HTML (transcripts are untrusted input).
"use strict";

const $ = (id) => document.getElementById(id);
const FEED_MAX = 1500;

const ui = {
  state: null,
  selected: null,
  feed: [],
  feedPaused: false,
  feedScoped: false,
  token: null,
};

// ---- token ---------------------------------------------------------------
function loadToken() {
  const m = /(?:^#|&)token=([0-9a-f]{32,})/.exec(location.hash);
  if (m) {
    try { localStorage.setItem("agentctl.token", m[1]); } catch (_) { /* storage disabled */ }
    history.replaceState(null, "", location.pathname);
    return m[1];
  }
  try { return localStorage.getItem("agentctl.token"); } catch (_) { return null; }
}

// ---- DOM helper ----------------------------------------------------------
function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === "class") el.className = v;
    else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v === true ? "" : String(v));
  }
  for (const kid of kids.flat()) {
    if (kid == null || kid === false) continue;
    el.append(kid instanceof Node ? kid : document.createTextNode(String(kid)));
  }
  return el;
}

// ---- formatting ----------------------------------------------------------
const fmtInt = (n) => (n || 0).toLocaleString("en-US");
function fmtTok(n) {
  if (!n) return "0";
  if (n >= 1e9) return (n / 1e9).toFixed(2) + "B";
  if (n >= 1e6) return (n / 1e6).toFixed(2) + "M";
  if (n >= 1e3) return (n / 1e3).toFixed(1) + "k";
  return String(n);
}
const fmtUSD = (v) => "$" + (v || 0).toFixed(v >= 100 ? 0 : 2);
function fmtBytes(b) {
  if (!b) return "—";
  const u = ["B", "K", "M", "G"]; let i = 0;
  while (b >= 1024 && i < u.length - 1) { b /= 1024; i++; }
  return b.toFixed(i >= 2 ? 1 : 0) + u[i];
}
function fmtDur(ms) {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return s + "s";
  const m = Math.floor(s / 60);
  if (m < 60) return m + "m";
  const hh = Math.floor(m / 60);
  if (hh < 48) return hh + "h" + String(m % 60).padStart(2, "0");
  return Math.floor(hh / 24) + "d";
}
const ago = (t) => (t && !t.startsWith("0001")) ? fmtDur(Date.now() - Date.parse(t)) + " ago" : "—";
const clock = (t) => new Date(t).toLocaleTimeString("en-GB", { hour12: false });
const home = (p) => (p || "").replace(/^\/home\/[^/]+/, "~").replace(/^\/root(?=\/|$)/, "~");
const tokTotal = (u) => (u.input || 0) + (u.output || 0) + (u.cache_read || 0) + (u.cache_write_5m || 0) + (u.cache_write_1h || 0);

// ---- API -----------------------------------------------------------------
async function api(path, body) {
  const res = await fetch(path, {
    method: body ? "POST" : "GET",
    headers: { "Authorization": "Bearer " + ui.token, ...(body ? { "Content-Type": "application/json" } : {}) },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (!res.ok) {
    let msg = res.status + " " + res.statusText;
    try { msg = (await res.json()).error || msg; } catch (_) { /* not JSON */ }
    throw new Error(msg);
  }
  return res.status === 204 ? null : res.json();
}

const ACTION_LABEL = { pause: "Pause", resume: "Resume", terminate: "Stop", kill: "Kill", focus: "Focus" };

async function act(agent, action) {
  if (action === "kill" && !confirm(`SIGKILL ${agent.name} (pid ${agent.pid}) and its whole process tree?\nUnsaved agent state will be lost.`)) return;
  if (action === "terminate" && !confirm(`Send SIGTERM to ${agent.name} (pid ${agent.pid})?`)) return;
  try {
    await api(`/api/v1/agents/${encodeURIComponent(agent.id)}/control`, { action, tree: action === "kill" });
  } catch (e) {
    alertLine(`${ACTION_LABEL[action]} failed: ${e.message}`);
  }
}

function alertLine(msg) {
  const w = $("warnings");
  w.textContent = msg;
  w.classList.remove("hidden");
  setTimeout(() => renderWarnings(), 6000);
}

function actionButtons(a, all) {
  const acts = (a.controls || []).filter((c) => all || c !== "terminate");
  return h("div", { class: "acts" }, acts.map((c) =>
    h("button", {
      class: (c === "kill" || c === "terminate") ? "danger" : "",
      title: c === "pause" ? "SIGSTOP the process tree" : c === "resume" ? "SIGCONT the process tree" :
             c === "kill" ? "SIGKILL the process tree" : c === "terminate" ? "SIGTERM the agent" : "Switch tmux to this pane",
      onclick: (ev) => { ev.stopPropagation(); act(a, c); },
    }, ACTION_LABEL[c] || c)));
}

// ---- rendering -----------------------------------------------------------
function statusEl(a) {
  return h("span", { class: "st st-" + a.status, title: a.status_note || "" },
    h("span", { class: "dot" }), a.status);
}

function renderTotals(t) {
  const chip = (cls, v, label) => h("div", { class: "chip " + cls }, h("b", {}, v), h("span", {}, label));
  $("totals").replaceChildren(
    chip("", t.agents, "agents"),
    chip("active", t.active, "active"),
    chip("waiting", t.waiting, "waiting"),
    chip("", t.platform, "platform"),
    chip("", t.mcp, "mcp"),
    chip("", t.llm, "other llm"),
    chip("", fmtTok(t.tokens), "tokens"),
    chip("", fmtUSD(t.cost_usd) + (t.unpriced ? "+" : ""), t.unpriced ? "cost (partial)" : "cost"),
  );
}

function renderWarnings() {
  const w = $("warnings");
  const list = (ui.state && ui.state.warnings) || [];
  w.textContent = list.join(" · ");
  w.classList.toggle("hidden", list.length === 0);
}

function matches(a, q) {
  if (!q) return true;
  return [a.name, a.cwd, a.model, String(a.pid || ""), a.cmdline, a.id].some((s) => (s || "").toLowerCase().includes(q));
}

function agentRow(a, child) {
  const u = a.usage || {};
  const sel = ui.selected === a.id;
  const where = a.kind === "platform"
    ? Object.entries(a.meta || {}).slice(0, 3).map(([k, v]) => `${k}=${v}`).join("  ")
    : home(a.cwd);
  return h("tr", {
    class: ["row", sel && "sel", a.exited_at && "exited", child && "child"].filter(Boolean).join(" "),
    onclick: () => select(a.id),
  },
    h("td", {}, h("span", { class: "name" }, a.name), h("span", { class: "sub" }, where || "")),
    h("td", {}, statusEl(a), h("span", { class: "sub" }, a.status_note || "")),
    h("td", { class: "num" }, a.pid || "—", h("span", { class: "sub" }, a.exited_at ? "" : fmtDur(Date.now() - Date.parse(a.started_at)))),
    h("td", { class: "mono" }, a.model || "—", h("span", { class: "sub" }, a.session ? a.session.match : (a.conns || []).length ? `${a.conns.length} conn` : "")),
    h("td", { class: "num" }, a.exited_at ? "—" : (a.cpu || 0).toFixed(0) + "%", h("span", { class: "sub" }, fmtBytes(a.rss))),
    h("td", { class: "num", title: `in ${fmtInt(u.input)} · out ${fmtInt(u.output)} · cache r ${fmtInt(u.cache_read)} · cache w ${fmtInt((u.cache_write_5m || 0) + (u.cache_write_1h || 0))}` },
      fmtTok(tokTotal(u)), h("span", { class: "sub" }, "out " + fmtTok(u.output))),
    h("td", { class: "num" }, a.unpriced && !a.cost_usd ? "n/a" : fmtUSD(a.cost_usd) + (a.unpriced ? "+" : ""), h("span", { class: "sub" }, ago(a.last_activity))),
    h("td", {}, actionButtons(a, false)),
  );
}

const GROUPS = [
  { kind: "agent", title: "Coding agents" },
  { kind: "platform", title: "Platform agents" },
  { kind: "llm", title: "Other LLM-calling processes" },
  { kind: "mcp", title: "MCP servers (unattached)" },
];

function renderAgents() {
  const st = ui.state;
  const q = $("filter").value.trim().toLowerCase();
  const showExited = $("showExited").checked;
  const showMcp = $("showMcp").checked;
  const visible = st.agents.filter((a) => (showExited || !a.exited_at) && (showMcp || a.kind !== "mcp"));
  const byParent = {};
  for (const a of visible) if (a.kind === "mcp" && a.parent_id) (byParent[a.parent_id] ||= []).push(a);
  const present = new Set(visible.map((a) => a.id));

  const out = [];
  for (const g of GROUPS) {
    const rows = [];
    let n = 0;
    for (const a of visible) {
      if (a.kind !== g.kind) continue;
      if (a.kind === "mcp" && a.parent_id && present.has(a.parent_id)) continue; // nested below parent
      const kids = (byParent[a.id] || []).filter((k) => matches(k, q));
      if (!matches(a, q) && kids.length === 0) continue;
      n++;
      rows.push(agentRow(a, false));
      for (const k of kids) rows.push(agentRow(k, true));
    }
    if (n === 0 && g.kind !== "agent") continue;
    out.push(h("div", { class: "group" },
      h("h2", {}, g.title, h("span", { class: "count" }, n)),
      n === 0 ? h("div", { class: "empty" }, "No coding agents running.") :
      h("table", {},
        h("colgroup", {}, ["23%", "17%", "6%", "13%", "6%", "8%", "8%", "19%"].map((w) => h("col", { width: w }))),
        h("thead", {}, h("tr", {}, ["Agent", "Status", "PID", "Model", "CPU", "Tokens", "Cost", ""].map((t, i) =>
          h("th", { class: [2, 4, 5, 6].includes(i) ? "num" : "" }, t)))),
        h("tbody", {}, rows))));
  }
  $("groups").replaceChildren(...out);
}

function renderDetail() {
  const box = $("detail");
  const a = ui.state && ui.state.agents.find((x) => x.id === ui.selected);
  if (!a) { box.classList.add("hidden"); return; }
  const u = a.usage || {};
  const rows = [
    ["status", `${a.status}${a.status_note ? " — " + a.status_note : ""}`],
    ["id", a.id],
    ["pid", a.pid ? `${a.pid}  (${a.procs} proc${a.procs === 1 ? "" : "s"}, uid ${a.uid})` : null],
    ["started", new Date(a.started_at).toLocaleString()],
    ["cwd", a.cwd],
    ["tty", [a.tty, a.tmux_pane && "tmux " + a.tmux_pane].filter(Boolean).join("  ")],
    ["cmdline", a.cmdline],
    ["model", a.model],
    ["session", a.session && `${a.session.id || "?"}  [${a.session.match}]`],
    ["transcript", a.session && home(a.session.path)],
    ["tokens", `in ${fmtInt(u.input)} · out ${fmtInt(u.output)}${u.reasoning ? " (reasoning " + fmtInt(u.reasoning) + ")" : ""} · cache read ${fmtInt(u.cache_read)} · cache write ${fmtInt((u.cache_write_5m || 0) + (u.cache_write_1h || 0))}`],
    ["cost", (a.unpriced ? "≥ " : "") + "$" + (a.cost_usd || 0).toFixed(4) + (a.unpriced ? "  (no price entry for some usage)" : "")],
    ["requests", a.session && fmtInt(a.session.requests)],
    ...Object.entries(a.meta || {}).map(([k, v]) => [k, v]),
    ...(a.conns || []).map((c) => ["conn", `${c.host}  ${c.remote}${c.confidence === "possible" ? "  (shared IP — possible)" : ""}`]),
  ].filter(([, v]) => v != null && v !== "");
  box.replaceChildren(
    h("button", { class: "ghost close", onclick: () => select(null) }, "✕"),
    h("h3", {}, a.name),
    h("span", { class: "sub" }, a.kind),
    actionButtons(a, true),
    h("dl", {}, rows.flatMap(([k, v]) => [h("dt", {}, k), h("dd", {}, v)])),
  );
  box.classList.remove("hidden");
}

function select(id) {
  ui.selected = id;
  if (!id && ui.feedScoped) { ui.feedScoped = false; $("feedScope").textContent = "all agents"; }
  renderAll();
  renderFeed();
}

function renderAll() {
  if (!ui.state) return;
  renderTotals(ui.state.totals);
  renderWarnings();
  renderAgents();
  renderDetail();
}

// ---- feed ----------------------------------------------------------------
function feedItem(e) {
  return h("li", { class: e.sub ? "sub-agent" : "" },
    h("time", { title: new Date(e.time).toLocaleString() }, clock(e.time)),
    h("div", { class: "who" }, h("span", { class: "t t-" + e.type }, e.type), e.agent_name),
    h("div", { class: "msg" }, e.summary));
}

function feedFilter(e) {
  const t = $("feedType").value;
  if (t && e.type !== t) return false;
  if (ui.feedScoped && ui.selected && e.agent_id !== ui.selected) return false;
  return true;
}

function renderFeed() {
  const items = ui.feed.filter(feedFilter).slice(-400).reverse().map(feedItem);
  $("feed").replaceChildren(...items);
}

function pushEvent(e) {
  if (ui.feed.length && e.seq <= ui.feed[ui.feed.length - 1].seq) return; // replay after reconnect
  ui.feed.push(e);
  if (ui.feed.length > FEED_MAX) ui.feed.splice(0, ui.feed.length - FEED_MAX);
  if (!ui.feedPaused && feedFilter(e)) {
    const list = $("feed");
    list.prepend(feedItem(e));
    while (list.childElementCount > 400) list.lastElementChild.remove();
  }
}

// ---- stream --------------------------------------------------------------
function connect() {
  const es = new EventSource("/api/v1/stream?token=" + encodeURIComponent(ui.token));
  es.addEventListener("open", () => { $("conn").textContent = "live"; $("conn").className = "conn on"; });
  es.addEventListener("error", () => { $("conn").textContent = "reconnecting"; $("conn").className = "conn off"; });
  es.addEventListener("state", (m) => { ui.state = JSON.parse(m.data); renderAll(); });
  es.addEventListener("event", (m) => pushEvent(JSON.parse(m.data)));
}

async function main() {
  ui.token = loadToken();
  if (!ui.token) { $("auth").classList.remove("hidden"); return; }
  try {
    ui.state = await api("/api/v1/state");
  } catch (e) {
    if (/token/.test(e.message)) {
      try { localStorage.removeItem("agentctl.token"); } catch (_) { /* ignore */ }
      $("auth").classList.remove("hidden");
      return;
    }
  }
  $("app").classList.remove("hidden");
  renderAll();
  for (const id of ["filter", "showExited", "showMcp"]) $(id).addEventListener("input", renderAgents);
  $("feedType").addEventListener("change", renderFeed);
  $("feedPause").addEventListener("click", (ev) => {
    ui.feedPaused = !ui.feedPaused;
    ev.target.textContent = ui.feedPaused ? "resume" : "pause";
    if (!ui.feedPaused) renderFeed();
  });
  $("feedScope").addEventListener("click", (ev) => {
    if (!ui.selected) return;
    ui.feedScoped = !ui.feedScoped;
    ev.target.textContent = ui.feedScoped ? "selected agent" : "all agents";
    renderFeed();
  });
  document.addEventListener("keydown", (ev) => { if (ev.key === "Escape") select(null); });
  connect();
}

main();
