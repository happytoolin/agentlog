import { agentIcon, agentName } from "./icons.js";
import { insights } from "./insights.js";
import { menu } from "./menu.js";
import { reader } from "./reader.js";
import "./tooltip.js";
import { $, api, base, clock, dayName, h, icon, isCheck, keyOf, plural, problem, shortDate, shortModel, store, titleOf } from "./util.js";

const PAGE = 100;
const state = {
  rows: [], shown: [], total: 0, helpers: store.get("helpers") !== "hide", allKids: new Set(), deleted: false, picked: new Set(), unfolded: new Set(), anchor: -1, listRun: 0, busy: false, insights: false,
};

// ---- filters

const filters = {
  agent: menu({ label: "Agent", onpick: () => refilter() }),
  project: menu({ label: "Project", search: "Find a project", anyOf: (text) => `Any folder with “${text}”`, onpick: () => refilter() }),
  machine: menu({ label: "Machine", onpick: () => refilter() }),
  since: menu({ label: "Time", onpick: () => refilter() }),
};
$("filters").append(...Object.values(filters).map((f) => f.el));
filters.since.items([["", "Any time"], ["1d", "Last 24 hours"], ["7d", "Last 7 days"], ["30d", "Last 30 days"], ["90d", "Last 90 days"]].map(([value, name]) => ({ value, name, short: name.replace("Last ", "") })));
const query = () => $("q").value.trim();
const filterValues = () => Object.fromEntries(Object.entries(filters).map(([k, f]) => [k, f.value]));
const filtered = () => query() || Object.values(filterValues()).some(Boolean);

function refilter() {
  if (state.deleted) setTrash(false);
  writeURL();
  loadList();
}
function setProject(cwd) {
  filters.project.set(cwd);
  refilter();
}

async function loadMeta() {
  let m;
  try { m = await api("meta"); } catch (err) { $("status").textContent = "Not connected"; $("status").title = err.message; return; }
  state.version = m.version;
  state.charts = m.charts;
  const all = (id) => m.facets[id] || [];
  filters.agent.items([{ value: "", name: "All agents" }, ...all("agent").map((f) => ({ value: f.name, name: agentName(f.name), count: f.count, icon: () => agentIcon(f.name) }))]);
  filters.machine.items([{ value: "", name: "All machines" }, ...all("machine").map((f) => ({ value: f.name, name: f.name, count: f.count }))]);
  filters.project.items([{ value: "", name: "All projects" }, ...all("cwd").map((f) => ({ value: f.name, name: base(f.name), sub: f.name, count: f.count }))]);
  const n = all("agent").reduce((a, f) => a + f.count, 0), at = m.updated ? Date.parse(m.updated) : 0;
  const day = at && dayName(at) === "Today" ? "" : shortDate(at) + " ";
  $("status").textContent = plural(n, "session");
  $("status").title = at ? `Index updated: ${day}${clock(at)}` : "";
}

let lastReady;
async function loadHealth() {
  const button = $("health"), status = $("sync-state");
  try {
    const { sync, ready, privacy: p } = await api("health");
    const degraded = ["partial", "failed", "interrupted", "stale"].includes(sync.outcome);
    const label = degraded ? "Needs attention" : sync.outcome === "running" ? "Sync started" :
      !ready ? "Index out of date" : sync.outcome === "ok" ? "Last sync OK" : "No sync record";
    status.textContent = label;
    button.classList.toggle("issue", degraded || !ready);
    $("health-summary").textContent = [label, sync.stage, sync.skipped ? plural(sync.skipped, "issue") : "",
      degraded || !ready ? "Run agentlog sync, then agentlog doctor." : ""].filter(Boolean).join(" · ");
    const format = (v) => v ? new Date(v).toLocaleString() : "No record";
    const rows = [
      ["Last attempt", format(sync.attempt)], ["Ingested", format(sync.ingest)],
      ["Indexed", format(sync.indexed)], ["Cloud backup", p.Cloud ? format(sync.cloud) : "Off"],
      ["Local mirrors", p.Mirrors ? format(sync.mirrors) : "Off"],
      ["Sources", p.Sources?.join(", ") || "None"], ["Interval", p.Interval || "Unknown"],
      ["Redaction", p.Off ? "Off" : [p.Presets?.join(", ") || "Default", plural(p.Rules, "rule"), plural(p.Filters, "filter")].join(" · ")],
    ];
    $("health-details").replaceChildren(...rows.flatMap(([label, value]) => [h("dt", {}, label), h("dd", {}, value)]));
    if (lastReady === false && ready) { loadMeta(); loadList(); }
    lastReady = ready;
  } catch {
    status.textContent = "Status unavailable";
    $("health-summary").textContent = "Reconnect to agentlog to check the last sync.";
    $("health-details").replaceChildren();
  }
}
$("health").onclick = () => { loadHealth(); $("privacy").showModal(); };
loadHealth();
setInterval(() => { if (!document.hidden) loadHealth(); }, 30000);

// ---- address: what is open and how the list is filtered, so a reload or a link comes back here

let place = "";
function address() {
  const p = new URLSearchParams();
  if (query()) p.set("q", query());
  for (const [k, v] of Object.entries(filterValues())) if (v) p.set(k, v);
  if (state.deleted) p.set("deleted", "1");
  if (state.insights) p.set("view", "insights");
  const s = view.session;
  if (s) {
    p.set("session", [s.agent, s.machine, s.session].join("/"));
    if (place) p.set("at", place);
  }
  const q = p.toString().replaceAll("%2F", "/");
  return q ? "?" + q : "/";
}
function writeURL(push) {
  const url = address();
  if (url === (location.search || "/")) return;
  history[push ? "pushState" : "replaceState"](null, "", url);
}
function readURL() {
  const p = new URLSearchParams(location.search);
  $("q").value = p.get("q") || "";
  for (const [k, f] of Object.entries(filters)) f.set(p.get(k) || "");
  if (state.deleted !== p.has("deleted")) setTrash(p.has("deleted"));
  const [agent, machine, ...rest] = (p.get("session") || "").split("/");
  if (p.get("view") === "insights") showInsights(true);
  else if (rest.length) {
    const session = rest.join("/");
    place = p.get("at") || "";
    openSession(everyRow().find((s) => s.agent === agent && s.machine === machine && s.session === session) || { agent, machine, session }, { at: place, silent: true });
  } else {
    if (state.insights) showInsights(false);
    closeSession(true);
  }
}
addEventListener("popstate", () => { readURL(); loadList(); });

// ---- list

async function loadList(more = false) {
  if (!more && state.insights) loadInsights();
  const run = ++state.listRun;
  state.search?.abort(); // the server stops a search nobody waits for
  state.search = new AbortController();
  const slow = setTimeout(() => $("list").classList.add("waiting"), 300);
  const params = state.deleted ? { deleted: 1 } : {
    q: query(), ...filterValues(), offset: more ? state.rows.length : 0, limit: PAGE, ...(state.helpers ? { helpers: 1 } : {}),
  };
  let data;
  try {
    data = await api("sessions", params, null, state.search.signal);
  } catch (err) {
    if (run !== state.listRun || err.name === "AbortError") return;
    const p = problem(more ? "Could not load more sessions" : "Could not load the sessions", err, () => { p.remove(); loadList(more); });
    more ? $("list").append(p) : $("list").replaceChildren(p);
    return;
  } finally {
    clearTimeout(slow);
    if (run === state.listRun) $("list").classList.remove("waiting");
  }
  if (run !== state.listRun) return; // a newer search is running
  state.rows = more ? state.rows.concat(data.sessions) : data.sessions;
  state.total = data.total;
  if (!more) {
    drawHelperToggle(data.helpers || 0);
    state.picked.clear();
    $("list").scrollTop = 0;
  }
  drawList();
}

// Sessions that another session started are listed under it, not on their own.
function drawHelperToggle(n) {
  const b = $("helpers");
  b.hidden = state.deleted || !!query() || !n;
  b.textContent = state.helpers ? "Hide helper sessions" : `Show ${plural(n, "helper session")}`;
}
$("helpers").onclick = () => { state.helpers = !state.helpers; store.set("helpers", state.helpers ? "" : "hide"); loadList(); };

const KIDS = 3; // helper sessions to show under a session before "Show more"
// everyRow lists the loaded sessions and the helpers under them.
const everyRow = (rows = state.rows) => rows.flatMap((s) => [s, ...everyRow(s.kids || [])]);

function drawList() {
  const list = $("list"), top = list.scrollTop, plain = !state.deleted && !query(), out = [];
  state.shown = [];
  if (state.deleted) out.push(h("h2", {}, "Recently deleted"));
  else if (query() && state.rows.length) out.push(h("h2", {}, "Best matches"));
  const add = (s, extra, depth = 0) => {
    state.shown.push(s);
    out.push(row(s, state.shown.length - 1, { ...extra, depth }));
    const kids = (s.kids || []).toSorted((a, b) => isCheck(a) - isCheck(b)), all = state.allKids.has(keyOf(s));
    (all ? kids : kids.slice(0, KIDS)).forEach((k) => add(k, { dated: dayName(k.ended) !== dayName(s.ended) }, depth + 1));
    if (kids.length > KIDS) {
      const b = h("button", { className: "link more-kids", data: { depth: depth + 1 } }, all ? "Show fewer" : `Show ${kids.length - KIDS} more`);
      b.onclick = () => { all ? state.allKids.delete(keyOf(s)) : state.allKids.add(keyOf(s)); drawList(); };
      out.push(b);
    }
  };
  if (!plain) state.rows.forEach((s) => add(s, { dated: true }));
  else {
    // Scheduled runs make many sessions with one title: show the last one of each day.
    const days = new Map();
    for (const s of state.rows) {
      const day = dayName(s.ended), k = [day, s.agent, s.cwd, titleOf(s)].join("|");
      if (!days.has(day)) days.set(day, new Map());
      const same = days.get(day);
      same.has(k) ? same.get(k).push(s) : same.set(k, [s]);
    }
    for (const [day, groups] of days) {
      out.push(h("h2", {}, day));
      for (const [k, [first, ...rest]] of groups) {
        add(first, { fold: rest.length && k, rest });
        if (state.unfolded.has(k)) rest.forEach((s) => add(s, { child: true }));
      }
    }
  }
  if (!state.rows.length) {
    out.push(h("p", { className: "note" }, state.deleted ? "Nothing here. Deleted sessions stay for 7 days."
      : filtered() ? "No sessions match. Try fewer words. To search tool output, use agentlog search with --tools." : "No sessions yet. Run agentlog sync, then agentlog doctor."));
    if (filtered() && !state.deleted) out.push(h("button", { className: "link", onclick: () => {
      $("q").value = "";
      Object.values(filters).forEach((f) => f.set(""));
      refilter();
    } }, "Clear search and filters"));
  }
  list.replaceChildren(...out);
  activeOption();
  list.scrollTop = top;
  drawBulk();
}

function marked(snippet) {
  return snippet.split(/(«[^»]*»)/).map((p) => (p[0] === "«" && p.at(-1) === "»" ? h("mark", {}, p.slice(1, -1)) : p));
}

// about is the tooltip of a session: what its row has no room for.
const about = (s) => [titleOf(s).slice(0, 300), s.cwd, [agentName(s.agent), s.model, s.machine, s.branch && s.branch !== "HEAD" && `branch ${s.branch}`].filter(Boolean).join(" · "),
  [s.started && `${shortDate(s.started)}, ${clock(s.started)}`, s.ended && s.ended !== s.started && `${shortDate(s.ended)}, ${clock(s.ended)}`].filter(Boolean).join(" to "),
  plural(s.messages, "message")].filter(Boolean).map((x) => x.replace(/\s+/g, " ")).join("\n");

function row(s, i, { dated, fold, rest = [], child, depth = 0 }) {
  const left = state.deleted ? Math.max(1, Math.ceil((s.purge - Date.now()) / 864e5)) : 0;
  const info = [s.cwd && base(s.cwd), s.machine, shortModel(s.model), s.helpers ? plural(s.helpers, "helper") : ""];
  const folded = fold && !state.unfolded.has(fold), all = folded ? [s, ...rest] : [s];
  const box = h("input", { type: "checkbox", checked: state.picked.has(keyOf(s)), ariaLabel: "Select " + titleOf(s), tabIndex: -1 });
  box.onclick = (e) => { e.stopPropagation(); pick(i, box.checked, e.shiftKey, all); };
  const more = fold ? h("button", { className: "fold", tabIndex: -1, title: folded ? `Show ${rest.length} more with this title` : "Show only the last one" }, folded ? `+${rest.length}` : "−") : null;
  if (more) more.onclick = (e) => { e.stopPropagation(); folded ? state.unfolded.add(fold) : state.unfolded.delete(fold); drawList(); };
  const el = h("div", { className: "row" + (child ? " child" : "") + (view.session && keyOf(view.session) === keyOf(s) ? " open" : ""), title: about(s), role: "option", data: { key: keyOf(s), ...(depth ? { depth } : {}) } },
    child ? h("span", {}) : agentIcon(s.agent),
    h("span", { className: "name" }, s.helper && !depth ? h("span", { className: "helper", title: "Started by another session" }, "↳ ") : null, titleOf(s)),
    h("time", {}, more, dated ? shortDate(s.ended) : s.ended ? clock(s.ended) : ""),
    s.snippet ? h("span", { className: "snip" }, marked(s.snippet)) : null,
    h("div", { className: "foot" }, h("span", { className: "info" }, info.filter(Boolean).join(" · ")),
      h("span", { className: "count" }, state.deleted ? `${plural(left, "day")} left` : s.messages.toLocaleString())), box);
  el.id = "session-" + i;
  el.ariaSelected = el.classList.contains("open");
  el.onclick = (e) => (e.metaKey || e.ctrlKey ? pick(i, !box.checked, false, all) : e.shiftKey ? pick(i, true, true) : openSession(s, { at: s.ref, isHit: true }));
  return el;
}

$("list").onscroll = (e) => {
  const l = e.target;
  if (!state.deleted && !query() && state.rows.length < state.total && !state.loadingMore && !l.querySelector(":scope > .problem") && l.scrollTop + l.clientHeight > l.scrollHeight - 600) {
    state.loadingMore = true;
    loadList(true).finally(() => (state.loadingMore = false));
  }
};

// ---- selection

function pick(i, on, range, rows = [state.shown[i]]) {
  if (range && state.anchor >= 0) rows = [...rows, ...state.shown.slice(Math.min(i, state.anchor), Math.max(i, state.anchor) + 1)];
  for (const s of rows) on ? state.picked.add(keyOf(s)) : state.picked.delete(keyOf(s));
  state.anchor = i;
  drawList();
}
function drawBulk() {
  const n = state.picked.size;
  $("bulk").hidden = !n;
  $("list").classList.toggle("selecting", n > 0);
  $("bulk-count").textContent = `${n} selected`;
  $("bulk-restore").hidden = !state.deleted;
  $("bulk-delete").textContent = state.deleted ? "Delete forever" : "Delete";
}
const pickedRows = () => everyRow().filter((s) => state.picked.has(keyOf(s)));
$("bulk-all").onclick = () => { everyRow().forEach((s) => state.picked.add(keyOf(s))); drawList(); };
$("bulk-cancel").onclick = () => { state.picked.clear(); drawList(); };
$("bulk-delete").onclick = () => remove(pickedRows());
$("bulk-restore").onclick = () => restore(pickedRows());

// ---- delete and restore

const keys = (rows) => rows.map(({ agent, session }) => ({ agent, session }));

async function remove(rows) {
  if (!rows.length || state.busy) return;
  const forever = state.deleted;
  if (forever && !(await confirmForever(rows.length))) return;
  state.busy = true;
  try {
    const r = await api("delete", null, { sessions: keys(rows), now: forever });
    const sub = r.helpers ? ` and ${plural(r.helpers, "helper session")}` : "";
    toast(`${forever ? "Deleted for good:" : "Deleted"} ${plural(rows.length, "session")}${sub}`, forever ? null : () => restore(rows));
    dropRows(rows);
  } catch (err) {
    toast("Could not delete: " + err.message);
  } finally {
    state.busy = false;
  }
}

async function restore(rows) {
  try {
    await api("restore", null, { sessions: keys(rows) });
    toast(`Restored ${plural(rows.length, "session")}`);
    if (state.deleted) dropRows(rows);
    else await loadList();
    loadMeta();
  } catch (err) {
    toast("Could not restore: " + err.message);
  }
}

const openAt = () => (view.session ? state.shown.findIndex((s) => keyOf(s) === keyOf(view.session)) : -1);

// dropRows takes rows out of the list and opens the next session if the open one went.
function dropRows(rows) {
  const gone = new Set(rows.map(keyOf)), at = openAt(), stays = (s) => !gone.has(keyOf(s));
  const next = state.shown.slice(at + 1).find(stays) || state.shown.slice(0, Math.max(at, 0)).findLast(stays);
  const before = state.rows.length, prune = (list) => list.filter(stays).map((s) => (s.kids ? { ...s, kids: prune(s.kids) } : s));
  state.rows = prune(state.rows);
  state.total -= before - state.rows.length;
  state.picked.clear();
  state.anchor = -1;
  if (rows.some((s) => s.helpers)) loadList(); // its helpers went too
  if (view.session && gone.has(keyOf(view.session))) {
    if (next && innerWidth > 800) openSession(next);
    else closeSession();
  }
  drawList();
  if (state.rows.length < 40 && state.rows.length < state.total) loadList();
  loadMeta();
}

function confirmForever(n) {
  const d = $("confirm");
  d.querySelector("h2").textContent = `Delete ${plural(n, "session")} forever?`;
  d.querySelector("p").textContent = "You can't undo this. Each machine removes its stored copy on its next sync. " +
    "The agent's own transcript files stay where they are, and older copies stay in the bucket's trash until you empty it.";
  d.returnValue = "no";
  d.showModal();
  return new Promise((ok) => d.addEventListener("close", () => ok(d.returnValue === "yes"), { once: true }));
}

let toastTimer;
function toast(text, undo) {
  const t = $("toast"), b = t.querySelector("button");
  t.querySelector("span").textContent = text;
  b.hidden = !undo;
  b.onclick = () => { t.hidden = true; undo(); };
  t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => (t.hidden = true), undo ? 10000 : 4000);
}

// ---- one session

const view = reader({
  open: (s) => openSession(s), project: setProject, toast, query,
  place: (ref) => { place = ref; writeURL(); },
});

function openSession(s, { at = "", isHit = false, silent = false } = {}) {
  if (state.insights) showInsights(false, true);
  $("empty").hidden = true;
  document.body.classList.add("reading");
  place = at;
  view.open(s, { at, isHit: isHit && !!at, deleted: state.deleted });
  if (!silent) writeURL(true);
  document.querySelectorAll(".row").forEach((el) => {
    const on = el.dataset.key === keyOf(s);
    el.classList.toggle("open", on);
    el.ariaSelected = on;
  });
  activeOption();
}
function activeOption() {
  const row = $("list").querySelector(".row.open");
  if (row) $("list").setAttribute("aria-activedescendant", row.id);
  else $("list").removeAttribute("aria-activedescendant");
}
function closeSession(silent) {
  view.close();
  place = "";
  document.body.classList.remove("reading");
  document.querySelectorAll(".row.open").forEach((el) => { el.classList.remove("open"); el.ariaSelected = false; });
  activeOption();
  $("empty").hidden = state.insights;
  if (silent !== true) writeURL(true);
}
$("back").onclick = closeSession;
$("delete").onclick = () => remove([view.session]);
$("restore").onclick = () => restore([view.session]);

// ---- insights

const charts = insights({ root: $("insights"), setProject, setAgent: (a) => { filters.agent.set(a); refilter(); }, open: (s) => openSession(s) });
charts.onBack(() => showInsights(false));
const loadInsights = () => charts.load(filterValues(), state.charts);

function showInsights(on, silent) {
  if (on === state.insights) return;
  state.insights = on;
  charts.hide();
  if (on) {
    closeSession(true);
    document.title = "Insights · agentlog";
    if (!filters.since.value) { filters.since.set("30d"); loadList(); } // a page over all time takes seconds
    else loadInsights();
  }
  document.body.classList.toggle("reading", on);
  $("insights").hidden = !on;
  $("empty").hidden = on;
  $("show-insights").ariaPressed = on;
  if (!silent) writeURL(true);
}
$("show-insights").prepend(icon("chart"));
$("show-insights").onclick = () => {
  if (state.deleted) { setTrash(false); loadList(); }
  showInsights(!state.insights);
};

// ---- recently deleted

function setTrash(on) {
  if (state.insights) showInsights(false, true);
  state.deleted = on;
  $("trash").textContent = on ? "Back to sessions" : "Recently deleted";
  $("q").disabled = on;
  for (const f of Object.values(filters)) f.disable(on);
  closeSession(true);
}
$("trash").onclick = () => { setTrash(!state.deleted); writeURL(true); loadList(); };

// ---- theme

const THEMES = ["", "light", "dark"];
function drawTheme() {
  const t = store.get("theme") || "", b = $("theme");
  b.replaceChildren(icon(t || "auto"));
  b.title = b.ariaLabel = { "": "Theme: same as the system", light: "Theme: light", dark: "Theme: dark" }[t];
  if (t) document.documentElement.dataset.theme = t;
  else delete document.documentElement.dataset.theme;
}
$("theme").onclick = () => { store.set("theme", THEMES[(THEMES.indexOf(store.get("theme") || "") + 1) % 3]); drawTheme(); };
drawTheme();

// ---- keyboard

let typing;
$("q").oninput = () => { clearTimeout(typing); typing = setTimeout(() => { writeURL(); loadList(); }, 200); };

document.onkeydown = (e) => {
  if ($("confirm").open || $("privacy").open) return;
  // The browser's own search sees only the loaded part of a session.
  if ((e.metaKey || e.ctrlKey) && !e.shiftKey && !e.altKey && e.key === "f" && view.session && e.target !== $("find-text")) {
    e.preventDefault();
    view.openFind();
    return;
  }
  if (e.metaKey || e.ctrlKey || e.altKey) return;
  const field = e.target.matches("input:not([type=checkbox])");
  if (e.key === "Escape") {
    if (state.picked.size) { state.picked.clear(); drawList(); }
    else if (e.target === $("q")) { $("q").value = ""; $("q").blur(); writeURL(); loadList(); }
    else if (state.insights) showInsights(false);
    return;
  }
  if (e.key === "/" && !field) { e.preventDefault(); $("q").focus(); $("q").select(); return; }
  const inText = $("scroll").contains(e.target);
  const move = { ArrowDown: 1, j: 1, ArrowUp: -1, k: -1 }[e.key];
  if (move && !(field && (e.target !== $("q") || e.key.length === 1)) && !(inText && e.key.length > 1)) {
    e.preventDefault();
    const at = openAt(), s = state.shown[at < 0 ? 0 : at + move];
    if (s) { openSession(s, { at: s.ref, isHit: true }); document.querySelector(".row.open")?.scrollIntoView({ block: "nearest" }); }
    return;
  }
  if (field) return;
  const act = view.session && { n: () => view.step(1), p: () => view.step(-1), f: () => view.openFind(), t: () => $("tools").click(), c: () => view.handoff() }[e.key];
  if (act) { e.preventDefault(); act(); return; }
  if (e.key === "Backspace" || e.key === "Delete") {
    e.preventDefault();
    if (state.picked.size) remove(pickedRows());
    else if (view.session) remove([view.session]);
  }
};

readURL();
loadMeta();

// ---- when the server stops, or something unexpected fails

let waiting = false;
addEventListener("agentlog-offline", async () => {
  if (waiting) return;
  waiting = true;
  for (let n = 0; ; n++) {
    let m;
    try { m = await (await fetch("/api/meta")).json(); } catch { /* still away */ }
    if (m) {
      if (m.version !== state.version) return location.reload(); // the page of another version
      break;
    }
    $("offline").hidden = false;
    await new Promise((ok) => setTimeout(ok, 2000));
  }
  waiting = false;
  $("offline").hidden = true;
  loadMeta();
  loadList();
  if (view.session && !view.loaded) view.open(view.session, { at: place });
});
addEventListener("error", (e) => { if (e.message) toast("Something went wrong: " + e.message); });
addEventListener("unhandledrejection", (e) => { if (e.reason?.name !== "AbortError") toast("Something went wrong: " + (e.reason?.message || e.reason)); });

loadList();
