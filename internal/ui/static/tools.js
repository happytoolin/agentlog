import { api, h, icon, plural, problem, toolName } from "./util.js";
import { block, code, diff, langOf, patch } from "./render.js";

const first = (o, ...names) => names.map((n) => o?.[n]).find((v) => v != null && v !== "");
const text = (v) => (typeof v === "string" ? v : JSON.stringify(v, null, 2));
const plain = (s) => s.replace(/\x1b\[[0-9;?]*[A-Za-z]|\x1b\][^\x07]*\x07/g, ""); // without the colours of a terminal
const oneLine = (s) => s.split("\n").find((l) => l.trim())?.trim().slice(0, 300) || "";

// command is the shell command of a call, if it is one.
function command(input) {
  const c = first(input, "command", "cmd", "script");
  if (Array.isArray(c)) return c.length === 3 && /^-\w*c$/.test(c[1]) ? c[2] : c.join(" ");
  return typeof c === "string" ? c : "";
}
const PATHS = ["file_path", "filePath", "path", "relativeWorkspacePath", "targetFile", "target_file", "notebook_path"];
const pathOf = (input) => { const p = first(input, ...PATHS); return typeof p === "string" ? p : ""; };
const inPatch = (s) => typeof s === "string" && s.includes("*** Begin Patch");
const patchPaths = (s) => [...s.matchAll(/^\*\*\* (?:Update|Add|Delete) File: (.+)$/gm)].map((m) => m[1]);

// edits are the replacements that a call makes: [before, after].
function edits(input) {
  const pair = (e) => [first(e, "old_string", "oldString", "oldText", "old_str"), first(e, "new_string", "newString", "newText", "new_str")];
  const list = Array.isArray(input?.edits) ? input.edits.map(pair) : [pair(input)];
  return list.filter(([a, b]) => typeof (a ?? b) === "string").map(([a, b]) => [a ?? "", b ?? ""]);
}

// preview is the part of a call that says most about it, on one line.
function preview(call, cwd) {
  const { input } = call, near = (p) => (cwd && p.startsWith(cwd + "/") ? p.slice(cwd.length + 1) : p);
  if (typeof input === "string") return inPatch(input) ? patchPaths(input).map(near).join(", ") : oneLine(input);
  if (!input || typeof input !== "object") return "";
  const cmd = command(input);
  if (inPatch(cmd)) return patchPaths(cmd).map(near).join(", ");
  if (cmd) return oneLine(cmd);
  if (inPatch(input.patchText)) return patchPaths(input.patchText).map(near).join(", ");
  if (Array.isArray(input.changes)) return input.changes.map((c) => near(c.path || "")).join(", ");
  const what = first(input, "pattern", "query", "url", "description", "globPattern", "search_term", "prompt", "title", "message"), path = pathOf(input);
  if (typeof what === "string") return oneLine(what) + (path ? `  in ${near(path)}` : "");
  if (path) return near(path);
  if (Array.isArray(input.todos)) return plural(input.todos.length, "item");
  return oneLine(String(Object.values(input).find((v) => typeof v === "string" || typeof v === "number") ?? ""));
}

function fields(input) {
  return h("dl", { className: "fields" }, Object.entries(input).filter(([, v]) => v !== null && v !== "").map(([k, v]) => h("div", {}, h("dt", {}, k),
    h("dd", {}, typeof v === "object" ? block(code(text(v), "json"), text(v)) : String(v).includes("\n") ? block([String(v)], String(v)) : String(v)))));
}

function show(call) {
  const { input } = call;
  if (input == null) return [];
  if (typeof input === "string") return [block(inPatch(input) ? patch(input) : code(input, "js"), input)];
  if (typeof input !== "object") return [block([String(input)], String(input))];
  const cmd = command(input), path = pathOf(input), out = [], pairs = edits(input);
  const where = path ? h("p", { className: "path" }, path) : null;
  if (cmd) {
    if (typeof input.description === "string") out.push(h("p", { className: "path" }, input.description));
    out.push(block(inPatch(cmd) ? patch(cmd) : code(cmd, "sh"), cmd));
  } else if (pairs.length) {
    out.push(where, ...pairs.map(([a, b]) => block(diff(a, b), b, "diff")));
  } else if (typeof input.patchText === "string") {
    out.push(block(patch(input.patchText), input.patchText, "diff"));
  } else if (Array.isArray(input.changes)) {
    for (const c of input.changes) out.push(h("p", { className: "path" }, c.path || ""), c.diff ? block(patch(c.diff), c.diff, "diff") : null);
  } else if (typeof first(input, "content", "contents", "file_text") === "string" && path) {
    const c = first(input, "content", "contents", "file_text");
    out.push(where, block(code(c, langOf(path)), c));
  } else if (Array.isArray(input.todos)) {
    out.push(h("ul", { className: "todos" }, input.todos.map((t) => h("li", { className: t.status || "" }, t.status === "completed" ? icon("check") : h("i", {}), t.content || t.title || text(t)))));
  } else if (Object.keys(input).length) {
    out.push(fields(input));
  }
  return out.filter(Boolean);
}

function result(output) {
  let s = plain(output).replace(/\s+$/, "");
  if (!s.trim()) return h("p", { className: "path" }, "No output");
  if (/^\s*[[{]/.test(s) && s.length < 100000) {
    try { s = JSON.stringify(JSON.parse(s), null, 2); return block(code(s, "json"), s, "out"); } catch { /* not JSON */ }
  }
  return block([s], s, "out");
}

function row(call, cwd) {
  const name = call.name ? toolName(call.name) : "Output", line = call.name ? preview(call, cwd) : oneLine(plain(call.output || ""));
  const d = h("details", { className: "call" }, h("summary", {}, h("b", {}, name), h("span", {}, line), call.failed ? h("em", {}, "failed") : null));
  // The inside is made when it is first opened: some calls write whole files.
  d.fill = () => {
    if (d.children.length > 1) return;
    d.append(h("div", { className: "inside" }, show(call), call.output != null ? result(call.output) : null));
  };
  d.addEventListener("toggle", () => { if (d.open) { d.fill(); d.dispatchEvent(new Event("drawn", { bubbles: true })); } });
  return d;
}

// join puts an output with its call.
function join(events) {
  const out = [], byID = new Map();
  for (const e of events) {
    for (const c of e.calls) {
      const call = byID.get(c.id);
      if (c.id && !c.name && call && call.output == null) {
        call.output = c.output;
        call.failed ||= c.failed;
        call.refs.push(e.ref);
        continue;
      }
      const x = { ...c, refs: [e.ref] };
      out.push(x);
      if (c.id && c.name) byID.set(c.id, x);
    }
  }
  return out;
}

// group is the line that stands for the tool calls between two messages. Opening it loads them.
export function group(tools, { session, after, cwd }) {
  const n = tools.calls.reduce((a, c) => a + c.count, 0);
  const names = tools.calls.slice(0, 4).map((c) => (n === c.count ? toolName(c.name) : `${c.count} ${toolName(c.name)}`));
  if (tools.calls.length > 4) names.push(`${tools.calls.length - 4} more`);
  const list = h("div", { className: "calls" });
  const el = h("details", { className: "tools" }, h("summary", { title: tools.calls.map((c) => `${c.count} × ${toolName(c.name)}`).join("\n") }, icon("tools"), h("b", {}, n ? plural(n, "tool call") : plural(tools.events, "tool event")), h("span", {}, names.join(", "))), list);
  let events = [], loading;
  const open = new Set();

  async function load(all) {
    do {
      const r = await api("tools", { agent: session.agent, machine: session.machine, session: session.session, after, offset: events.length, limit: 100 });
      events = events.concat(r.events);
      el.more = r.more;
    } while (all && el.more);
    const rows = join(events).map((c) => {
      const d = row(c, cwd);
      d.refs = c.refs;
      if (open.has(c.refs[0]) || events.length < 3) d.open = true;
      d.addEventListener("toggle", () => (d.open ? open.add(c.refs[0]) : open.delete(c.refs[0])));
      return d;
    });
    list.replaceChildren(...rows);
    if (el.more) {
      const b = h("button", { className: "link", onclick: () => { b.textContent = "Loading…"; loading = null; el.load(); } }, "Show more");
      list.append(b);
    }
    el.dispatchEvent(new Event("drawn", { bubbles: true }));
  }
  el.load = (all) => {
    if (!loading || (all && el.more)) {
      if (!events.length) list.replaceChildren(h("p", { className: "path" }, "Loading…"));
      loading = load(all).catch((err) => { loading = null; 
        const retry = () => el.load(all);
        if (!events.length) list.replaceChildren(problem("Could not load the tool calls", err, retry));
        else list.lastChild.replaceWith(problem("Could not load more tool calls", err, retry)); });
    }
    return loading;
  };
  el.addEventListener("toggle", () => { if (el.open) el.load(); });
  // reveal opens the group and the call on the given line.
  el.reveal = async (ref) => {
    el.open = true;
    await el.load();
    let d = [...list.children].find((x) => x.refs?.includes(ref));
    if (!d && el.more) { await el.load(true); d = [...list.children].find((x) => x.refs?.includes(ref)); }
    if (d) { d.open = true; d.fill(); }
    return d || el;
  };
  return el;
}
