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
const DONE = { pause: "Paused", resume: "Resumed", terminate: "Stop signal sent to", kill: "Killed", focus: "Focused" };

async function act(agent, action) {
  if (action === "kill" && !(await confirmDialog(`Kill ${agent.name}?`,
    `Sends SIGKILL to pid ${agent.pid} and its entire process tree.\nUnsaved agent state will be lost.`, "Kill"))) return;
  if (action === "terminate" && !(await confirmDialog(`Stop ${agent.name}?`,
    `Sends SIGTERM to pid ${agent.pid}. The agent may take a moment to exit.`, "Stop"))) return;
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
      class: "btn small" + (d.danger ? " danger" : ""), title: d.tip, type: "button",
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

// ---- cards ---------------------------------------------------------------
const RANK = { waiting: 0, error: 1, active: 2, stale: 3, paused: 4, idle: 5, zombie: 6, exited: 9 };

function matches(a, q) {
  if (!q) return true;
  return [a.name, a.cwd, a.model, String(a.pid || ""), a.cmdline, a.id, a.status, ...Object.values(a.meta || {})]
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
  const events = ui.feed.filter((e) => e.agent_id === a.id).slice(-8).reverse();
  const live = !a.exited_at;
  const rows = [
    ["status", `${a.status}${a.status_note ? " — " + a.status_note : ""}`],
    ["id", a.id],
    ["pid", a.pid ? `${a.pid}  (${a.procs} proc${a.procs === 1 ? "" : "s"}, uid ${a.uid})` : null],
    ["started", validTime(a.started_at) ? new Date(a.started_at).toLocaleString() : null],
    ["cwd", a.cwd], ["tty", [a.tty, a.tmux_pane && "tmux " + a.tmux_pane].filter(Boolean).join("  ")],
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
function feedItem(e) {
  return h("li", { class: e.sub ? "sub-agent" : "", onclick: () => ui.state && ui.state.agents.some((a) => a.id === e.agent_id) && select(e.agent_id) },
    h("time", { title: new Date(e.time).toLocaleString() }, clock(e.time)),
    h("div", { class: "who" }, h("span", { class: "t t-" + e.type }, e.type), e.agent_name),
    h("div", { class: "msg" }, e.summary));
}

function feedFilter(e) {
  const t = $("feedType").value;
  if (t && e.type !== t) return false;
  return !(ui.feedScoped && ui.selected && e.agent_id !== ui.selected);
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
  renderSummary(); renderWarnings(); renderBoard(); renderDrawer();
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
  switch (ev.key) {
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
  if (ui.state) applyState(ui.state);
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
  // Re-render periodically so relative times ("up 5m") stay fresh between states.
  setInterval(() => ui.state && renderBoard(), 15000);
  connect();
}

main();
