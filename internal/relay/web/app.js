"use strict";

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

const $ = (sel, root = document) => root.querySelector(sel);

// h builds an element. Text is always set as text, never parsed as HTML.
function h(tag, attrs = {}, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === "class") el.className = v;
    else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k === "dataset") Object.assign(el.dataset, v);
    else if (v === true) el.setAttribute(k, "");
    else el.setAttribute(k, v);
  }
  for (const c of children.flat()) {
    if (c === undefined || c === null || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

async function api(method, path, body) {
  const opts = { method, headers: { "X-Relay-Admin": "1" }, credentials: "same-origin" };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(path, opts);
  let data = null;
  try { data = await res.json(); } catch { /* empty body */ }
  if (res.status === 401 && data) signedOut();
  if (!res.ok) throw Object.assign(new Error((data && data.error) || `HTTP ${res.status}`), { status: res.status });
  return data;
}

// signedOut offers to sign in again after an OpenID Connect session ended. It
// does not leave the page by itself: there may be unsaved changes on it.
function signedOut() {
  $("#banners").replaceChildren(h("div", { class: "banner bad" },
    h("p", {}, "You are signed out. Signing in again reloads the page; unsaved changes are lost."),
    h("a", { class: "btn small", href: "/oidc/login" }, "Sign in")));
}

let toastTimer;
function toast(msg) {
  const t = $("#toast");
  t.textContent = msg;
  t.classList.add("show");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => t.classList.remove("show"), 3500);
}

function ago(iso) {
  if (!iso) return "never";
  const s = Math.max(0, Math.round((Date.now() - new Date(iso).getTime()) / 1000));
  return duration(s) + " ago";
}

function duration(s) {
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const hh = Math.floor(m / 60);
  if (hh < 48) return `${hh}h ${m % 60}m`;
  return `${Math.floor(hh / 24)}d ${hh % 24}h`;
}

// fmtTime shows a server timestamp in the relay's own time zone (TZ in the
// container), as the process log does, not in the browser's: the server writes
// local times with their offset, and that wall-clock time is what is shown.
function fmtTime(iso) {
  const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})/.exec(iso || "");
  if (!m) return new Date(iso).toLocaleString();
  const wall = new Date(Date.UTC(+m[1], +m[2] - 1, +m[3], +m[4], +m[5], +m[6]));
  return wall.toLocaleString(undefined, { timeZone: "UTC", month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });
}

// ---------------------------------------------------------------------------
// Tabs
// ---------------------------------------------------------------------------

function showTab(name) {
  for (const b of document.querySelectorAll(".tabs button")) {
    b.setAttribute("aria-selected", String(b.dataset.tab === name));
  }
  for (const s of document.querySelectorAll(".tab")) s.hidden = s.id !== "tab-" + name;
  if (location.hash !== "#" + name) history.replaceState(null, "", "#" + name);
  if (name === "config" && !configLoaded) loadConfig();
  if (name === "logs") loadLogs();
  if (name === "plan") loadPlan(false);
  if (name === "messages") loadMessages();
}

document.addEventListener("click", (e) => {
  const tab = e.target.closest("[data-tab]");
  if (tab) showTab(tab.dataset.tab);
  const go = e.target.closest("[data-goto]");
  if (go) showTab(go.dataset.goto);
});

// ---------------------------------------------------------------------------
// Status
// ---------------------------------------------------------------------------

let lastStatus = null;

function setCard(id, level, rows) {
  const card = document.getElementById(id);
  card.querySelector("[data-dot]").className = "dot " + (level || "");
  const dl = card.querySelector("[data-body]");
  dl.replaceChildren(...rows.filter(Boolean).flatMap(([k, v]) => [h("dt", {}, k), h("dd", {}, v)]));
}

function renderBanners(st) {
  const box = $("#banners");
  const items = [];
  if (st.config_error) {
    items.push(h("div", { class: "banner bad" },
      h("p", {}, "Config problem: " + st.config_error),
      h("button", { type: "button", class: "btn small", onclick: () => showTab("config") }, "Open config")));
  }
  if (st.state === "stopped") {
    items.push(h("div", { class: "banner bad" },
      h("p", {}, "The relay is stopped" + (st.error ? ": " + st.error : ".")),
      h("button", { type: "button", class: "btn small", onclick: restart }, "Restart relay")));
  }
  if (st.state === "retrying") {
    const when = st.retry_in_seconds > 0 ? `in ${duration(st.retry_in_seconds)}` : "now";
    items.push(h("div", { class: "banner warn" },
      h("p", {}, `The relay stopped on an error that may pass on its own, and starts again ${when}` + (st.error ? ": " + st.error : ".")),
      h("button", { type: "button", class: "btn small", onclick: startRelay }, "Retry now")));
  }
  if (st.state === "paused") {
    items.push(h("div", { class: "banner warn" },
      h("p", {}, "The relay was stopped from this page. Messages are not relayed until you start it again."),
      h("button", { type: "button", class: "btn small", onclick: startRelay }, "Start relay")));
  }
  if (st.garmin.session_mismatch || (st.relay && st.relay.account && st.garmin.phone && digits(st.relay.account) !== digits(st.garmin.phone))) {
    const acct = (st.relay && st.relay.account) || st.garmin.session_phone;
    items.push(h("div", { class: "banner bad" },
      h("p", {}, `The Garmin session is for ${acct}, but the configured phone number is ${st.garmin.phone}. Log in with ${st.garmin.phone} to switch accounts.`),
      h("button", { type: "button", class: "btn small", onclick: () => showTab("login") }, "Log in")));
  }
  if (st.state === "stopped" && !st.garmin.session_saved) {
    items.push(h("div", { class: "banner warn" },
      h("p", {}, "No Garmin session is saved yet. Log in to Garmin Messenger first."),
      h("button", { type: "button", class: "btn small", onclick: () => showTab("login") }, "Log in")));
  }
  if (st.restart_needed) {
    items.push(h("div", { class: "banner warn" },
      h("p", {}, "The config was saved after the relay started. Restart to apply it."),
      h("button", { type: "button", class: "btn small", onclick: restart }, "Restart now")));
  }
  box.replaceChildren(...items);
}

function digits(s) { return String(s || "").replace(/\D/g, ""); }

function renderStatus(st) {
  lastStatus = st;
  $("#version").textContent = `garmin-openwa-relay ${st.version} · up ${duration(st.uptime_seconds)}`;

  $("#signed-in").hidden = !st.user;
  $("#user").textContent = st.user || "";

  const pill = $("#state-pill");
  const relay = st.relay;
  let level = "", label = st.state;
  if (st.state === "running" && relay) {
    level = relay.health === "ok" ? "ok" : relay.health === "degraded" ? "warn" : "bad";
    label = relay.health === "ok" ? "Relaying" : relay.health === "degraded" ? "Garmin reconnecting" : "Garmin down";
  } else if (st.state === "starting") {
    level = "warn"; label = "Starting…";
  } else if (st.state === "retrying") {
    level = "warn"; label = "Retrying…";
  } else if (st.state === "stopped") {
    level = "bad"; label = "Stopped";
  } else if (st.state === "paused") {
    level = "warn"; label = "Stopped from this page";
  }
  pill.className = "pill " + level;
  pill.textContent = label;
  const live = st.state === "running" || st.state === "starting" || st.state === "retrying";
  const power = $("#power-btn");
  power.textContent = live ? "Stop relay" : "Start relay";
  power.onclick = live ? stopRelay : startRelay;
  $("#restart-btn").hidden = !live;

  renderBanners(st);

  // Garmin
  let gLevel = "", gState = "Not running";
  if (relay) {
    if (relay.garmin_connected) { gLevel = "ok"; gState = "Connected"; }
    else if (relay.health === "unhealthy") { gLevel = "bad"; gState = `Disconnected for ${duration(relay.garmin_down_seconds || 0)}`; }
    else { gLevel = "warn"; gState = relay.garmin_down_seconds ? `Reconnecting (${duration(relay.garmin_down_seconds)})` : "Connecting…"; }
  } else if (!st.garmin.session_saved) {
    gLevel = "bad"; gState = "Not logged in";
  }
  setCard("card-garmin", gLevel, [
    ["State", gState],
    ["Account", (relay && relay.account) || st.garmin.session_phone || st.garmin.phone || "—"],
    ["Configured phone", st.garmin.phone || "—"],
    st.garmin.email && ["Email", st.garmin.email],
    ["Session", !st.garmin.session_saved ? "None (log in)" : st.garmin.session_mismatch ? `For ${st.garmin.session_phone}: log in again` : "Saved"],
    relay && ["Relay started", ago(relay.started_at)],
  ]);

  // OpenWA
  const p = st.openwa.probe;
  let oLevel = "", oState = "Not checked";
  if (p) {
    if (p.ready) { oLevel = "ok"; oState = "Ready"; }
    else if (p.reachable && p.status) { oLevel = "warn"; oState = `Session ${p.status} (pair it in the OpenWA dashboard)`; }
    else { oLevel = "bad"; oState = p.reachable ? "Error" : "Unreachable"; }
  }
  setCard("card-openwa", oLevel, [
    ["State", oState],
    ["Session", p && p.name ? `${p.name}` : st.openwa.session || "—"],
    p && p.phone && ["WhatsApp", p.phone],
    ["Gateway", h("span", { class: "mono" }, st.openwa.url || "—")],
    p && p.error && ["Error", p.error],
    p && p.reachable && p.status && ["Session control", sessionButton(p)],
  ]);

  // Webhook
  let wLevel = "", wState = "Unknown";
  if (p) {
    if (p.webhook === "registered") { wLevel = "ok"; wState = "Registered and active"; }
    else if (p.webhook === "inactive") { wLevel = "warn"; wState = "Registered but inactive"; }
    else if (p.webhook === "missing") {
      wLevel = st.webhook.register ? "warn" : "bad";
      wState = st.webhook.register ? "Not registered yet (the relay registers it at start)" : "Not registered in OpenWA";
    } else if (!p.reachable || p.error) { wLevel = ""; wState = "Unknown (OpenWA not reachable)"; }
  }
  setCard("card-webhook", wLevel, [
    ["State", wState],
    ["OpenWA posts to", h("span", { class: "mono" }, st.webhook.url || "—")],
    ["Relay listens on", h("span", { class: "mono" }, st.webhook.listen || "—")],
    ["Auto-register", st.webhook.register ? "Yes" : "No"],
    p && p.webhook_error && ["Error", p.webhook_error],
  ]);

  // Traffic
  const t = relay ? relay.traffic : null;
  const stat = (label, n, fails, last) => h("div", { class: "stat" },
    h("span", { class: "label" }, label),
    h("span", { class: "value" }, t ? n : "—"),
    h("span", { class: "meta" }, t ? "Last: " + ago(last) : "Relay not running"),
    t && fails ? h("span", { class: "meta bad" }, `${fails} failed`) : null);
  $("#traffic-since").textContent = t ? "since " + fmtTime(t.since) : "";
  $("#traffic").replaceChildren(
    stat("Garmin → WhatsApp", t && t.garmin_to_whatsapp, t && t.garmin_to_whatsapp_failed, t && t.last_garmin_to_whatsapp),
    stat("WhatsApp → Garmin", t && t.whatsapp_to_garmin, t && t.whatsapp_to_garmin_failed, t && t.last_whatsapp_to_garmin));
  if (relay && relay.waiting) $("#traffic").append(h("div", { class: "stat" },
    h("span", { class: "label" }, "Waiting"), h("span", { class: "value" }, relay.waiting),
    h("span", { class: "meta" }, "Tried again until the other side can be reached")));
  $("#clear-fails").hidden = !(t && (t.garmin_to_whatsapp_failed || t.whatsapp_to_garmin_failed));

  // Chats
  const rows = [];
  const testBtn = (chat) => h("button", { type: "button", class: "btn small", onclick: (e) => sendTest(chat, e.currentTarget) }, "Send test");
  for (const m of st.mappings) {
    rows.push(h("tr", {}, h("td", {}, "Mapping"), h("td", {}, m.name || "—"), h("td", { class: "mono" }, m.garmin), h("td", { class: "mono" }, m.whatsapp), h("td", {}, testBtn(m.whatsapp))));
  }
  for (const r of st.routes) {
    (r.whatsapp || []).forEach((w, i) => {
      rows.push(h("tr", {}, h("td", {}, i === 0 ? "Route" : ""), h("td", {}, i === 0 ? r.name || "—" : ""),
        h("td", { class: "mono" }, i === 0 ? (r.garmin || []).join(", ") : ""), h("td", { class: "mono" }, w), h("td", {}, testBtn(w))));
    });
  }
  if (st.fallback) rows.push(h("tr", {}, h("td", {}, "Fallback"), h("td", {}, "—"), h("td", {}, "any other sender"), h("td", { class: "mono" }, st.fallback), h("td", {}, testBtn(st.fallback))));
  if (st.alerts) rows.push(h("tr", {}, h("td", {}, "Alerts"), h("td", {}, "—"), h("td", {}, "—"), h("td", { class: "mono" }, st.alerts), h("td", {}, testBtn(st.alerts))));
  if (!rows.length) rows.push(h("tr", {}, h("td", { colspan: "5", class: "empty" }, "No chats configured.")));
  $("#chats tbody").replaceChildren(...rows);
  // Label each cell with its column header, for the stacked phone layout.
  const heads = [...document.querySelectorAll("#chats thead th")].map((th) => th.textContent);
  for (const tr of document.querySelectorAll("#chats tbody tr")) {
    [...tr.cells].forEach((td, i) => { if (heads[i] && td.colSpan === 1) td.dataset.label = heads[i]; });
  }

  const phone = $("#otp-request [name=phone]");
  if (!phone.value && st.garmin.phone) phone.value = st.garmin.phone;
}

async function refreshStatus(force) {
  try {
    renderStatus(await api("GET", "/api/status" + (force ? "?refresh=1" : "")));
  } catch (e) {
    $("#state-pill").className = "pill bad";
    $("#state-pill").textContent = e.status === 401 ? "Signed out" : "Admin page unreachable";
  }
  try {
    const logs = await api("GET", "/api/logs");
    renderRecentProblems(logs);
    if (!$("#tab-logs").hidden) renderLogs(logs);
    if (!$("#tab-messages").hidden) await loadMessages();
  } catch { /* shown by the status pill */ }
}

function logItem(e) {
  return h("li", {},
    h("span", { class: "t" }, fmtTime(e.time)),
    h("span", { class: "l " + e.level }, e.level),
    h("span", {}, e.message, e.attrs ? h("span", { class: "a mono" }, e.attrs) : null));
}

function renderRecentProblems(logs) {
  const probs = logs.filter((e) => e.level === "WARN" || e.level === "ERROR").slice(-6).reverse();
  $("#recent-problems").replaceChildren(...(probs.length ? probs.map(logItem) : [h("li", { class: "empty" }, "Nothing to report.")]));
}

const levelRank = { DEBUG: 0, INFO: 1, WARN: 2, ERROR: 3 };
function renderLogs(logs) {
  const min = levelRank[$("#log-level").value] ?? 1;
  const list = logs.filter((e) => (levelRank[e.level] ?? 1) >= min).reverse();
  $("#logs").replaceChildren(...(list.length ? list.map(logItem) : [h("li", { class: "empty" }, "No log records yet.")]));
}

async function loadLogs() {
  try { renderLogs(await api("GET", "/api/logs")); } catch (e) { toast(e.message); }
}
$("#log-level").addEventListener("change", loadLogs);

// ---------------------------------------------------------------------------
// Messages
// ---------------------------------------------------------------------------

const MSG_STATUS = {
  waiting: ["warn", "Waiting"], sent: ["", "Sent"], delivered: ["ok", "Delivered"],
  read: ["ok", "Read"], failed: ["bad", "Failed"], dropped: ["bad", "Not forwarded"],
};

function messageItem(m) {
  const [level, label] = MSG_STATUS[m.status] || ["", m.status];
  const who = m.name && m.name !== m.garmin ? m.name : "";
  const garmin = h("span", { class: "mono" }, m.garmin || "unknown sender");
  const chat = m.chat ? h("span", { class: "mono" }, m.chat) : "no chat configured for this sender";
  return h("li", {},
    h("div", { class: "msghead" },
      h("span", {}, who ? h("strong", {}, who + " ") : null,
        ...(m.to === "whatsapp" ? [garmin, " → ", chat] : [chat, " → ", garmin])),
      h("span", { class: "pill " + level }, label)),
    h("p", { class: "msgtext" }, m.kind ? h("em", {}, `[${m.kind}] `) : null, m.text || ""),
    m.error ? h("p", { class: "msgerr" }, m.error) : null,
    h("p", { class: "msgtime" }, fmtTime(m.time), m.sent_at && new Date(m.time) - new Date(m.sent_at) > 120000 ? `, written ${fmtTime(m.sent_at)}` : ""));
}

let messagesShown = "";

async function loadMessages() {
  let data;
  try { data = await api("GET", "/api/messages"); } catch (e) { toast(e.message); return; }
  const filter = $("#msg-filter").value;
  // Redraw only on a change: it would drop a text selection.
  const now = filter + JSON.stringify(data);
  if (now === messagesShown) return;
  messagesShown = now;
  $("#messages-hint").textContent = data.days > 0
    ? `Messages of the last ${data.days} days, newest first, at most 1000. They are stored on the relay with their text and positions; the number of days is on the Config tab (0 keeps none).`
    : "No history is kept (History on the Config tab is 0 days).";
  $("#clear-messages").hidden = !data.messages.length;
  const list = data.messages.filter((m) => !filter || m.to === filter || (filter === "open" && ["waiting", "failed", "dropped"].includes(m.status)));
  $("#messages").replaceChildren(...(list.length ? list.map(messageItem) : [h("li", { class: "empty" }, "No messages.")]));
}
$("#msg-filter").addEventListener("change", loadMessages);

$("#clear-messages").addEventListener("click", async (e) => {
  if (!confirm("Delete the whole message history on this page? Messages that wait for delivery are still delivered, and nothing is deleted in WhatsApp or Garmin.")) return;
  const btn = e.currentTarget;
  btn.disabled = true;
  try {
    await api("DELETE", "/api/messages");
    await loadMessages();
  } catch (err) {
    toast("Could not delete: " + err.message);
  } finally {
    btn.disabled = false;
  }
});

async function sendTest(chat, btn) {
  btn.disabled = true;
  try {
    await api("POST", "/api/test-whatsapp", { chat });
    toast(`Test message sent to ${chat}`);
  } catch (e) {
    toast(`Test to ${chat} failed: ${e.message}`);
  } finally {
    btn.disabled = false;
  }
}

async function restart() {
  const btn = $("#restart-btn");
  btn.disabled = true;
  try {
    await api("POST", "/api/restart");
    toast("Restarting the relay…");
    setTimeout(() => refreshStatus(true), 1500);
  } catch (e) {
    toast("Restart failed: " + e.message);
  } finally {
    setTimeout(() => { btn.disabled = false; }, 1500);
  }
}
$("#restart-btn").addEventListener("click", restart);

$("#logout-btn").addEventListener("click", async () => {
  try {
    location.href = (await api("POST", "/api/logout")).next;
  } catch (e) {
    toast("Sign out failed: " + e.message);
  }
});

async function stopRelay() {
  if (!confirm("Stop the relay? Garmin and WhatsApp messages are not relayed until you start it again. The admin page keeps running.")) return;
  try {
    await api("POST", "/api/stop");
    toast("Stopping the relay…");
    setTimeout(() => refreshStatus(true), 1000);
  } catch (e) {
    toast("Stop failed: " + e.message);
  }
}

async function startRelay() {
  try {
    await api("POST", "/api/start");
    toast("Starting the relay…");
    setTimeout(() => refreshStatus(true), 1500);
  } catch (e) {
    toast("Start failed: " + e.message);
  }
}

// OpenWA states in which the WhatsApp session is not connected or connecting.
const SESSION_DOWN = ["stopped", "disconnected", "failed", "logged_out", "idle", "created"];

function sessionButton(p) {
  const down = SESSION_DOWN.includes(String(p.status).toLowerCase());
  return h("button", { type: "button", class: "btn small", onclick: (e) => sessionAction(down ? "start" : "stop", p, e.currentTarget) },
    down ? "Start session" : "Stop session");
}

async function sessionAction(action, p, btn) {
  if (action === "stop" && !confirm(`Stop the WhatsApp session "${p.name || "?"}" in OpenWA?\n\nThis disconnects WhatsApp for everything that uses this session, not just the relay. The pairing is kept: Start session reconnects it without a new QR scan.`)) return;
  btn.disabled = true;
  try {
    await api("POST", "/api/openwa/session/" + action);
    toast(action === "start" ? "WhatsApp session starting…" : "WhatsApp session stopped");
    await refreshStatus(true);
  } catch (e) {
    toast(`Session ${action} failed: ${e.message}`);
    btn.disabled = false;
  }
}

$("#clear-fails").addEventListener("click", async (e) => {
  const btn = e.currentTarget;
  btn.disabled = true;
  try {
    await api("POST", "/api/traffic/reset-fails");
    await refreshStatus(false);
  } catch (err) {
    toast("Could not clear: " + err.message);
  } finally {
    btn.disabled = false;
  }
});

// ---------------------------------------------------------------------------
// Config editor
// ---------------------------------------------------------------------------

let configLoaded = false;
let secretsSet = {};

// A header list, shown under a section's fields. Names come with a dropdown
// of common choices and accept any other name too.
function headerList(help, suggestions) {
  return {
    key: "headers", title: "Custom headers", help, two: true,
    cols: [
      { key: "name", label: "Header", placeholder: "Pick or type a name", options: suggestions },
      { key: "value", label: "Value", secret: true },
    ],
  };
}
const AUTH_HEADERS = ["Authorization", "CF-Access-Client-Id", "CF-Access-Client-Secret", "Proxy-Authorization"];

// Field kinds: text, number, bool, secret, select, csv (a list of strings),
// phone (international number, checked with phoneError before saving).
const SECTIONS = [
  { title: "Garmin", key: "garmin", fields: [
    { key: "phone", label: "Phone number", kind: "phone", required: true, help: "The relay's Garmin Messenger account, with + and country code (e.g. +32470123456)." },
    { key: "email", label: "Account email", help: "Optional. The Garmin account's email address, shown on this page only." },
    { key: "session_dir", label: "Session directory", help: "Where the Garmin login is stored." },
  ] },
  { title: "Plan", key: "plan", fields: [
    { key: "phone", label: "Plan account phone", kind: "phone", help: "Optional, with + and country code. The Garmin account whose inReach plan the Plan tab shows, usually the inReach that writes to the relay. Logs in separately." },
    { key: "session_dir", label: "Plan session directory", help: "Where the plan account's login is stored. Must differ from the Garmin session directory." },
  ] },
  { title: "OpenWA", key: "openwa", fields: [
    { key: "url", label: "Gateway URL", help: "e.g. http://openwa:2785" },
    { key: "api_key", label: "API key", kind: "secret", help: "Operator role." },
    { key: "session", label: "Session", help: "Name or UUID of the WhatsApp session in OpenWA." },
    { key: "max_media_mb", label: "Max media (MB)", kind: "number", help: "Largest WhatsApp attachment sent to Garmin." },
  ], lists: [headerList(
    "Sent with every request from the relay to OpenWA, e.g. a Cloudflare Access service token or a token for another proxy in front of OpenWA. Values are never shown: leave one blank to keep it.",
    [...AUTH_HEADERS, "X-Forwarded-For", "User-Agent"])] },
  { title: "Webhook", key: "openwa.webhook", fields: [
    { key: "listen", label: "Listen address", help: "e.g. :8090" },
    { key: "path", label: "Path" },
    { key: "url", label: "URL OpenWA posts to", help: "e.g. http://relay:8090/webhooks/openwa" },
    { key: "secret", label: "Signing secret", kind: "secret", required: true, help: "16+ characters." },
    { key: "register", label: "Register the webhook in OpenWA at start", kind: "bool" },
  ], lists: [headerList(
    "Sent by OpenWA with each delivery to the relay, e.g. when the relay is behind a proxy that wants a token. Set when the relay registers the webhook. Values are never shown: leave one blank to keep it.",
    [...AUTH_HEADERS, "X-Webhook-Token"])] },
  { title: "Mappings", key: "mappings", kind: "list",
    help: "One Garmin sender ↔ one WhatsApp chat. Messages flow both ways.",
    cols: [
      { key: "name", label: "Name", placeholder: "Dad (inReach)" },
      { key: "garmin", label: "Garmin address", placeholder: "+4798765432 or name@example.com" },
      { key: "whatsapp", label: "WhatsApp chat", placeholder: "4791234567@c.us or +47 912 34 567" },
    ] },
  { title: "Routes", key: "routes", kind: "list",
    help: "Route by recipient: a message sent from the inReach to the relay and to one of these addresses is posted in every listed chat. Separate several values with commas.",
    cols: [
      { key: "name", label: "Name", placeholder: "Family" },
      { key: "garmin", label: "Garmin recipients", placeholder: "mom@example.com, +4791111111", list: true },
      { key: "whatsapp", label: "WhatsApp chats", placeholder: "120363…@g.us, +47 922 22 222", list: true },
    ] },
  { title: "Fallback", key: "fallback", fields: [
    { key: "whatsapp", label: "Catch-all chat", help: "For Garmin senders without a mapping. Empty drops them." },
  ] },
  { title: "Forwarding", key: "forwarding", fields: [
    { key: "forward_text", label: "Forward text", kind: "bool" },
    { key: "forward_media", label: "Forward media", kind: "bool" },
    { key: "forward_location", label: "Forward locations", kind: "bool" },
    { key: "prefix_sender_name", label: "Prefix group messages with the sender's name", kind: "bool" },
    { key: "mark_satellite", label: "Mark satellite messages with 🛰️", kind: "bool" },
    { key: "delivery_status", label: "React with ✅ in WhatsApp once Garmin reports a message delivered", kind: "bool" },
    { key: "commands", label: "Answer /last, /status and /help in WhatsApp", kind: "bool" },
    { key: "catch_up_hours", label: "Catch up on missed messages (hours)", kind: "number", help: "Garmin messages that came in while the relay was not connected are forwarded if they are no older than this. 0 = off." },
    { key: "retry_hours", label: "Retry deliveries (hours)", kind: "number", help: "How long to keep trying while WhatsApp or Garmin can't be reached. 0 = off." },
    { key: "reply_window_days", label: "Reply window (days)", kind: "number", help: "How long a forwarded message can be quoted to reply." },
  ] },
  { title: "Message history", key: "history", fields: [
    { key: "days", label: "Keep messages (days)", kind: "number", help: "For the Messages tab. Stored in the Garmin session directory, text and positions included. 0 keeps none and deletes what is there." },
  ] },
  { title: "Alerts", key: "alerts", help: "Sent when Garmin or WhatsApp stays disconnected, a message is given up on, or the relay can't run. Alerts go to every channel you set here: WhatsApp and those below. Use at least one besides WhatsApp, which can't tell you that WhatsApp is down.", fields: [
    { key: "whatsapp", label: "WhatsApp chat", help: "Empty = no alerts in WhatsApp." },
    { key: "cooldown_minutes", label: "Cooldown (minutes)", kind: "number", help: "The least time between two alerts of the same kind." },
  ], extra: () => h("div", { class: "row addrow" }, h("button", { type: "button", class: "btn small", onclick: testAlert }, "Send test alert"), h("span", { class: "hint" }, "Uses the saved config, on every channel.")) },
  { title: "Alerts by ntfy", key: "alerts.ntfy", fields: [
    { key: "url", label: "Topic URL", help: "e.g. https://ntfy.sh/my-secret-topic. Anyone who knows the topic can read it: pick one that can't be guessed." },
    { key: "token", label: "Access token", kind: "secret", help: "Only for a protected topic." },
  ] },
  { title: "Alerts by webhook", key: "alerts.webhook", fields: [
    { key: "url", label: "URL", help: "Gets a POST with JSON: type, message and time." },
  ], lists: [headerList("Sent with each alert. Values are never shown: leave one blank to keep it.", AUTH_HEADERS)] },
  { title: "Alerts by email", key: "alerts.email", fields: [
    { key: "host", label: "SMTP server", help: "Empty = no email." },
    { key: "port", label: "Port", kind: "number", help: "465 = TLS; others use STARTTLS when the server offers it." },
    { key: "username", label: "User name" },
    { key: "password", label: "Password", kind: "secret" },
    { key: "from", label: "From", help: "Empty = the user name." },
    { key: "to", label: "To", kind: "csv", keepCase: true, placeholder: "Add an email address and press Enter" },
  ] },
  { title: "Logging", key: "log", fields: [
    { key: "level", label: "Level", kind: "select", options: ["trace", "debug", "info", "warn", "error"], def: "info", help: "Applies after the process restarts." },
    { key: "pretty", label: "Human-readable output", kind: "bool" },
  ] },
  { title: "Admin page", key: "admin", fields: [
    { key: "listen", label: "Listen address", help: "Applies after the process restarts. Empty turns this page off." },
    { key: "password", label: "Password", kind: "secret", help: "HTTP basic auth, any user name. Required unless the address is loopback, auth is off or OpenID Connect is used (which replaces it). Applies after the process restarts." },
    { key: "disable_auth", label: "Turn off basic auth (a proxy in front authenticates)", kind: "bool" },
    { key: "allowed_hosts", label: "Allowed host names", kind: "csv", help: "Host names you open this page with, e.g. relay.example.com. Type one and press Enter; click × to remove. Required without a password unless the address is loopback; localhost always works." },
  ] },
  { title: "Admin page sign-in (OpenID Connect)", key: "admin.oidc", fields: [
    { key: "issuer", label: "Issuer URL", help: "e.g. https://auth.example.com. Signs you in through this provider instead of with the password. Empty turns it off. These settings apply after the process restarts." },
    { key: "client_id", label: "Client ID" },
    { key: "client_secret", label: "Client secret", kind: "secret", help: "Empty for a public client." },
    { key: "redirect_url", label: "Redirect URL", help: "This page's address + /oidc/callback, e.g. https://relay.example.com/oidc/callback. Register the same one at the provider." },
    { key: "allowed_users", label: "Allowed users", kind: "csv", keepCase: true, placeholder: "Add an email address and press Enter", help: "Verified email addresses, or user IDs (the sub claim). * lets in everyone the provider lets use this client." },
  ] },
];

function getPath(obj, path) {
  return path.split(".").reduce((o, k) => (o == null ? undefined : o[k]), obj);
}
function setPath(obj, path, value) {
  const keys = path.split(".");
  let o = obj;
  for (const k of keys.slice(0, -1)) o = o[k] = o[k] && typeof o[k] === "object" ? o[k] : {};
  o[keys.at(-1)] = value;
}

function fieldInput(sectionKey, f, value) {
  const name = sectionKey + "." + f.key;
  if (f.kind === "bool") {
    return h("label", { class: "check" }, h("input", { type: "checkbox", name, checked: !!value }), f.label);
  }
  let input;
  if (f.kind === "select") {
    // Match case-insensitively; an unknown value is kept as its own option so
    // saving never silently changes it to the first one.
    const cur = String(value ?? "").toLowerCase();
    const opts = f.options.includes(cur) || cur === "" ? f.options : [cur, ...f.options];
    input = h("select", { name }, ...opts.map((o) => h("option", { value: o, selected: o === (cur || f.def) }, o)));
  } else if (f.kind === "secret") {
    const set = secretsSet[name];
    input = h("input", { type: "password", name, autocomplete: "new-password", placeholder: set ? "•••••••• (unchanged)" : "not set" });
    if (set && !f.required) {
      const remove = h("input", { type: "checkbox", "data-clear": name });
      remove.addEventListener("change", () => { input.disabled = remove.checked; if (remove.checked) input.value = ""; });
      return h("div", { class: "field" },
        h("label", {}, f.label, input, f.help ? h("span", { class: "help" }, f.help) : null),
        h("label", { class: "check small" }, remove, "Remove the stored one"));
    }
  } else if (f.kind === "csv") {
    return h("div", { class: "field" }, h("span", { class: "flabel" }, f.label), chipInput(name, value, f.placeholder, f.keepCase), f.help ? h("span", { class: "help" }, f.help) : null);
  } else if (f.kind === "phone") {
    input = h("input", { type: "tel", name, value: value ?? "", placeholder: "+32470123456", autocomplete: "off", spellcheck: "false" });
  } else {
    input = h("input", { type: f.kind === "number" ? "number" : "text", name, value: value ?? "", min: f.kind === "number" ? "0" : null });
  }
  return h("label", {}, f.label, input, f.help ? h("span", { class: "help" }, f.help) : null);
}

// chipInput edits a list of strings as removable chips. The list is kept,
// comma-separated, in a hidden input named name, which collectConfig reads.
function chipInput(name, value, placeholder, keepCase) {
  const items = (Array.isArray(value) ? value : String(value ?? "").split(",")).map((x) => String(x).trim()).filter(Boolean);
  const hidden = h("input", { type: "hidden", name });
  const box = h("div", { class: "chips" });
  const entry = h("input", { type: "text", class: "chip-entry", spellcheck: "false", autocapitalize: "off", placeholder: placeholder || "Add a host name and press Enter" });

  const sync = () => { hidden.value = items.join(","); };
  const draw = () => {
    box.replaceChildren(...items.map((it, i) => h("span", { class: "chip" },
      h("span", { class: "mono" }, it),
      h("button", { type: "button", class: "chip-x", "aria-label": "Remove " + it, title: "Remove",
        onclick: () => { items.splice(i, 1); sync(); draw(); entry.focus(); } }, "×"))), entry);
  };
  const add = () => {
    let changed = false;
    for (const part of entry.value.split(/[\s,]+/)) {
      const v = keepCase ? part.trim() : part.trim().toLowerCase();
      if (v && !items.includes(v)) { items.push(v); changed = true; }
    }
    entry.value = "";
    if (changed) { sync(); draw(); entry.focus(); }
  };
  entry.addEventListener("keydown", (e) => {
    if (e.key === "Enter" || e.key === "," || e.key === " ") { e.preventDefault(); add(); }
    else if (e.key === "Backspace" && entry.value === "" && items.length) { items.pop(); sync(); draw(); entry.focus(); }
  });
  entry.addEventListener("blur", add);
  box.addEventListener("click", (e) => { if (e.target === box) entry.focus(); });
  sync();
  draw();
  return h("div", {}, box, hidden);
}

let datalistSeq = 0;

function listRow(section, item = {}, datalists = {}) {
  const row = h("div", { class: section.two ? "rowedit two" : "rowedit" },
    ...section.cols.map((c) => {
      const v = item[c.key];
      if (c.options) {
        return h("label", {}, c.label, h("input", {
          type: "text", "data-col": c.key, list: datalists[c.key], placeholder: c.placeholder,
          autocomplete: "off", spellcheck: "false", value: v ?? "",
        }));
      }
      if (c.secret) {
        // A stored row comes back without its value: blank keeps it.
        return h("label", {}, c.label, h("input", {
          type: "password", "data-col": c.key, autocomplete: "new-password",
          placeholder: item.name ? "•••••••• (unchanged)" : "",
        }));
      }
      return h("label", {}, c.label, h("input", {
        type: "text", "data-col": c.key, "data-list": c.list ? "1" : null, placeholder: c.placeholder,
        value: Array.isArray(v) ? v.join(", ") : v ?? "",
      }));
    }),
    h("button", { type: "button", class: "btn small danger", "aria-label": "Remove", onclick: () => row.remove() }, "Remove"));
  return row;
}

// listEditor renders the rows of a list stored at path, with an Add button.
function listEditor(s, path, items) {
  const datalists = {};
  const lists = [];
  for (const c of s.cols) {
    if (!c.options) continue;
    const id = "dl-" + ++datalistSeq;
    datalists[c.key] = id;
    lists.push(h("datalist", { id }, ...c.options.map((o) => h("option", { value: o }))));
  }
  const rows = h("div", { class: "rows", "data-list-key": path, "data-list-section": s.title },
    ...(items || []).map((it) => listRow(s, it, datalists)));
  return [
    ...lists,
    s.help ? h("p", { class: "hint" }, s.help) : null,
    rows,
    h("div", { class: "row addrow" },
      h("button", { type: "button", class: "btn small", onclick: () => rows.append(listRow(s, {}, datalists)) },
        s.addLabel || "Add")),
  ];
}

function renderConfig(cfg) {
  const out = [];
  for (const s of SECTIONS) {
    if (s.kind === "list") {
      out.push(h("fieldset", {}, h("legend", {}, s.title), ...listEditor(s, s.key, getPath(cfg, s.key))));
      continue;
    }
    const obj = getPath(cfg, s.key) || {};
    out.push(h("fieldset", {}, h("legend", {}, s.title),
      s.help ? h("p", { class: "hint" }, s.help) : null,
      h("div", { class: "fields" }, ...s.fields.map((f) => fieldInput(s.key, f, obj[f.key]))),
      ...(s.lists || []).map((l) => h("div", { class: "sublist" }, h("h3", {}, l.title),
        ...listEditor({ ...l, addLabel: "Add header" }, s.key + "." + l.key, obj[l.key]))),
      s.extra ? s.extra() : null));
  }
  $("#config-sections").replaceChildren(...out);
}

async function testAlert(e) {
  const btn = e.currentTarget;
  btn.disabled = true;
  try {
    const { results } = await api("POST", "/api/test-alert");
    const bad = results.filter((r) => r.error);
    configMsg(bad.length ? "Test alert: " + results.map((r) => `${r.channel}: ${r.error || "sent"}`).join("; ") : "Test alert sent: " + results.map((r) => r.channel).join(", ") + ".", bad.length ? "bad" : "ok");
  } catch (err) {
    configMsg("Test alert: " + err.message, "bad");
  } finally {
    btn.disabled = false;
  }
}

function collectList(path) {
  const items = [];
  for (const row of document.querySelectorAll(`[data-list-key="${path}"] .rowedit`)) {
    const it = {};
    let empty = true;
    for (const inp of row.querySelectorAll("input[data-col]")) {
      const v = inp.value.trim();
      if (v) empty = false;
      it[inp.dataset.col] = inp.dataset.list ? v.split(",").map((x) => x.trim()).filter(Boolean) : v;
    }
    if (!empty) items.push(it);
  }
  return items;
}

// normalizePhone and phoneError mirror NormalizePhone and CheckPhone in
// config.go: "+", a country code that does not start with 0, 7–15 digits.
function normalizePhone(v) {
  return String(v ?? "").trim().replace(/[\s().-]/g, "");
}
function phoneError(label, v) {
  const n = normalizePhone(v);
  if (!n) return `${label}: enter the number with + and country code, e.g. +32470123456.`;
  if (n.startsWith("00")) return `${label}: write + instead of 00, e.g. +${n.slice(2)}.`;
  if (!n.startsWith("+")) return `${label}: start with + and the country code, e.g. +32470123456.`;
  if (!/^\+[1-9][0-9]{6,14}$/.test(n)) return `${label}: not a valid international number (+, country code and number, 7 to 15 digits).`;
  return "";
}

// configErrors checks the phone fields before the config is sent.
function configErrors() {
  const errs = [];
  for (const s of SECTIONS) {
    for (const f of s.fields || []) {
      if (f.kind !== "phone") continue;
      const el = document.querySelector(`[name="${s.key}.${f.key}"]`);
      const err = el.value.trim() || f.required ? phoneError(f.label, el.value) : "";
      el.setCustomValidity(err);
      el.setAttribute("aria-invalid", err ? "true" : "false");
      if (err) errs.push({ el, err });
    }
  }
  return errs;
}

function collectConfig() {
  const cfg = {};
  for (const s of SECTIONS) {
    if (s.kind === "list") {
      setPath(cfg, s.key, collectList(s.key));
      continue;
    }
    for (const l of s.lists || []) setPath(cfg, s.key + "." + l.key, collectList(s.key + "." + l.key));
    for (const f of s.fields) {
      const el = document.querySelector(`[name="${s.key}.${f.key}"]`);
      let v;
      if (f.kind === "bool") v = el.checked;
      else if (f.kind === "number") v = el.value === "" ? 0 : Number(el.value);
      else if (f.kind === "csv") v = el.value.split(",").map((x) => x.trim()).filter(Boolean);
      else if (f.kind === "phone") v = normalizePhone(el.value);
      else v = el.value.trim();
      setPath(cfg, `${s.key}.${f.key}`, v);
    }
  }
  return cfg;
}

function configMsg(text, cls) {
  const m = $("#config-msg");
  m.className = cls || "";
  m.textContent = text;
}

async function loadConfig() {
  try {
    const data = await api("GET", "/api/config");
    secretsSet = data.secrets_set || {};
    $("#config-path").textContent = "Editing " + data.path + ". Comments in the file are kept. Secrets left blank stay as they are.";
    renderConfig(data.config);
    configLoaded = true;
    configMsg("");
  } catch (e) {
    configMsg("Could not load the config: " + e.message, "bad");
  }
}
$("#config-reload").addEventListener("click", loadConfig);

function savedMsg(done, res) {
  return res && res.login_needed
    ? `${done} The Garmin session is for ${res.session_phone}: log in with the new phone number on the Garmin login tab (the relay restarts by itself).`
    : `${done} Restart the relay to apply it.`;
}

$("#config-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const errs = configErrors();
  if (errs.length) {
    configMsg(errs.map((x) => x.err).join(" "), "bad");
    errs[0].el.focus();
    return;
  }
  const btn = e.submitter;
  btn.disabled = true;
  configMsg("Saving…");
  try {
    const clear = [...document.querySelectorAll("[data-clear]:checked")].map((el) => "clear_secret=" + encodeURIComponent(el.dataset.clear));
    const res = await api("PUT", "/api/config" + (clear.length ? "?" + clear.join("&") : ""), collectConfig());
    const msg = savedMsg("Saved.", res);
    await loadConfig();
    configMsg(msg, res && res.login_needed ? "warn" : "ok");
    refreshStatus(true);
  } catch (err) {
    configMsg(err.message, "bad");
  } finally {
    btn.disabled = false;
  }
});

// ---------------------------------------------------------------------------
// Backup and restore
// ---------------------------------------------------------------------------

function backupMsg(text, cls) {
  const m = $("#backup-msg");
  m.className = cls || "";
  m.textContent = text;
}

$("#backup-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const form = e.target;
  const passphrase = form.passphrase.value;
  if (passphrase !== form.repeat.value) {
    backupMsg("The two passphrases differ.", "bad");
    form.repeat.focus();
    return;
  }
  const btn = e.submitter;
  btn.disabled = true;
  backupMsg("Making the backup…");
  try {
    const res = await api("POST", "/api/config/backup", { passphrase });
    const url = URL.createObjectURL(new Blob([res.content], { type: "application/octet-stream" }));
    const a = h("a", { href: url, download: res.filename, hidden: true });
    document.body.append(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 60000);
    form.reset();
    backupMsg(res.encrypted
      ? `${res.filename}: keep the passphrase, the backup cannot be opened without it.`
      : `${res.filename}: the secrets are left out.`, "ok");
  } catch (err) {
    backupMsg(err.message, "bad");
  } finally {
    btn.disabled = false;
  }
});

$("#restore-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const form = e.target;
  const file = form.file.files[0];
  if (!file) {
    backupMsg("Choose a backup file first.", "bad");
    return;
  }
  if (!confirm(`Replace the whole config with the one in ${file.name}?\n\nUnsaved changes on this tab are lost. The current config is kept as a .bak file.`)) return;
  const btn = e.submitter;
  btn.disabled = true;
  backupMsg("Restoring…");
  try {
    const res = await api("POST", "/api/config/restore", { content: await file.text(), passphrase: form.passphrase.value });
    form.reset();
    await loadConfig();
    backupMsg(savedMsg("Restored.", res) + " Admin page and logging settings apply when the process restarts.", res.login_needed ? "warn" : "ok");
    refreshStatus(true);
  } catch (err) {
    backupMsg(err.message, "bad");
  } finally {
    btn.disabled = false;
  }
});

// ---------------------------------------------------------------------------
// Garmin login
// ---------------------------------------------------------------------------

function loginMsg(text, cls) {
  const m = $("#login-msg");
  m.className = cls || "";
  m.textContent = text;
}

$("#otp-request").addEventListener("submit", async (e) => {
  e.preventDefault();
  const phone = normalizePhone(e.target.phone.value);
  // Empty means "use garmin.phone"; the server checks that one.
  const err = phone ? phoneError("Phone number", phone) : "";
  if (err) {
    loginMsg(err, "bad");
    e.target.phone.focus();
    return;
  }
  const btn = e.submitter;
  btn.disabled = true;
  loginMsg("Requesting a code…");
  try {
    const res = await api("POST", "/api/garmin/login/request", { phone });
    $("#otp-request").hidden = true;
    $("#otp-confirm").hidden = false;
    $("#otp-confirm [name=code]").focus();
    loginMsg(`Code sent to ${res.phone}. It is valid for a few minutes.`, "ok");
  } catch (err) {
    loginMsg(err.message, "bad");
  } finally {
    btn.disabled = false;
  }
});

$("#otp-confirm").addEventListener("submit", async (e) => {
  e.preventDefault();
  const btn = e.submitter;
  btn.disabled = true;
  loginMsg("Logging in…");
  try {
    await api("POST", "/api/garmin/login/confirm", { code: e.target.code.value.trim() });
    e.target.code.value = "";
    $("#otp-confirm").hidden = true;
    $("#otp-request").hidden = false;
    loginMsg("Logged in. The relay is restarting with the new session.", "ok");
    setTimeout(() => refreshStatus(true), 2000);
  } catch (err) {
    loginMsg(err.message, "bad");
  } finally {
    btn.disabled = false;
  }
});

$("#otp-restart").addEventListener("click", () => {
  $("#otp-confirm").hidden = true;
  $("#otp-request").hidden = false;
  loginMsg("");
});

// ---------------------------------------------------------------------------
// Plan
// ---------------------------------------------------------------------------

function yesNo(v) { return v ? "yes" : "no"; }

// planStatus shows a device's plan state as a pill: green when the plan is
// active and not suspended, red otherwise.
function planStatus(d) {
  const ok = d.status === "ACTIVE" && !d.suspended;
  const text = d.suspended ? "suspended" : (d.status || "unknown").toLowerCase();
  return h("span", { class: "pill " + (ok ? "ok" : "bad") }, text);
}

// The devices are listed in the card's own label/value grid, not in a
// table, so their values line up with the rows above them at any width.
function renderPlan(st) {
  const card = "card-plan";
  const login = $("#plan-login");
  login.hidden = true;
  if (!st.configured) {
    setCard(card, "", [["Plan account", "not set: enter plan.phone on the Config tab"]]);
    return;
  }
  const rows = [["Plan account", st.phone]];
  if (st.error) {
    rows.push(["Problem", st.error]);
    if (!st.logged_in) {
      $("#plan-login-phone").textContent = st.phone;
      login.hidden = false;
    }
    setCard(card, st.logged_in ? "warn" : "bad", rows);
    return;
  }
  const devices = st.devices || [];
  const active = devices.some((d) => d.status === "ACTIVE" && !d.suspended);
  if (st.capabilities && "PREMIUM_MESSAGING" in st.capabilities) {
    rows.push(["Premium messaging", yesNo(st.capabilities.PREMIUM_MESSAGING)]);
  }
  if (st.checked_at) rows.push(["Checked", ago(st.checked_at)]);
  if (!devices.length) rows.push(["Devices", "no inReach on this account"]);
  devices.forEach((d, i) => {
    rows.push(
      [devices.length > 1 ? `Device ${i + 1}` : "Device", d.type || "inReach"],
      ["IMEI", h("span", { class: "mono" }, d.imei || "—")],
      ["Plan", planStatus(d)],
      ["SOS only", yesNo(d.sos_only)]);
  });
  setCard(card, devices.length ? (active ? "ok" : "bad") : "warn", rows);
}

async function loadPlan(force) {
  const btn = $("#plan-refresh");
  btn.disabled = true;
  try {
    renderPlan(await api("GET", "/api/plan" + (force ? "?refresh=1" : "")));
  } catch (err) {
    setCard("card-plan", "bad", [["Problem", err.message]]);
  } finally {
    btn.disabled = false;
  }
}
$("#plan-refresh").addEventListener("click", () => loadPlan(true));

function planLoginMsg(text, cls) {
  const m = $("#plan-login-msg");
  m.className = cls || "";
  m.textContent = text;
}

$("#plan-otp-request").addEventListener("submit", async (e) => {
  e.preventDefault();
  const btn = e.submitter;
  btn.disabled = true;
  planLoginMsg("Requesting a code…");
  try {
    const res = await api("POST", "/api/plan/login/request", {});
    $("#plan-otp-request").hidden = true;
    $("#plan-otp-confirm").hidden = false;
    $("#plan-otp-confirm [name=code]").focus();
    planLoginMsg(`Code sent to ${res.phone}. It is valid for a few minutes.`, "ok");
  } catch (err) {
    planLoginMsg(err.message, "bad");
  } finally {
    btn.disabled = false;
  }
});

$("#plan-otp-confirm").addEventListener("submit", async (e) => {
  e.preventDefault();
  const btn = e.submitter;
  btn.disabled = true;
  planLoginMsg("Logging in…");
  try {
    await api("POST", "/api/plan/login/confirm", { code: e.target.code.value.trim() });
    e.target.code.value = "";
    $("#plan-otp-confirm").hidden = true;
    $("#plan-otp-request").hidden = false;
    planLoginMsg("");
    toast("Plan account logged in.");
    loadPlan(true);
  } catch (err) {
    planLoginMsg(err.message, "bad");
  } finally {
    btn.disabled = false;
  }
});

$("#plan-otp-restart").addEventListener("click", () => {
  $("#plan-otp-confirm").hidden = true;
  $("#plan-otp-request").hidden = false;
  planLoginMsg("");
});

// ---------------------------------------------------------------------------
// Start
// ---------------------------------------------------------------------------

const initial = location.hash.slice(1);
showTab(["status", "messages", "config", "login", "plan", "logs"].includes(initial) ? initial : "status");
refreshStatus(true);
setInterval(() => { if (!document.hidden) refreshStatus(false); }, 5000);
