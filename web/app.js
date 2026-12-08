// agentctl dashboard. No dependencies, no build step. Every piece of
// agent-supplied text is inserted with textContent (via h()), never as HTML:
// transcripts and reports are untrusted input. The CSP also forbids inline
// styles, so dynamic styling goes through classes or the CSSOM only.
"use strict";

const $ = (id) => document.getElementById(id);
const FEED_MAX = 1500;
const HIST_LEN = 45;
const SVGNS = "http://www.w3.org/2000/svg";

const ui = {
  state: null, token: null,
  selected: null, cursor: null, order: [],
  feed: [], feedPaused: false, feedScoped: false,
  status: "all", sort: "attention",
  feedCollapsed: false, unread: 0,
  hist: new Map(),     // agent id -> recent CPU samples
  cards: new Map(),    // agent id -> { sig, el } (avoids re-creating unchanged cards)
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

// ---- DOM helpers ---------------------------------------------------------
function h(tag, attrs, ...kids) {
  const svg = tag.startsWith("svg:");
  const el = svg ? document.createElementNS(SVGNS, tag.slice(4)) : document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === "class") el.setAttribute("class", v);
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
const validTime = (t) => t && !t.startsWith("0001");
const ago = (t) => validTime(t) ? fmtDur(Date.now() - Date.parse(t)) + " ago" : "—";
const clock = (t) => new Date(t).toLocaleTimeString("en-GB", { hour12: false });
const home = (p) => (p || "").replace(/^\/(?:home|Users)\/[^/]+/, "~").replace(/^\/root(?=\/|$)/, "~");
const tokTotal = (u) => (u.input || 0) + (u.output || 0) + (u.cache_read || 0) + (u.cache_write_5m || 0) + (u.cache_write_1h || 0);
const costText = (a) => a.unpriced && !a.cost_usd ? "n/a" : fmtUSD(a.cost_usd) + (a.unpriced ? "+" : "");

function hue(s) { let x = 0; for (const c of s) x = (x * 31 + c.charCodeAt(0)) % 360; return x; }
function initials(name) {
  const w = (name || "?").split(/[\s_\-/]+/).filter(Boolean);
  return ((w[0] || "?")[0] + (w.length > 1 ? w[1][0] : "")).toUpperCase();
}
function avatar(a) {
  const el = h("div", { class: "avatar" }, initials(a.name));
  el.style.setProperty("--h", hue(a.name));
  return el;
}

// ---- toasts / dialogs ----------------------------------------------------
function toast(msg, kind) {
  const el = h("div", { class: "toast " + (kind || "") }, msg);
  $("toasts").append(el);
  setTimeout(() => el.remove(), 4500);
}

function confirmDialog(title, body, okLabel) {
  return new Promise((resolve) => {
    const d = $("confirm");
    $("confirmTitle").textContent = title;
    $("confirmBody").textContent = body;
    $("confirmOk").textContent = okLabel;
    d.addEventListener("close", () => resolve(d.returnValue === "ok"), { once: true });
    d.returnValue = "cancel";
    d.showModal();
  });
}

// ---- API + actions -------------------------------------------------------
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

const ACTIONS = {
  pause:     { label: "Pause",  icon: "⏸", tip: "Freeze the process tree (SIGSTOP). Resume continues it where it left off." },
  resume:    { label: "Resume", icon: "▶", tip: "Continue the process tree (SIGCONT)." },
  terminate: { label: "Stop",   icon: "■", tip: "Ask the agent to exit cleanly (SIGTERM).", danger: true },
  kill:      { label: "Kill",   icon: "✕", tip: "Force-kill the agent and every child process (SIGKILL).", danger: true },
  focus:     { label: "Focus",  icon: "⌖", tip: "Switch tmux to this agent's pane." },
};
// For an agent that is the main process of its own user service (unit_control).
const UNIT_TIPS = {
  pause: "Freeze the whole unit (systemctl --user freeze).",
  resume: "Thaw the unit and continue where it left off.",
  terminate: "Stop the whole unit (systemctl --user stop).",
  kill: "Stop the unit and SIGKILL everything in it.",
};
const DONE = { pause: "Paused", resume: "Resumed", terminate: "Stop signal sent to", kill: "Killed", focus: "Focused" };

async function act(agent, action) {
  const unit = agent.unit_control && agent.unit;
  if (action === "kill" && !(await confirmDialog(`Kill ${agent.name}?`, unit
    ? `Stops ${unit} and sends SIGKILL to everything in it. It is not restarted, and agentctl cannot start it again.\nUnsaved agent state will be lost.`
    : `Sends SIGKILL to pid ${agent.pid} and its entire process tree.\nUnsaved agent state will be lost.`, "Kill"))) return;
  if (action === "terminate" && !(await confirmDialog(`Stop ${agent.name}?`, unit
    ? `Stops ${unit}, ending everything in it. It is not restarted, and agentctl cannot start it again.`
    : `Sends SIGTERM to pid ${agent.pid}. The agent may take a moment to exit.`, "Stop"))) return;
  try {
    await api(`/api/v1/agents/${encodeURIComponent(agent.id)}/control`, { action, tree: action === "kill" });
    toast(`${DONE[action]} ${agent.name}`, "ok");
  } catch (e) {
    toast(`${ACTIONS[action].label} failed: ${e.message}`, "err");
  }
}

function actionButtons(a, full) {
  const acts = (a.controls || []).filter((c) => full || c === "pause" || c === "resume" || c === "focus");
  return h("div", { class: full ? "actions" : "acts" }, acts.map((c) => {
    const d = ACTIONS[c] || { label: c, icon: "", tip: c };
    return h("button", {
      class: "btn small" + (d.danger ? " danger" : ""), title: (a.unit_control && UNIT_TIPS[c]) || d.tip, type: "button",
      onclick: (ev) => { ev.stopPropagation(); act(a, c); },
    }, d.icon + " " + d.label);
  }));
}

// ---- small widgets -------------------------------------------------------
function statusEl(a) {
  return h("span", { class: "st st-" + a.status, title: a.status_note || "" }, h("span", { class: "dot" }), a.status);
}

function sparkline(series, cls) {
  const W = 120, H = 34, n = series.length;
  const svg = h("svg:svg", { class: "spark " + (cls || ""), viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: "none", "aria-hidden": "true" });
  svg.append(h("svg:line", { class: "base", x1: 0, y1: H - .5, x2: W, y2: H - .5 }));
  if (n < 2) return svg;
  const max = Math.max(25, ...series);
  const pts = series.map((v, i) => [(i / (HIST_LEN - 1)) * W + (W - ((n - 1) / (HIST_LEN - 1)) * W), H - 2 - (v / max) * (H - 5)]);
  const line = pts.map(([x, y]) => x.toFixed(1) + "," + y.toFixed(1)).join(" ");
  svg.append(
    h("svg:polygon", { class: "area", points: `${pts[0][0].toFixed(1)},${H} ${line} ${pts[n - 1][0].toFixed(1)},${H}` }),
    h("svg:polyline", { class: "line", points: line }));
  return svg;
}

const metric = (k, v, cls, tip) => h("div", { class: "metric " + (cls || ""), title: tip || null }, h("div", { class: "k" }, k), h("div", { class: "v" }, v));

// ---- summary + filters ---------------------------------------------------
function renderSummary() {
  const t = ui.state.totals;
  const tile = (cls, v, label) => h("div", { class: "tile " + cls }, h("div", { class: "v" }, v), h("div", { class: "l" }, label));
  $("summary").replaceChildren(
    tile("t-agents", t.agents + t.platform + t.llm, "Agents"),
    tile("t-active", t.active, "Active"),
    tile("t-waiting", t.waiting, "Waiting for you"),
    tile("t-tokens", fmtTok(t.tokens), "Tokens"),
    tile("t-cost", fmtUSD(t.cost_usd) + (t.unpriced ? "+" : ""), t.unpriced ? "Cost (partial)" : "Cost"),
  );
}

const STATUS_CHIPS = [["all", "All"], ["active", "Active"], ["waiting", "Waiting"], ["idle", "Idle"], ["paused", "Paused"],
  ["stale", "Stale"], ["error", "Error"], ["zombie", "Zombie"], ["exited", "Exited"]];
const ALWAYS_CHIPS = new Set(["all", "active", "waiting", "idle", "paused", "exited"]);

function renderChips(counts) {
  // Rare states (stale, error, zombie) only get a chip while something is in them.
  const chips = STATUS_CHIPS.filter(([k]) => ALWAYS_CHIPS.has(k) || counts[k] || ui.status === k);
  $("statusChips").replaceChildren(...chips.map(([k, label]) =>
    h("button", { class: "chip" + (ui.status === k ? " on" : ""), type: "button", role: "tab", "aria-selected": String(ui.status === k),
      onclick: () => { ui.status = k; renderBoard(); } },
      label, h("b", {}, counts[k] || 0))));
}

function renderWarnings() {
  const w = $("warnings");
  const list = (ui.state && ui.state.warnings) || [];
  w.textContent = list.join(" · ");
  w.classList.toggle("hidden", list.length === 0);
}

// ---- sandboxes -----------------------------------------------------------
const PHASE_CLASS = { Ready: "active", Provisioning: "waiting", Error: "error" };

// What the drawer says about an agent's sandbox.
function sandboxText(a) {
  const s = ((ui.state && ui.state.sandboxes) || []).find((x) => x.id === a.sandbox_id);
  return `${a.sandbox}${s ? `  (${s.phase})` : ""}  · Pause, Stop and Kill act on the process; OpenShell is not told`;
}

// OpenShell sandboxes, as the gateway reports them. Read-only.
function renderSandboxes() {
  const list = (ui.state && ui.state.sandboxes) || [];
  if (!list.length) { $("sandboxes").replaceChildren(); return; }
  const agents = {};
  for (const a of ui.state.agents) if (a.sandbox_id && !a.exited_at) agents[a.sandbox_id] = (agents[a.sandbox_id] || 0) + 1;
  const rows = list.map((s) => h("li", { class: "sandbox" },
    h("span", { class: "name", title: s.id }, s.name),
    agents[s.id] ? h("span", { class: "exit" }, agents[s.id] === 1 ? "1 agent" : agents[s.id] + " agents") : null,
    h("span", { class: "st st-" + (PHASE_CLASS[s.phase] || "idle") }, h("span", { class: "dot" }), s.phase),
    s.exit_code == null ? null : h("span", { class: "exit" }, "exit " + s.exit_code),
    s.net_denied ? h("span", { class: "denied", title: `Last: ${s.last_denied}, ${clock(s.last_denied_at)}` }, s.net_denied + " denied") : null));
  $("sandboxes").replaceChildren(h("section", { class: "group" },
    h("h2", {}, "OpenShell sandboxes", h("span", { class: "count" }, list.length)),
    h("ul", { class: "sandboxes" }, rows)));
}

// ---- cards ---------------------------------------------------------------
const RANK = { waiting: 0, error: 1, active: 2, stale: 3, paused: 4, idle: 5, zombie: 6, exited: 9 };

function matches(a, q) {
  if (!q) return true;
  return [a.name, a.cwd, a.model, String(a.pid || ""), a.cmdline, a.id, a.status, a.unit, a.sandbox, ...Object.values(a.meta || {})]
    .some((s) => (s || "").toLowerCase().includes(q));
}

function sorter(mode) {
  const by = {
    attention: (a, b) => (RANK[a.status] ?? 5) - (RANK[b.status] ?? 5),
    cost: (a, b) => (b.cost_usd || 0) - (a.cost_usd || 0),
    newest: (a, b) => Date.parse(b.started_at) - Date.parse(a.started_at),
    cpu: (a, b) => (b.cpu || 0) - (a.cpu || 0),
  }[mode];
  return (a, b) => (a.exited_at ? 1 : 0) - (b.exited_at ? 1 : 0) || by(a, b) || a.id.localeCompare(b.id);
}

function cardSig(a, kids) {
  return JSON.stringify([a, kids.map((k) => [k.id, k.name, k.status]), (ui.hist.get(a.id) || []).join(","),
    ui.selected === a.id, ui.cursor === a.id, Math.floor(Date.now() / 15000)]);
}

function buildCard(a, kids) {
  const u = a.usage || {};
  const where = a.kind === "platform"
    ? Object.entries(a.meta || {}).slice(0, 3).map(([k, v]) => `${k}=${v}`).join("  ")
    : home(a.cwd);
  const series = ui.hist.get(a.id) || [];
  const live = !a.exited_at;
  return h("article", {
    class: ["card", "s-" + a.status, ui.selected === a.id && "sel", ui.cursor === a.id && ui.selected !== a.id && "kb", a.exited_at && "exited"].filter(Boolean).join(" "),
    "data-id": a.id, tabindex: "0", onclick: () => select(a.id),
    onkeydown: (ev) => { if (ev.key === "Enter") select(a.id); },
  },
    h("div", { class: "card-head" }, avatar(a),
      h("div", { class: "card-title" }, h("span", { class: "name", title: a.name }, a.name),
        h("span", { class: "where", title: a.cwd || "" }, h("bdi", {}, where || a.kind))),
      statusEl(a)),
    h("div", { class: "note" }, a.status_note || (a.session && a.session.match ? `session via ${a.session.match}` : "")),
    h("div", { class: "metrics" },
      live ? sparkline(series) : h("div", {}),
      metric("CPU", live ? (a.cpu || 0).toFixed(0) + "%" : "—", "", a.procs ? `${a.procs} process(es), ${fmtBytes(a.rss)} RSS` : null),
      metric("Tokens", fmtTok(tokTotal(u)), "", `in ${fmtInt(u.input)} · out ${fmtInt(u.output)} · cache r ${fmtInt(u.cache_read)} · cache w ${fmtInt((u.cache_write_5m || 0) + (u.cache_write_1h || 0))}`),
      metric("Cost", costText(a), "cost" + (a.unpriced && !a.cost_usd ? " na" : ""))),
    h("div", { class: "card-foot" },
      a.model && h("span", { class: "tag mono", title: a.model }, a.model),
      a.pid && h("span", { class: "tag mono" }, "pid " + a.pid),
      a.sandbox && h("span", { class: "tag", title: "OpenShell sandbox" }, "sandbox · " + a.sandbox),
      live && validTime(a.started_at) && h("span", { class: "tag" }, "up " + fmtDur(Date.now() - Date.parse(a.started_at))),
      (a.conns || []).length > 0 && h("span", { class: "tag", title: a.conns.map((c) => c.host).join(", ") }, `${a.conns.length} conn`),
      kids.map((k) => h("span", { class: "tag link", title: `${k.name} (${k.status})`, onclick: (ev) => { ev.stopPropagation(); select(k.id); } }, "MCP · " + k.name)),
      h("span", { class: "spacer" }),
      actionButtons(a, false)));
}

const GROUPS = [
  { kind: "agent", title: "Coding agents" },
  { kind: "platform", title: "Platform agents" },
  { kind: "llm", title: "Other LLM-calling processes" },
  { kind: "mcp", title: "MCP servers" },
];

function renderBoard() {
  const st = ui.state;
  const q = $("filter").value.trim().toLowerCase();
  const showExited = $("showExited").checked, showMcp = $("showMcp").checked;
  const sort = sorter(ui.sort);

  const base = st.agents.filter((a) => (showExited || !a.exited_at) && (showMcp || a.kind !== "mcp"));
  const present = new Set(base.map((a) => a.id));
  const kidsOf = {};
  for (const a of base) if (a.kind === "mcp" && a.parent_id && present.has(a.parent_id)) (kidsOf[a.parent_id] ||= []).push(a);
  const top = base.filter((a) => !(a.kind === "mcp" && a.parent_id && present.has(a.parent_id)));
  const searched = top.filter((a) => matches(a, q) || (kidsOf[a.id] || []).some((k) => matches(k, q)));

  const counts = { all: searched.length };
  for (const a of searched) { const k = a.exited_at ? "exited" : a.status; counts[k] = (counts[k] || 0) + 1; }
  renderChips(counts);
  const shown = searched.filter((a) => ui.status === "all" || (ui.status === "exited" ? a.exited_at : (!a.exited_at && a.status === ui.status)));

  const order = [], seen = new Set(), out = [];
  for (const g of GROUPS) {
    const items = shown.filter((a) => a.kind === g.kind).sort(sort);
    if (!items.length) continue;
    const cards = items.map((a) => {
      const kids = (kidsOf[a.id] || []).slice().sort(sort);
      order.push(a.id); seen.add(a.id);
      const sig = cardSig(a, kids);
      let c = ui.cards.get(a.id);
      if (!c || c.sig !== sig) { c = { sig, el: buildCard(a, kids) }; ui.cards.set(a.id, c); }
      return c.el;
    });
    out.push(h("section", { class: "group" }, h("h2", {}, g.title, h("span", { class: "count" }, items.length)), h("div", { class: "cards" }, cards)));
  }
  for (const id of ui.cards.keys()) if (!seen.has(id)) ui.cards.delete(id);
  ui.order = order;

  if (!out.length) out.push(emptyState(base.length > 0));
  $("groups").replaceChildren(...out);
}

function emptyState(filtered) {
  if (filtered) return h("div", { class: "empty" }, h("h3", {}, "Nothing matches"), "Try clearing the search or the status filter.");
  return h("div", { class: "empty" }, h("h3", {}, "No agents running"),
    h("p", {}, "agentctl watches for coding agents (Claude Code, Codex, Gemini…), MCP servers and processes talking to model APIs."),
    h("p", {}, "Start one in a terminal and it will appear here within a couple of seconds. Your own services can report in via ", h("code", {}, "POST /api/v1/report"), "."));
}

// ---- drawer --------------------------------------------------------------
function usageBlock(u, cost) {
  const parts = [["u-in", "Input", u.input || 0], ["u-out", "Output", u.output || 0],
    ["u-cr", "Cache read", u.cache_read || 0], ["u-cw", "Cache write", (u.cache_write_5m || 0) + (u.cache_write_1h || 0)]];
  const total = parts.reduce((s, p) => s + p[2], 0) || 1;
  const bar = h("div", { class: "ubar" }, parts.map(([c, l, v]) => {
    const seg = h("i", { class: c, title: `${l}: ${fmtInt(v)}` });
    seg.style.width = (v / total * 100).toFixed(2) + "%";
    return seg;
  }));
  return [bar, h("div", { class: "legend" }, parts.map(([c, l, v]) => h("span", { class: c }, `${l} ${fmtTok(v)}`))), cost];
}

function renderDrawer() {
  const box = $("drawer");
  const a = ui.state && ui.state.agents.find((x) => x.id === ui.selected);
  $("scrim").classList.toggle("hidden", !a);
  if (!a) { box.classList.add("hidden"); box.replaceChildren(); return; }
  const top = box.scrollTop;
  const u = a.usage || {};
  const kids = ui.state.agents.filter((k) => k.parent_id === a.id);
  const parent = a.parent_id && ui.state.agents.find((p) => p.id === a.parent_id);
  const events = ui.feed.filter((e) => concerns(e, a)).slice(-8).reverse();
  const live = !a.exited_at;
  const rows = [
    ["status", `${a.status}${a.status_note ? " — " + a.status_note : ""}`],
    ["id", a.id],
    ["pid", a.pid ? `${a.pid}  (${a.procs} proc${a.procs === 1 ? "" : "s"}, uid ${a.uid})` : null],
    ["unit", a.unit && `${a.unit}  (${a.unit_scope})`],
    ["sandbox", a.sandbox && sandboxText(a)],
    ["unit memory", a.unit_memory && `${fmtBytes(a.unit_memory)}  (includes file cache)`],
    ["started", validTime(a.started_at) ? new Date(a.started_at).toLocaleString() : null],
    ["cwd", a.cwd && a.foreign_cwd ? a.cwd + "  (in the agent's own filesystem)" : a.cwd], ["tty", [a.tty, a.tmux_pane && "tmux " + a.tmux_pane].filter(Boolean).join("  ")],
    ["cmdline", a.cmdline], ["model", a.model],
    ["session", a.session && `${a.session.id || "?"}  [${a.session.match}]`],
    ["transcript", a.session && home(a.session.path)],
    ["requests", a.session && fmtInt(a.session.requests)],
    ...Object.entries(a.meta || {}),
    ...(a.conns || []).map((c) => ["conn", `${c.host}  ${c.remote}${c.confidence === "possible" ? "  (shared IP — possible)" : ""}`]),
  ].filter(([, v]) => v != null && v !== "");

  box.replaceChildren(...[
    h("button", { class: "icon-btn x", type: "button", "aria-label": "Close", onclick: () => select(null) }, "✕"),
    h("div", { class: "head" }, avatar(a), h("div", {}, h("h2", {}, a.name), h("div", { class: "note" }, a.kind + (parent ? " · child of " + parent.name : ""))), statusEl(a)),
    actionButtons(a, true),
    h("div", { class: "bignums" },
      metric("CPU", live ? (a.cpu || 0).toFixed(0) + "%" : "—"), metric("Memory", fmtBytes(a.rss)), metric("Cost", costText(a), "cost")),
    live && h("div", { class: "section big-spark" }, h("h4", {}, "CPU (last ~90s)"), sparkline(ui.hist.get(a.id) || [])),
    tokTotal(u) > 0 && h("div", { class: "section" }, h("h4", {}, `Tokens · ${fmtTok(tokTotal(u))}`), usageBlock(u)),
    kids.length > 0 && h("div", { class: "section" }, h("h4", {}, "MCP servers"),
      h("div", { class: "children" }, kids.map((k) => h("div", { class: "child", onclick: () => select(k.id) }, avatar(k), h("span", {}, k.name), h("span", { class: "spacer" }), statusEl(k))))),
    h("div", { class: "section" }, h("h4", {}, "Recent activity"),
      events.length ? h("ol", { class: "mini-feed" }, events.map((e) => h("li", {}, h("time", {}, clock(e.time)), h("div", {}, h("span", { class: "t t-" + e.type }, e.type), " ", e.summary))))
        : h("div", { class: "note" }, "Nothing yet.")),
    h("div", { class: "section" }, h("h4", {}, "Details"), h("dl", { class: "kv" }, rows.flatMap(([k, v]) => [h("dt", {}, k), h("dd", {}, v)]))),
  ].filter(Boolean)); // `cond && h(...)` yields false, which replaceChildren would print
  box.classList.remove("hidden");
  box.scrollTop = top;
}

function select(id) {
  ui.selected = id;
  if (id) ui.cursor = id;
  if (!id && ui.feedScoped) setScope(false);
  renderBoard(); renderDrawer(); renderFeed();
}

// ---- feed ----------------------------------------------------------------
// An agent's events include the network decisions of the sandbox it is in.
const concerns = (e, a) => e.agent_id === a.id || (!!a.sandbox_id && e.agent_id === "sandbox:" + a.sandbox_id);

function feedItem(e) {
  return h("li", { class: e.sub ? "sub-agent" : "", onclick: () => ui.state && ui.state.agents.some((a) => a.id === e.agent_id) && select(e.agent_id) },
    h("time", { title: new Date(e.time).toLocaleString() }, clock(e.time)),
    h("div", { class: "who" }, h("span", { class: "t t-" + e.type }, e.type), e.agent_name),
    h("div", { class: "msg" }, e.summary));
}

function feedFilter(e) {
  const t = $("feedType").value;
  if (t && e.type !== t) return false;
  if (!ui.feedScoped || !ui.selected) return true;
  const a = ui.state && ui.state.agents.find((x) => x.id === ui.selected);
  return a ? concerns(e, a) : e.agent_id === ui.selected;
}

function renderFeed() {
  $("feed").replaceChildren(...ui.feed.filter(feedFilter).slice(-400).reverse().map(feedItem));
}

function pushEvent(e) {
  if (ui.feed.length && e.seq <= ui.feed[ui.feed.length - 1].seq) return; // replay after reconnect
  ui.feed.push(e);
  if (ui.feedCollapsed) { ui.unread++; renderBadge(); }
  if (ui.feed.length > FEED_MAX) ui.feed.splice(0, ui.feed.length - FEED_MAX);
  if (!ui.feedPaused && feedFilter(e)) {
    const list = $("feed");
    list.prepend(feedItem(e));
    while (list.childElementCount > 400) list.lastElementChild.remove();
  }
}

function renderBadge() {
  const b = $("feedBadge");
  b.textContent = ui.unread > 99 ? "99+" : String(ui.unread);
  b.classList.toggle("hidden", !(ui.feedCollapsed && ui.unread > 0));
}

function setFeedCollapsed(on, remember) {
  ui.feedCollapsed = on;
  if (!on) ui.unread = 0;
  $("app").classList.toggle("feed-collapsed", on);
  $("feedPanel").classList.toggle("collapsed", on);
  const t = $("feedToggle");
  t.setAttribute("aria-expanded", String(!on));
  t.setAttribute("aria-label", on ? "Expand activity" : "Collapse activity");
  t.title = on ? "Expand activity (a)" : "Collapse activity (a)";
  renderBadge();
  if (remember) { try { localStorage.setItem("agentctl.feedCollapsed", on ? "1" : "0"); } catch (_) { /* ignore */ } }
}

function setScope(on) {
  ui.feedScoped = on;
  $("feedScope").textContent = on ? "Selected agent" : "All agents";
}

// ---- state ---------------------------------------------------------------
function applyState(st) {
  ui.state = st;
  const live = new Set(st.agents.map((a) => a.id));
  for (const a of st.agents) {
    if (a.exited_at) continue;
    const s = ui.hist.get(a.id) || [];
    s.push(a.cpu || 0);
    if (s.length > HIST_LEN) s.shift();
    ui.hist.set(a.id, s);
  }
  for (const id of ui.hist.keys()) if (!live.has(id)) ui.hist.delete(id);
  if (ui.selected && !live.has(ui.selected)) ui.selected = null;
  if (ui.cursor && !live.has(ui.cursor)) ui.cursor = null;
  renderSummary(); renderWarnings(); renderBoard(); renderSandboxes(); renderDrawer();
  document.title = st.totals.waiting > 0 ? `(${st.totals.waiting}) agentctl` : "agentctl";
}

function setConn(on) {
  $("conn").className = "pill conn " + (on ? "on" : "off");
  $("connText").textContent = on ? "live" : "reconnecting";
}

function connect() {
  const es = new EventSource("/api/v1/stream?token=" + encodeURIComponent(ui.token));
  es.addEventListener("open", () => setConn(true));
  es.addEventListener("error", () => setConn(false));
  es.addEventListener("state", (m) => applyState(JSON.parse(m.data)));
  es.addEventListener("event", (m) => pushEvent(JSON.parse(m.data)));
}

// ---- theme + keyboard ----------------------------------------------------
function applyTheme(t) {
  document.documentElement.dataset.theme = t;
  try { localStorage.setItem("agentctl.theme", t); } catch (_) { /* ignore */ }
}
function initTheme() {
  let t = null;
  try { t = localStorage.getItem("agentctl.theme"); } catch (_) { /* ignore */ }
  applyTheme(t || (matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark"));
}
const toggleTheme = () => applyTheme(document.documentElement.dataset.theme === "light" ? "dark" : "light");

function moveCursor(d) {
  if (!ui.order.length) return;
  const i = ui.order.indexOf(ui.cursor);
  ui.cursor = ui.order[Math.min(ui.order.length - 1, Math.max(0, i < 0 ? 0 : i + d))];
  renderBoard();
  const el = $("groups").querySelector(`[data-id="${CSS.escape(ui.cursor)}"]`);
  if (el) el.scrollIntoView({ block: "nearest" });
}

function onKey(ev) {
  const typing = /^(INPUT|SELECT|TEXTAREA)$/.test(document.activeElement.tagName);
  if (ev.key === "Escape") {
    if (typing) document.activeElement.blur();
    else if (ui.selected) select(null);
    return;
  }
  if (typing || ev.ctrlKey || ev.metaKey || ev.altKey || $("confirm").open || $("shortcuts").open) return;
  // The Live-only shortcuts do nothing on the Usage view.
  if (ui.view === "usage" && (ev.key === "Enter" || (ev.key.length === 1 && "/jkap".includes(ev.key)))) return;
  switch (ev.key) {
    case "u": setView(ui.view === "usage" ? "live" : "usage"); break;
    case "/": ev.preventDefault(); $("filter").focus(); break;
    case "j": moveCursor(1); break;
    case "k": moveCursor(-1); break;
    case "Enter": if (ui.cursor && !ui.selected) select(ui.cursor); break;
    case "a": setFeedCollapsed(!ui.feedCollapsed, true); break;
    case "t": toggleTheme(); break;
    case "?": $("shortcuts").showModal(); break;
    case "p": {
      const a = ui.state && ui.state.agents.find((x) => x.id === ui.selected);
      const c = a && (a.controls || []).find((x) => x === "pause" || x === "resume");
      if (c) act(a, c);
      break;
    }
  }
}

// ---- usage over time -------------------------------------------------------
// Data comes from /api/v1/usage: one row per (local day, source, model), read from the
// Claude Code and Codex transcripts. Weeks and months are rolled up here from the
// "YYYY-MM-DD" strings, so no time-zone arithmetic is involved.
// The 24-hour range instead has one row per hour, and the server lists the hours.
const LAST_DAY = "24h";
const USAGE_RANGES = [[LAST_DAY, "24 hours"], [7, "7 days"], [30, "30 days"], [90, "90 days"], [365, "1 year"], [0, "All time"]];
const USAGE_GRANS = [["day", "Day"], ["week", "Week"], ["month", "Month"]];
const DEFAULT_GRAN = { 7: "day", 30: "day", 90: "day", 365: "week", 0: "month" };
const MAX_BUCKETS = 4000;
const WOW_DAYS = 56; // always reaches back past the week before last, whatever today is
const TOP_MODELS = 5;

ui.view = "live";
ui.usage = { days: 30, gran: "day", granSet: false, metric: "cost", rep: null, wow: null, err: null, timer: null };
try {
  const s = JSON.parse(localStorage.getItem("agentctl.usage") || "null");
  if (s && USAGE_RANGES.some(([d]) => d === s.days)) ui.usage.days = s.days;
  if (s && USAGE_GRANS.some(([g]) => g === s.gran)) { ui.usage.gran = s.gran; ui.usage.granSet = true; }
  if (s && (s.metric === "cost" || s.metric === "tokens")) ui.usage.metric = s.metric;
} catch (_) { /* storage disabled or corrupt: use defaults */ }
if (!ui.usage.granSet) ui.usage.gran = DEFAULT_GRAN[ui.usage.days] || "day";

const pad2 = (n) => String(n).padStart(2, "0");
const ymd = (d) => d.getUTCFullYear() + "-" + pad2(d.getUTCMonth() + 1) + "-" + pad2(d.getUTCDate());
const parseYMD = (s) => new Date(s + "T00:00:00Z");
function localToday() { const n = new Date(); return n.getFullYear() + "-" + pad2(n.getMonth() + 1) + "-" + pad2(n.getDate()); }

function bucketKey(date, gran) {
  if (gran === "day") return date;
  if (gran === "month") return date.slice(0, 7);
  const d = parseYMD(date);
  d.setUTCDate(d.getUTCDate() - ((d.getUTCDay() + 6) % 7)); // weeks start on Monday
  return ymd(d);
}
function nextKey(key, gran) {
  if (gran === "month") { const [y, m] = key.split("-").map(Number); return ymd(new Date(Date.UTC(y, m, 1))).slice(0, 7); }
  const d = parseYMD(key);
  d.setUTCDate(d.getUTCDate() + (gran === "week" ? 7 : 1));
  return ymd(d);
}
function bucketLabel(key, gran) {
  if (gran === "hour") return key.slice(11, 16); // the machine's local time, as sent
  if (gran === "month") return parseYMD(key + "-01").toLocaleDateString("en-US", { month: "short", year: "2-digit", timeZone: "UTC" });
  return parseYMD(key).toLocaleDateString("en-US", { month: "short", day: "numeric", timeZone: "UTC" });
}
const bucketTitle = (key, gran) => gran === "hour"
  ? bucketLabel(key.slice(0, 10), "day") + ", " + bucketLabel(key, gran) : gran === "week" ? "Week of " + bucketLabel(key, gran) : gran === "month"
  ? parseYMD(key + "-01").toLocaleDateString("en-US", { month: "long", year: "numeric", timeZone: "UTC" })
  : parseYMD(key).toLocaleDateString("en-US", { weekday: "short", month: "short", day: "numeric", timeZone: "UTC" });

// The same model can appear under more than one source, and those stay separate.
const seriesKey = (r) => r.source + "\n" + r.model;

// usageModels summarises the whole range per source and model and picks the legend order.
function usageModels(rows, metric) {
  const by = new Map();
  for (const r of rows) {
    let m = by.get(seriesKey(r));
    if (!m) by.set(seriesKey(r), m = { model: r.model, source: r.source, requests: 0, tokens: 0, cost: 0, unpriced: 0 });
    m.requests += r.requests; m.tokens += tokTotal(r.usage); m.cost += r.cost_usd; m.unpriced += r.unpriced_tokens || 0;
  }
  const key = (m) => metric === "cost" ? m.cost : m.tokens;
  return [...by.values()].sort((a, b) => key(b) - key(a) || b.tokens - a.tokens || a.model.localeCompare(b.model));
}

function usageBuckets(rep, gran, metric, shown) {
  const today = localToday();
  const startKey = bucketKey(rep.from || today, gran);
  let endKey = bucketKey(rep.to && rep.to > today ? rep.to : today, gran);
  if (endKey < startKey) endKey = startKey;
  const series = new Map(shown.slice(0, TOP_MODELS).map((m, i) => [seriesKey(m), i]));
  const hourly = gran === "hour";
  const mk = (key) => ({ key, cost: 0, tokens: 0, requests: 0, seg: new Array(TOP_MODELS + 1).fill(0), unpriced: 0 });
  const map = new Map();
  if (hourly) for (const k of rep.hours) map.set(k, mk(k));
  else for (let k = startKey, n = 0; n < MAX_BUCKETS; k = nextKey(k, gran), n++) { map.set(k, mk(k)); if (k >= endKey) break; }
  for (const r of rep.rows) {
    const k = hourly ? r.hour : bucketKey(r.date, gran);
    let b = map.get(k);
    if (!b) map.set(k, b = mk(k));
    const v = metric === "cost" ? r.cost_usd : tokTotal(r.usage);
    b.seg[series.has(seriesKey(r)) ? series.get(seriesKey(r)) : TOP_MODELS] += v;
    b.cost += r.cost_usd; b.tokens += tokTotal(r.usage); b.requests += r.requests; b.unpriced += r.unpriced_tokens || 0;
  }
  // Hours are already in time order, which their text is not across a clock change.
  return hourly ? [...map.values()] : [...map.values()].sort((a, b) => a.key < b.key ? -1 : 1);
}

function niceMax(v) {
  if (!(v > 0)) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(v))), f = v / p;
  return (f <= 1 ? 1 : f <= 2 ? 2 : f <= 2.5 ? 2.5 : f <= 5 ? 5 : 10) * p;
}
const axisFmt = (metric) => metric === "cost" ? (v) => "$" + (v >= 10 ? Math.round(v) : +v.toFixed(2)) : fmtTok;

const addDays = (date, n) => { const d = parseYMD(date); d.setUTCDate(d.getUTCDate() + n); return ymd(d); };

// weekCompare is a pure function of the rows and today's date. The current week is
// unfinished, so it is compared with the same weekdays of last week, not all of it.
function weekCompare(rows, today) {
  const monday = bucketKey(today, "week");
  const periods = {
    now: [monday, today],
    same: [addDays(monday, -7), addDays(today, -7)],
    last: [addDays(monday, -7), addDays(monday, -1)],
    prior: [addDays(monday, -14), addDays(monday, -8)],
  };
  const zero = () => ({ cost: 0, tokens: 0, unpriced: 0 });
  const add = (t, r) => { t.cost += r.cost_usd; t.tokens += tokTotal(r.usage); t.unpriced += r.unpriced_tokens || 0; };
  const totals = {}, models = new Map();
  for (const p in periods) totals[p] = zero();
  for (const r of rows) {
    for (const [p, [from, to]] of Object.entries(periods)) {
      if (r.date < from || r.date > to) continue;
      add(totals[p], r);
      if (p !== "now" && p !== "same") continue;
      let m = models.get(seriesKey(r));
      if (!m) models.set(seriesKey(r), m = { model: r.model, source: r.source, now: zero(), same: zero() });
      add(m[p], r);
    }
  }
  return { periods, totals, models: [...models.values()] };
}

// changeText uses neutral arrows: more spend is not "good", so there is no colour coding.
function changeText(cur, prev) {
  if (!prev) return cur ? "new" : "—";
  const pct = Math.round(((cur - prev) / prev) * 100);
  if (!pct) return "no change";
  return (pct > 0 ? "▲ " : "▼ ") + fmtInt(Math.abs(pct)) + "%";
}

function weekAmount(t, metric) {
  if (metric === "tokens") return fmtTok(t.tokens);
  return t.unpriced && !t.cost ? "n/a" : fmtUSD(t.cost) + (t.unpriced ? "+" : "");
}
function weekChange(cur, prev, metric) {
  if (metric === "tokens") return changeText(cur.tokens, prev.tokens);
  // With no price at all on either side there is nothing to compare.
  if ((cur.unpriced && !cur.cost) || (prev.unpriced && !prev.cost)) return "n/a";
  return changeText(cur.cost, prev.cost) + (cur.unpriced || prev.unpriced ? " (partial)" : "");
}

function weekCard(rep, metric) {
  if (!rep || rep.scanning) return null;
  const c = weekCompare(rep.rows, localToday());
  if (!Object.values(c.totals).some((t) => t.tokens || t.cost)) return null;
  const span = ([from, to]) => from === to ? bucketLabel(from, "day") : bucketLabel(from, "day") + " – " + bucketLabel(to, "day");
  const stat = (title, cur, prev, versus) => h("div", { class: "wow-stat" },
    h("div", { class: "l" }, title + " · " + span(c.periods[cur])),
    h("div", { class: "v" }, weekAmount(c.totals[cur], metric), h("span", { class: "chg" }, weekChange(c.totals[cur], c.totals[prev], metric))),
    h("div", { class: "s" }, "vs " + weekAmount(c.totals[prev], metric) + " " + versus + " (" + span(c.periods[prev]) + ")"));

  const size = (t) => metric === "cost" ? t.cost : t.tokens;
  const models = c.models.sort((a, b) => Math.abs(size(b.now) - size(b.same)) - Math.abs(size(a.now) - size(a.same)) || a.model.localeCompare(b.model));
  const th = (t, cls) => h("th", { class: cls || null }, t);
  const table = models.length ? h("table", { class: "utable" },
    h("thead", {}, h("tr", {}, th("Model"), th("Source"), th("Same days last week", "num"), th("This week so far", "num"), th("Change", "num"))),
    h("tbody", {}, models.map((m) => h("tr", {},
      h("td", { class: "mono" }, m.model), h("td", {}, m.source),
      h("td", { class: "num" }, weekAmount(m.same, metric)), h("td", { class: "num" }, weekAmount(m.now, metric)),
      h("td", { class: "num" }, weekChange(m.now, m.same, metric)))))) : null;

  return h("div", { class: "chartcard wow" }, h("h3", {}, "Week over week"),
    h("div", { class: "wow-stats" },
      stat("This week so far", "now", "same", "same days last week"),
      stat("Last full week", "last", "prior", "the week before")),
    table);
}

// The chart is drawn at the width it is displayed at, so its text is not scaled.
const chartWidth = () => Math.max(360, Math.min(1600, $("usageView").clientWidth - 48 - 34));

function usageChart(buckets, gran, metric, hasOther, changes) {
  const W = chartWidth(), H = 280, L = 54, R = 10, T = 12, B = 28;
  const iw = W - L - R, ih = H - T - B, n = buckets.length;
  const total = (b) => b.seg.reduce((a, x) => a + x, 0);
  const max = niceMax(Math.max(...buckets.map(total)));
  const fmt = axisFmt(metric);
  const svg = h("svg:svg", { class: "chart", viewBox: `0 0 ${W} ${H}`, role: "img",
    "aria-label": "Usage by " + gran + ", stacked by model" });
  for (let i = 0; i <= 4; i++) {
    const y = T + ih - (ih * i) / 4;
    svg.append(h("svg:line", { class: "grid", x1: L, x2: W - R, y1: y, y2: y }));
    const t = h("svg:text", { class: "yl", x: L - 8, y: y + 4 }); t.textContent = fmt((max * i) / 4); svg.append(t);
  }
  const slot = iw / n, bw = Math.max(1, slot * (n > 60 ? 0.8 : 0.66));
  const every = Math.max(1, Math.ceil(n / 8));
  buckets.forEach((b, i) => {
    const x = L + i * slot + (slot - bw) / 2;
    let y = T + ih;
    const g = h("svg:g", {});
    b.seg.forEach((v, s) => {
      if (!(v > 0) || (s === TOP_MODELS && !hasOther)) return;
      const hh = Math.max(1, (v / max) * ih);
      y -= hh;
      g.append(h("svg:rect", { class: "seg s" + s, x: x.toFixed(2), y: y.toFixed(2), width: bw.toFixed(2), height: hh.toFixed(2), rx: Math.min(2, bw / 4) }));
    });
    const tip = [bucketTitle(b.key, gran), fmtUSD(b.cost) + (b.unpriced ? "+" : "") + " · " + fmtTok(b.tokens) + " tokens · " + fmtInt(b.requests) + " requests"];
    if (changes && changes[b.key]) tip.push(changes[b.key]);
    const hit = h("svg:rect", { class: "hit", x: (L + i * slot).toFixed(2), y: T, width: slot.toFixed(2), height: ih });
    hit.append(h("svg:title", {}, tip.join("\n")));
    g.append(hit);
    svg.append(g);
    if (i % every === 0) { const t = h("svg:text", { class: "xl", x: (L + i * slot + slot / 2).toFixed(1), y: H - 8 }); t.textContent = bucketLabel(b.key, gran); svg.append(t); }
  });
  return svg;
}

// weekTips gives each weekly bar its change from the week before. A week that the
// range or the history only partly covers is not used as a baseline.
function weekTips(buckets, rep, wow, metric) {
  const tips = {}, current = bucketKey(localToday(), "week");
  const value = (b) => ({ cost: b.cost, tokens: b.tokens, unpriced: b.unpriced });
  buckets.forEach((b, i) => {
    if (b.key === current) {
      if (wow && !wow.scanning) {
        const c = weekCompare(wow.rows, localToday());
        tips[b.key] = weekChange(c.totals.now, c.totals.same, metric) + " vs same days last week";
      }
      return;
    }
    const p = buckets[i - 1];
    if (p && p.key >= (rep.from || p.key)) tips[b.key] = weekChange(value(b), value(p), metric) + " vs week before";
  });
  return tips;
}

function usageEmpty(title, body) {
  return h("div", { class: "usage-empty" }, h("h3", {}, title), h("div", {}, body));
}

function renderUsage() {
  const u = ui.usage, root = $("usageView");
  const hourly = u.days === LAST_DAY, gran = hourly ? "hour" : u.gran;
  const chips = (label, opts, cur, set) => h("div", { class: "seg-group" }, h("span", { class: "lbl" }, label),
    opts.map(([v, text]) => h("button", { class: "chip" + (v === cur ? " on" : ""), type: "button", onclick: () => set(v) }, text)));
  const controls = h("div", { class: "usage-controls" },
    chips("Range", USAGE_RANGES, u.days, (d) => { u.days = d; if (!u.granSet && d !== LAST_DAY) u.gran = DEFAULT_GRAN[d]; saveUsagePrefs(); u.rep = null; renderUsage(); loadUsage(); }),
    hourly ? null : chips("Group by", USAGE_GRANS, u.gran, (g) => { u.gran = g; u.granSet = true; saveUsagePrefs(); renderUsage(); }),
    chips("Show", [["cost", "Cost"], ["tokens", "Tokens"]], u.metric, (m) => { u.metric = m; saveUsagePrefs(); renderUsage(); }));

  const rep = u.rep;
  if (!rep) { root.replaceChildren(controls, usageEmpty(u.err ? "Could not load usage" : "Loading…", u.err || "")); return; }
  if (rep.scanning) { root.replaceChildren(controls, usageEmpty("Scanning transcripts…", "Reading your Claude Code and Codex session logs. This only takes a moment.")); return; }
  const week = weekCard(u.wow, u.metric);
  if (!rep.rows.length) {
    root.replaceChildren(controls, ...(week ? [week] : []), usageEmpty("No usage in this range",
      rep.files ? "Try a longer range." : "No transcripts or reports yet. History is read from ~/.claude/projects and ~/.codex/sessions, and saved from agents that report over the API."));
    return;
  }

  const models = usageModels(rep.rows, u.metric);
  const shown = models.filter((m) => (u.metric === "cost" ? m.cost : m.tokens) > 0);
  const buckets = usageBuckets(rep, gran, u.metric, shown);
  const sum = (f) => models.reduce((a, m) => a + f(m), 0);
  const cost = sum((m) => m.cost), tokens = sum((m) => m.tokens), reqs = sum((m) => m.requests), unpriced = sum((m) => m.unpriced);
  const peak = buckets.reduce((a, b) => (b.cost > a.cost ? b : a), buckets[0]);
  // How many days, or hours, the average is over.
  const span = hourly ? rep.hours.length : Math.max(1, Math.round((parseYMD(localToday()) - parseYMD(rep.from)) / 864e5) + 1);
  const unit = hourly ? "hour" : "day";
  const tile = (cls, v, label, tip) => h("div", { class: "tile " + cls, title: tip || null }, h("div", { class: "v" }, v), h("div", { class: "l" }, label));
  const tiles = h("div", { class: "summary" },
    tile("t-cost", fmtUSD(cost) + (unpriced ? "+" : ""), unpriced ? "Cost (partial)" : "Cost", unpriced ? fmtTok(unpriced) + " tokens have no price entry and are not in this total" : null),
    tile("t-tokens", fmtTok(tokens), "Tokens"),
    tile("t-agents", fmtInt(reqs), "Requests", "From transcripts; reports carry no request count"),
    tile("t-active", fmtUSD(cost / span), "Avg cost / " + unit, "Over " + span + " " + unit + "s"),
    tile("t-waiting", peak.cost > 0 ? fmtUSD(peak.cost) : "—", "Peak " + gran, peak.cost > 0 ? bucketTitle(peak.key, gran) : null));

  const legend = h("div", { class: "ulegend" });
  const twice = (name) => models.filter((m) => m.model === name).length > 1;
  shown.slice(0, TOP_MODELS).forEach((m, i) => legend.append(h("span", { class: "s" + i }, h("span", { class: "sw" }),
    twice(m.model) ? m.model + " (" + m.source + ")" : m.model)));
  const hasOther = shown.length > TOP_MODELS;
  if (hasOther) legend.append(h("span", { class: "s5" }, h("span", { class: "sw" }), "Other (" + (shown.length - TOP_MODELS) + ")"));
  const note = u.metric === "cost" && unpriced > 0
    ? h("div", { class: "footnote" }, "Models with no price entry (for example Codex models) are counted in tokens but not in cost. Switch to Tokens to see them, or add prices in the config's ",
        h("code", {}, "pricing"), " section.")
    : null;
  const card = shown.length
    ? h("div", { class: "chartcard" }, usageChart(buckets, gran, u.metric, hasOther,
        gran === "week" ? weekTips(buckets, rep, u.wow, u.metric) : null), legend)
    : usageEmpty("Nothing to chart in " + (u.metric === "cost" ? "cost" : "tokens"),
        u.metric === "cost" ? "None of the models in this range have a price entry. Switch to Tokens to see them." : "No tokens in this range.");

  const th = (t, cls) => h("th", { class: cls || null }, t);
  const table = h("table", { class: "utable" },
    h("thead", {}, h("tr", {}, th("Model"), th("Source"), th("Requests", "num"), th("Tokens", "num"), th("Cost", "num"))),
    h("tbody", {}, models.map((m) => h("tr", {},
      h("td", { class: "mono" }, m.model), h("td", {}, m.source),
      h("td", { class: "num" + (m.source === "report" ? " na" : "") }, m.source === "report" ? "n/a" : fmtInt(m.requests)), h("td", { class: "num" }, fmtTok(m.tokens)),
      h("td", { class: "num" + (m.cost === 0 && m.unpriced ? " na" : "") }, m.cost === 0 && m.unpriced ? "n/a" : fmtUSD(m.cost) + (m.unpriced ? "+" : ""))))));

  const when = rep.generated_at && !rep.generated_at.startsWith("0001") ? " · updated " + ago(rep.generated_at) : "";
  const foot = h("div", { class: "footnote" },
    `Read from ${fmtInt(rep.files)} transcript file${rep.files === 1 ? "" : "s"} on this machine (Claude Code and Codex CLI)${when}. ` +
    "Agents that report over the API are included from the time agentctl began saving their reports. Days use this machine's time zone (" + rep.tz + "); weeks start on Monday." +
    (hourly ? " The 24 hours end with the current, unfinished one." : ""));
  root.replaceChildren(controls, tiles, ...(week ? [week] : []), card, ...(note ? [note] : []), table, foot);
}

function saveUsagePrefs() {
  const u = ui.usage;
  try { localStorage.setItem("agentctl.usage", JSON.stringify({ days: u.days, gran: u.gran, metric: u.metric })); } catch (_) { /* ignore */ }
}

async function loadUsage() {
  const u = ui.usage;
  clearTimeout(u.timer);
  const days = u.days;
  try {
    // The comparison has its own request so the selected range cannot cut it short.
    const [rep, wow] = await Promise.all([api("/api/v1/usage?" + (days === LAST_DAY ? "hours=24" : "days=" + days)), api("/api/v1/usage?days=" + WOW_DAYS)]);
    if (days !== u.days) return;
    u.rep = rep; u.wow = wow; u.err = null;
  }
  catch (e) { if (days !== u.days) return; u.err = e.message; }
  if (ui.view !== "usage") return;
  renderUsage();
  // Poll quickly while the first scan runs, then just keep the numbers fresh.
  u.timer = setTimeout(loadUsage, u.rep && u.rep.scanning ? 1500 : 30000);
}

function setView(v) {
  if (v === ui.view) return;
  ui.view = v;
  // Per tab, so a reload stays here while a newly opened dashboard starts on Live.
  try { sessionStorage.setItem("agentctl.view", v); } catch (_) { /* ignore */ }
  const usage = v === "usage";
  if (ui.selected) select(null);
  $("tabLive").classList.toggle("on", !usage); $("tabLive").setAttribute("aria-pressed", String(!usage));
  $("tabUsage").classList.toggle("on", usage); $("tabUsage").setAttribute("aria-pressed", String(usage));
  $("app").classList.toggle("hidden", usage);
  $("usageView").classList.toggle("hidden", !usage);
  document.querySelector(".search").classList.toggle("hidden", usage);
  clearTimeout(ui.usage.timer);
  if (usage) { renderUsage(); loadUsage(); }
}

// ---- main ----------------------------------------------------------------
async function main() {
  initTheme();
  $("theme").addEventListener("click", toggleTheme);
  $("help").addEventListener("click", () => $("shortcuts").showModal());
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
  $("tabs").classList.remove("hidden");
  $("tabLive").addEventListener("click", () => setView("live"));
  $("tabUsage").addEventListener("click", () => setView("usage"));
  if (ui.state) applyState(ui.state);
  let view = null;
  try { view = sessionStorage.getItem("agentctl.view"); } catch (_) { /* ignore */ }
  if (view === "usage") setView(view);
  for (const id of ["filter", "showExited", "showMcp"]) $(id).addEventListener("input", () => ui.state && renderBoard());
  $("sort").addEventListener("change", (ev) => { ui.sort = ev.target.value; if (ui.state) renderBoard(); });
  $("feedType").addEventListener("change", renderFeed);
  $("feedPause").addEventListener("click", (ev) => {
    ui.feedPaused = !ui.feedPaused;
    ev.target.textContent = ui.feedPaused ? "Resume" : "Pause";
    if (!ui.feedPaused) renderFeed();
  });
  $("feedScope").addEventListener("click", () => {
    if (!ui.selected) { toast("Open an agent first to scope the feed to it"); return; }
    setScope(!ui.feedScoped);
    renderFeed();
  });
  $("scrim").addEventListener("click", () => select(null));
  $("feedToggle").addEventListener("click", () => setFeedCollapsed(!ui.feedCollapsed, true));
  let saved = null;
  try { saved = localStorage.getItem("agentctl.feedCollapsed"); } catch (_) { /* ignore */ }
  // Narrow windows start with the tray collapsed to its rail; an explicit choice always wins.
  setFeedCollapsed(saved === null ? matchMedia("(max-width: 1100px)").matches : saved === "1", false);
  // The whole collapsed rail is a click target, not just the small button. Clicks on the
  // button itself are excluded: it has already toggled, and this handler runs after it
  // on the same event, so it would undo a collapse.
  $("feedPanel").addEventListener("click", (ev) => {
    if (ui.feedCollapsed && ev.target.closest(".feed-head") && !ev.target.closest("#feedToggle")) setFeedCollapsed(false, true);
  });
  document.addEventListener("keydown", onKey);
  let resizing = 0;
  addEventListener("resize", () => { clearTimeout(resizing); resizing = setTimeout(() => ui.view === "usage" && renderUsage(), 150); });
  // Re-render periodically so relative times ("up 5m") stay fresh between states.
  setInterval(() => ui.state && renderBoard(), 15000);
  connect();
}

main();
