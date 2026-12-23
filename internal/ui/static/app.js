import { agentIcon, agentName } from "./icons.js";
import { insights } from "./insights.js";

const $ = (id) => document.getElementById(id);
const PAGE = 100;

// h builds an element. Transcript text only ever becomes text nodes, never HTML.
function h(tag, props = {}, ...kids) {
  const e = Object.assign(document.createElement(tag), props);
  e.append(...kids.filter((k) => k != null && k !== ""));
  return e;
}

const state = {
  rows: [], total: 0, helpers: false, deleted: false, project: "", open: null, picked: new Set(), anchor: -1,
  listRun: 0, readRun: 0, from: 0, to: 0, count: 0, hit: "", busy: false,
};
const keyOf = (s) => `${s.agent}|${s.machine}|${s.session}`;

async function api(path, params, body, signal) {
  const url = "/api/" + path + (params ? "?" + new URLSearchParams(params) : "");
  const res = await fetch(url, body ? {
    method: "POST", headers: { "Content-Type": "application/json", "X-Agentlog": "1" }, body: JSON.stringify(body),
  } : { signal });
  const data = await res.json();
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}

// ---- formatting

const base = (p) => p.replace(/[\\/]+$/, "").split(/[\\/]/).pop() || p;
const plural = (n, w) => `${n.toLocaleString()} ${w}${n === 1 ? "" : "s"}`;
const clock = (ms) => new Date(ms).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
const dayName = (ms) => {
  if (!ms) return "No date";
  const d = new Date(ms), now = new Date();
  const days = Math.round((new Date(now).setHours(0, 0, 0, 0) - new Date(d).setHours(0, 0, 0, 0)) / 864e5);
  if (days === 0) return "Today";
  if (days === 1) return "Yesterday";
  const year = d.getFullYear() === now.getFullYear() ? undefined : "numeric";
  return d.toLocaleDateString([], { weekday: days < 7 ? "long" : undefined, day: "numeric", month: "long", year });
};
const shortModel = (m) => (m || "").replace(/^claude-/, "").replace(/-20\d{6}$/, "").split("/").pop();
const tokens = (n) => (n < 1000 ? `${n}` : n < 999500 ? `${Math.round(n / 1000)}k` : `${(n / 1e6).toFixed(1)}M`);
const shortDate = (ms) => (ms ? new Date(ms).toLocaleDateString([], { day: "numeric", month: "short" }) : "");
const titleOf = (s) => s.title || s.prompt || "Untitled session";

function marked(snippet) {
  return snippet.split(/(«[^»]*»)/).map((p) => (p[0] === "«" && p.at(-1) === "»" ? h("mark", {}, p.slice(1, -1)) : p));
}

// ---- list

const filtered = () => state.project || ["q", "agent", "machine", "since"].some((id) => $(id).value);

async function loadList(more = false) {
  if (!more && state.insights) loadInsights();
  const run = ++state.listRun;
  state.search?.abort(); // the server stops a search nobody waits for
  state.search = new AbortController();
  const slow = setTimeout(() => $("list").classList.add("waiting"), 300);
  const q = $("q").value.trim();
  const params = state.deleted ? { deleted: 1 } : {
    q, agent: $("agent").value, machine: $("machine").value, since: $("since").value, project: state.project,
    offset: more ? state.rows.length : 0, limit: PAGE, ...(state.helpers ? { helpers: 1 } : {}),
  };
  let data;
  try {
    data = await api("sessions", params, null, state.search.signal);
  } catch (err) {
    if (run === state.listRun) $("list").replaceChildren(h("p", { className: "note" }, err.message));
    return;
  } finally {
    clearTimeout(slow);
    if (run === state.listRun) $("list").classList.remove("waiting");
  }
  if (run !== state.listRun) return; // a newer search is running
  state.rows = more ? state.rows.concat(data.sessions) : data.sessions;
  state.total = data.total;
  if (!more) drawHelperToggle(data.helpers || 0);
  if (!more) {
    state.picked.clear();
    $("list").scrollTop = 0;
  }
  drawList();
}

// Sessions that another session started are listed under it, not on their own.
function drawHelperToggle(n) {
  const b = $("helpers");
  b.hidden = state.deleted || !!$("q").value.trim() || !(n || state.helpers);
  b.textContent = state.helpers ? "Hide helper sessions" : `Show ${plural(n, "helper session")}`;
}
$("helpers").onclick = () => { state.helpers = !state.helpers; loadList(); };

function drawList() {
  const list = $("list"), top = list.scrollTop, searching = !state.deleted && $("q").value.trim();
  const out = [];
  let day = "";
  if (state.deleted) out.push(h("h2", {}, "Recently deleted"));
  else if (searching && state.rows.length) out.push(h("h2", {}, "Best matches"));
  state.rows.forEach((s, i) => {
    if (!searching && !state.deleted && dayName(s.ended) !== day) out.push(h("h2", {}, (day = dayName(s.ended))));
    out.push(row(s, i, searching || state.deleted));
  });
  if (!state.rows.length) {
    out.push(h("p", { className: "note" }, state.deleted ? "Nothing here. Deleted sessions stay for 7 days."
      : filtered() ? "No sessions match." : "No sessions yet. Run agentlog sync."));
  }
  list.replaceChildren(...out);
  list.scrollTop = top;
  drawBulk();
}

function row(s, i, dated) {
  const left = state.deleted ? Math.max(1, Math.ceil((s.purge - Date.now()) / 864e5)) : 0;
  const info = [s.cwd && base(s.cwd), s.machine, shortModel(s.model),
    s.helpers ? plural(s.helpers, "helper") : ""];
  const box = h("input", { type: "checkbox", checked: state.picked.has(keyOf(s)), ariaLabel: "Select " + titleOf(s), tabIndex: -1 });
  box.onclick = (e) => { e.stopPropagation(); pick(i, box.checked, e.shiftKey); };
  const el = h("div", { className: "row" + (state.open && keyOf(state.open) === keyOf(s) ? " open" : ""), title: titleOf(s) }, agentIcon(s.agent),
    h("span", { className: "name" }, s.helper ? h("span", { className: "helper", title: "Started by another session" }, "↳ ") : null, titleOf(s)),
    h("time", {}, dated ? shortDate(s.ended) : s.ended ? clock(s.ended) : ""),
    s.snippet ? h("span", { className: "snip" }, ...marked(s.snippet)) : null,
    h("div", { className: "foot" }, h("span", { className: "info" }, info.filter(Boolean).join(" · ")),
      h("span", { className: "count" }, state.deleted ? `${plural(left, "day")} left` : plural(s.messages, "message"))), box);
  el.setAttribute("role", "option");
  el.setAttribute("aria-selected", el.classList.contains("open"));
  el.dataset.key = keyOf(s);
  el.onclick = (e) => (e.metaKey || e.ctrlKey ? pick(i, !box.checked, false) : e.shiftKey ? pick(i, true, true) : openSession(s));
  return el;
}

$("list").onscroll = (e) => {
  const l = e.target;
  if (!state.deleted && !$("q").value.trim() && state.rows.length < state.total && !state.loadingMore &&
      l.scrollTop + l.clientHeight > l.scrollHeight - 600) {
    state.loadingMore = true;
    loadList(true).finally(() => (state.loadingMore = false));
  }
};

// ---- selection

function pick(i, on, range) {
  const [a, b] = range && state.anchor >= 0 ? [Math.min(i, state.anchor), Math.max(i, state.anchor)] : [i, i];
  for (const s of state.rows.slice(a, b + 1)) on ? state.picked.add(keyOf(s)) : state.picked.delete(keyOf(s));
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
const pickedRows = () => state.rows.filter((s) => state.picked.has(keyOf(s)));
$("bulk-all").onclick = () => { state.rows.forEach((s) => state.picked.add(keyOf(s))); drawList(); };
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

// dropRows takes rows out of the list and opens the next session if the open one went.
function dropRows(rows) {
  const gone = new Set(rows.map(keyOf));
  const at = state.open ? state.rows.findIndex((s) => keyOf(s) === keyOf(state.open)) : -1;
  const next = state.rows.slice(at + 1).find((s) => !gone.has(keyOf(s))) || state.rows.slice(0, Math.max(at, 0)).findLast((s) => !gone.has(keyOf(s)));
  state.rows = state.rows.filter((s) => !gone.has(keyOf(s)));
  state.total -= rows.length;
  state.picked.clear();
  state.anchor = -1;
  if (rows.some((s) => s.helpers)) loadList(); // its helpers went too
  if (state.open && gone.has(keyOf(state.open))) {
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

// ---- reader

const RESUME = { claude: (id) => `claude --resume ${id}`, codex: (id) => `codex resume ${id}`, pi: (id) => `pi --session ${id}` };

function openSession(s) {
  if (state.insights) toggleInsights(false);
  state.open = s;
  state.hit = s.ref || "";
  document.body.classList.add("reading");
  document.querySelectorAll(".row").forEach((el) => {
    const on = el.dataset.key === keyOf(s);
    el.classList.toggle("open", on);
    el.setAttribute("aria-selected", on);
  });
  $("empty").hidden = true;
  $("reader").hidden = false;
  $("title").textContent = $("title").title = titleOf(s);
  document.title = titleOf(s) + " · agentlog";
  const sub = [];
  if (s.cwd) {
    sub.push(h("button", { className: "link", title: `Show only ${s.cwd}`, onclick: () => setProject(s.cwd) }, base(s.cwd)));
  }
  const when = s.started ? `${dayName(s.started)} ${clock(s.started)}` : "";
  sub.push([s.cwd ? "" : null, s.branch, agentName(s.agent), s.machine, when].filter((x) => x != null).filter((x, i) => x || i === 0).join(" · "));
  $("sub").replaceChildren(...sub);
  $("usage").replaceChildren();
  $("logo").replaceChildren(agentIcon(s.agent));
  $("delete").textContent = state.deleted ? "Delete forever" : "Delete";
  $("restore").hidden = !state.deleted;
  $("resume").textContent = RESUME[s.agent] ? "Copy resume command" : "Copy ID";
  readAt();
  loadRelated(s);
}

// loadRelated shows which session started this one, and the ones it started.
async function loadRelated(s) {
  const box = $("related");
  box.replaceChildren();
  box.hidden = true;
  if (state.deleted || !(s.helper || s.helpers)) return;
  let r;
  try {
    r = await api("related", { agent: s.agent, session: s.session });
  } catch (err) {
    return toast("Could not load the helper sessions: " + err.message);
  }
  if (state.open !== s) return;
  const open = (x) => h("button", { className: "link", title: titleOf(x), onclick: () => openSession(x) }, titleOf(x));
  if (r.parent.length) box.append(h("p", {}, "Started by ", agentIcon(r.parent[0].agent), open(r.parent[0])));
  if (r.helpers.length) {
    box.append(h("details", {}, h("summary", {}, h("b", {}, plural(r.helpers.length, "helper session"))),
      h("ul", {}, ...r.helpers.map((x) => h("li", {}, agentIcon(x.agent), open(x),
        h("span", {}, [agentName(x.agent), plural(x.messages, "message"), x.helpers ? plural(x.helpers, "helper") : "", x.started ? clock(x.started) : ""].filter(Boolean).join(" · ")))))));
  }
  box.hidden = !box.children.length;
}

function closeSession() {
  state.open = null;
  state.readRun++;
  document.body.classList.remove("reading");
  document.title = "agentlog";
  $("reader").hidden = true;
  $("empty").hidden = !!state.insights;
}

const readParams = (extra) => {
  const { agent, machine, session } = state.open;
  return { agent, machine, session, limit: PAGE, ...($("tools").checked ? { tools: 1 } : {}), ...extra };
};

async function readAt() {
  const run = ++state.readRun;
  $("messages").replaceChildren();
  try {
    const p = await api("session", readParams(state.hit ? { at: state.hit } : {}));
    if (run !== state.readRun) return;
    state.from = p.offset;
    state.to = p.offset + p.messages.length;
    state.count = p.total;
    $("messages").replaceChildren(...p.messages.map(message));
    drawUsage(p);
    if (!p.messages.length) $("messages").append(h("p", { className: "note" }, "No messages. Turn on tool calls to see what this session did."));
    const hit = state.hit && $("messages").querySelector(".hit");
    if (hit) hit.scrollIntoView({ block: "center" });
    else $("scroll").scrollTop = 0;
    fill();
  } catch (err) {
    if (run === state.readRun) $("messages").replaceChildren(h("p", { className: "note" }, err.message));
  }
}

// drawUsage shows the models of the session and how full its context was at the end.
function drawUsage(p) {
  const share = p.size ? Math.round((100 * p.used) / p.size) : 0;
  const names = [...new Set((p.models || []).map(shortModel))]; // pi writes a model with and without its provider
  $("usage").replaceChildren(...[
    names.length ? h("span", { title: p.models.join("\n") }, names.slice(0, 2).join(", ") + (names.length > 2 ? ` +${names.length - 2}` : "")) : null,
    p.used ? h("span", { id: "context", className: share >= 90 ? "full" : "", title: `${p.used.toLocaleString()} tokens in the context after the last reply`
      + (p.size ? `, of ${p.size.toLocaleString()}` : ". This agent does not record the size of its context.") },
      p.size ? `${tokens(p.used)} of ${tokens(p.size)} context (${share}%)` : `${tokens(p.used)} context`) : null,
  ].filter(Boolean).flatMap((x, i) => (i ? [" · ", x] : [x])));
}

// fill loads the next or previous page when the reader is near an end.
async function fill() {
  const sc = $("scroll"), run = state.readRun;
  if (!state.open || state.filling === run) return;
  const down = state.to < state.count && sc.scrollTop + sc.clientHeight > sc.scrollHeight - 1200;
  const up = !down && state.from > 0 && sc.scrollTop < 800;
  if (!down && !up) return;
  state.filling = run;
  try {
    const offset = down ? state.to : Math.max(0, state.from - PAGE);
    const limit = down ? PAGE : state.from - offset;
    const p = await api("session", readParams({ offset, limit }));
    if (run !== state.readRun) return;
    const els = p.messages.map(message);
    if (down) {
      $("messages").append(...els);
      state.to = p.messages.length ? offset + p.messages.length : state.count;
    } else {
      const before = sc.scrollHeight, top = sc.scrollTop;
      $("messages").prepend(...els);
      sc.scrollTop = top + sc.scrollHeight - before;
      state.from = offset;
    }
  } catch (err) {
    toast("Could not load more: " + err.message);
    return;
  } finally {
    if (state.filling === run) state.filling = 0;
  }
  fill();
}
$("scroll").onscroll = fill;


function message(m) {
  const hit = m.ref === state.hit;
  if (m.kind === "tool") {
    const line = m.text.split("\n").find((l) => l.trim() && l.trim() !== m.tool) || "";
    const name = m.tool || (m.role === "assistant" ? "Tool call" : "Output");
    const pre = h("pre", {}, ...highlight(m.text));
    return h("details", { className: hit ? "hit" : "", open: hit }, h("summary", {}, h("b", {}, name), line.slice(0, 200)), pre, whole(m, pre, true));
  }
  if (m.kind === "summary") {
    const body = h("div", { className: "body" }, ...markdown(m.text));
    const size = m.before && m.after ? `${tokens(m.before)} → ${tokens(m.after)} tokens` : m.before ? `at ${tokens(m.before)} tokens` : "";
    return h("details", { className: "compacted" + (hit ? " hit" : ""), open: hit }, h("summary", { title: "The agent replaced the earlier messages with this to free up its context. The numbers are the tokens in the context at the last reply before and the first reply after." },
      h("b", {}, "Context compacted"), size), body, whole(m, body));
  }
  const body = h("div", { className: "body" }, ...markdown(m.text));
  return h("section", { className: `msg ${m.role === "user" ? "user" : ""} ${hit ? "hit" : ""}` },
    h("div", { className: "who" }, ...(m.role === "user" ? [h("b", {}, "You")] : [agentIcon(state.open.agent), h("b", {}, agentName(state.open.agent)), m.model ? h("span", { title: m.model }, shortModel(m.model)) : null]), m.ts ? h("time", { title: new Date(m.ts).toLocaleString() }, `${shortDate(m.ts)}, ${clock(m.ts)}`) : null),
    body, whole(m, body));
}

// whole offers the full text of a long message; the index holds only its first part.
function whole(m, body, plain) {
  if (!m.cut) return null;
  const s = state.open;
  const b = h("button", { className: "link more" }, "Show the full text");
  b.onclick = async () => {
    b.textContent = "Loading…";
    try {
      const { text } = await api("event", { agent: s.agent, machine: s.machine, session: s.session, ref: m.ref });
      body.replaceChildren(...(plain ? highlight(text) : markdown(text)));
      b.remove();
    } catch (err) {
      b.textContent = "Could not load it: " + err.message;
    }
  };
  return b;
}

// highlight marks the words of the current search.
function highlight(text) {
  const words = state.deleted ? [] : ($("q").value.match(/"[^"]+"|\S+/g) || []).map((w) => w.replace(/^"|"$|\*$/g, "")).filter((w) => w.length > 1);
  if (!words.length || !state.hit) return [text];
  const re = new RegExp(`(${words.map((w) => w.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")).join("|")})`, "gi");
  return text.split(re).map((p, i) => (i % 2 ? h("mark", {}, p) : p));
}

// inline handles `code` and **bold**.
function inline(text) {
  return text.split(/(`[^`\n]+`|\*\*[^*\n]+\*\*)/).flatMap((p, i) => {
    if (i % 2 === 0) return highlight(p);
    return p[0] === "`" ? [h("code", {}, ...highlight(p.slice(1, -1)))] : [h("strong", {}, ...highlight(p.slice(2, -2)))];
  });
}

// markdown renders the common subset: fences, headings, lists, quotes, tables, paragraphs.
function markdown(text) {
  const lines = text.split("\n"), out = [];
  let i = 0;
  const take = (re) => { const a = []; while (i < lines.length && re.test(lines[i])) a.push(lines[i++]); return a; };
  const LIST = /^\s*([-*+]|\d+[.)])\s+/, QUOTE = /^\s*>/, HEAD = /^#{1,6}\s+/, FENCE = /^\s*(```+|~~~+)/, TABLE = /^\s*\|.*\|\s*$/;
  const special = (l) => LIST.test(l) || QUOTE.test(l) || HEAD.test(l) || FENCE.test(l) || TABLE.test(l);
  while (i < lines.length) {
    const l = lines[i];
    if (!l.trim()) { i++; continue; }
    const fence = l.match(FENCE);
    if (fence) {
      const code = [];
      for (i++; i < lines.length && !lines[i].trim().startsWith(fence[1]); i++) code.push(lines[i]);
      i++;
      out.push(h("pre", {}, h("code", {}, ...highlight(code.join("\n")))));
    } else if (HEAD.test(l)) {
      out.push(h("h3", {}, ...inline(l.replace(HEAD, ""))));
      i++;
    } else if (QUOTE.test(l)) {
      out.push(h("blockquote", {}, h("p", {}, ...inline(take(QUOTE).map((x) => x.replace(/^\s*>\s?/, "")).join("\n")))));
    } else if (TABLE.test(l)) {
      const rows = take(TABLE).filter((x) => !/^[\s|:-]+$/.test(x))
        .map((x) => x.trim().slice(1, -1).split(/(?<!\\)\|/).map((c) => c.trim().replaceAll("\\|", "|")));
      out.push(h("table", {}, ...rows.map((r, n) => h("tr", {}, ...r.map((c) => h(n ? "td" : "th", {}, ...inline(c)))))));
    } else if (LIST.test(l)) {
      const first = l.match(/^\s*(\d+)/), list = h(first ? "ol" : "ul", first ? { start: +first[1] } : {});
      while (i < lines.length && (LIST.test(lines[i]) || (/^\s+\S/.test(lines[i]) && !FENCE.test(lines[i])))) {
        const item = [lines[i++].replace(LIST, "")];
        while (i < lines.length && /^\s+\S/.test(lines[i]) && !special(lines[i])) item.push(lines[i++].trim());
        const depth = lines[i - item.length].match(/^\s*/)[0].length;
        const li = h("li", {}, ...inline(item.join(" ")));
        if (depth > 1) li.style.marginLeft = Math.min(depth, 12) * 6 + "px";
        list.append(li);
      }
      out.push(list);
    } else {
      const para = [lines[i++]];
      while (i < lines.length && lines[i].trim() && !special(lines[i])) para.push(lines[i++]);
      out.push(h("p", {}, ...inline(para.join("\n"))));
    }
  }
  return out;
}

$("back").onclick = closeSession;
$("delete").onclick = () => remove([state.open]);
$("restore").onclick = () => restore([state.open]);
$("tools").onchange = readAt;
$("resume").onclick = async () => {
  const s = state.open, f = RESUME[s.agent];
  await navigator.clipboard.writeText(f ? f(s.session) : s.session);
  toast(f ? "Copied the resume command" : "Copied the session ID");
};

// ---- insights

const view = insights({ h, api, root: $("insights"), setProject: (p) => setProject(p), setAgent: (a) => { $("agent").value = a; loadList(); } });
view.onBack(() => toggleInsights(false));
const loadInsights = () => view.load({ agent: $("agent").value, machine: $("machine").value, since: $("since").value, project: state.project }, state.charts);

function toggleInsights(on) {
  state.insights = on;
  view.hide();
  if (on) {
    closeSession();
    if ($("since").value) loadInsights();
    else { // a page over all time takes seconds, so it opens with the last month
      $("since").value = "30d";
      loadList();
    }
  }
  document.body.classList.toggle("reading", on);
  $("insights").hidden = !on;
  $("empty").hidden = on;
  $("show-insights").setAttribute("aria-pressed", on);
}
$("show-insights").onclick = () => {
  if (state.deleted) toggleTrash();
  toggleInsights(!state.insights);
};

// ---- filters

function setProject(cwd) {
  state.project = cwd;
  $("project").hidden = !cwd;
  $("project").textContent = cwd && `${base(cwd)} ✕`;
  $("project").title = cwd && `Clear the folder filter: ${cwd}`;
  if (state.deleted) toggleTrash();
  else loadList();
}
$("project").onclick = () => setProject("");

function toggleTrash() {
  if (state.insights) toggleInsights(false);
  state.deleted = !state.deleted;
  $("trash").textContent = state.deleted ? "Back to sessions" : "Recently deleted";
  document.querySelectorAll("aside header input, aside header select").forEach((e) => (e.disabled = state.deleted));
  closeSession();
  loadList();
}
$("trash").onclick = toggleTrash;

let typing;
$("q").oninput = () => { clearTimeout(typing); typing = setTimeout(loadList, 200); };
for (const id of ["agent", "machine", "since"]) $(id).onchange = () => loadList();

async function loadMeta() {
  const m = await api("meta");
  state.charts = m.charts;
  for (const [id, all] of [["agent", "All agents"], ["machine", "All machines"]]) {
    const el = $(id), was = el.value;
    el.replaceChildren(new Option(all, ""), ...(m.facets[id] || []).map((f) => new Option(`${id === "agent" ? agentName(f.name) : f.name} (${f.count})`, f.name)));
    el.value = was;
    if (el.selectedIndex < 0) el.value = "";
  }
  const n = (m.facets.agent || []).reduce((a, f) => a + f.count, 0);
  const at = m.updated ? Date.parse(m.updated) : 0;
  const day = at && dayName(at) === "Today" ? "" : shortDate(at) + " ";
  $("status").textContent = plural(n, "session") + (at ? ` · updated ${day}${clock(at)}` : "");
}

// ---- keyboard

document.onkeydown = (e) => {
  if ($("confirm").open || e.metaKey || e.ctrlKey || e.altKey) return;
  const field = e.target.matches("input:not([type=checkbox]), select");
  if (e.key === "Escape") {
    if (state.picked.size) { state.picked.clear(); drawList(); }
    else if (state.insights) toggleInsights(false);
    else if (e.target === $("q")) { $("q").value = ""; $("q").blur(); loadList(); }
    return;
  }
  if (e.key === "/" && !field) { e.preventDefault(); $("q").focus(); $("q").select(); return; }
  const move = { ArrowDown: 1, j: 1, ArrowUp: -1, k: -1 }[e.key];
  if (move && !(field && (e.target !== $("q") || e.key.length === 1)) && !$("scroll").contains(e.target)) {
    e.preventDefault();
    const at = state.open ? state.rows.findIndex((s) => keyOf(s) === keyOf(state.open)) : -1;
    const s = state.rows[at < 0 ? 0 : at + move];
    if (s) { openSession(s); document.querySelector(".row.open")?.scrollIntoView({ block: "nearest" }); }
    return;
  }
  if ((e.key === "Backspace" || e.key === "Delete") && !field) {
    e.preventDefault();
    if (state.picked.size) remove(pickedRows());
    else if (state.open) remove([state.open]);
  }
};

loadMeta().catch((err) => ($("status").textContent = err.message));
loadList();
