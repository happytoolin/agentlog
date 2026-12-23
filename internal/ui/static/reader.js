import { agentIcon, agentName } from "./icons.js";
import { group } from "./tools.js";
import { anyOf, exactly, mark, markdown } from "./render.js";
import { $, api, base, clock, copy, dayName, h, icon, keyOf, plural, problem, shortDate, shortModel, store, titleOf, tokens } from "./util.js";

const PAGE = 100;
// Notes that Claude Code writes as messages of the user: how they start, and what they are.
const NOTES = [["Base directory for this skill:", "Skill loaded", true], ["Another Claude session sent a message:", "Message from another session"],
  ["[Request interrupted by user", "Interrupted"], ["[Image: ", "Image"]];
const RESUME = { claude: (id) => `claude --resume ${id}`, codex: (id) => `codex resume ${id}`, pi: (id) => `pi --session ${id}` };

// reader shows one conversation. on has: open(session), project(cwd), place(ref), toast(text), query().
export function reader(on) {
  const sc = $("scroll"), box = $("messages");
  let s = null, run = 0, from = 0, to = 0, count = 0, hit = "", filling = 0, marks = [], finds = [], found = -1, findRun = 0, missing = false;
  const id = () => ({ agent: s.agent, machine: s.machine, session: s.session });

  function open(session, { at = "", isHit = false, deleted = false } = {}) {
    const same = s && keyOf(s) === keyOf(session);
    s = session;
    hit = isHit ? at : "";
    s.deleted = deleted;
    $("reader").hidden = false;
    head();
    if (!same) {
      closeFind();
      loadOutline();
      loadRelated();
    } else if (missing || $("marks").querySelector(".problem")) {
      missing = false;
      loadOutline();
      loadRelated();
    }
    return read(at);
  }

  function head() {
    $("title").textContent = $("title").title = titleOf(s);
    document.title = titleOf(s) + " · agentlog";
    const when = s.started ? `${dayName(s.started)}, ${clock(s.started)}` : "";
    const parts = [s.cwd ? h("button", { className: "link", title: `Show only ${s.cwd}`, onclick: () => on.project(s.cwd) }, base(s.cwd)) : null,
      s.branch !== "HEAD" && s.branch, agentName(s.agent), s.machine, when].filter(Boolean);
    $("sub").replaceChildren(...parts.flatMap((x, i) => (i ? [" · ", x] : [x])));
    $("logo").replaceChildren(agentIcon(s.agent));
    $("delete").title = s.deleted ? "Delete forever" : "Delete this session (⌫)";
    $("restore").hidden = !s.deleted;
  }

  function close() {
    s = null;
    run++;
    closeFind();
    document.title = "agentlog";
    $("reader").hidden = true;
  }

  // ---- messages

  async function read(at) {
    const me = ++run;
    box.replaceChildren();
    $("usage").replaceChildren();
    const slow = setTimeout(() => { if (me === run) box.replaceChildren(h("p", { className: "note" }, "Loading…")); }, 300);
    try {
      const p = await api("session", { ...id(), limit: PAGE, ...(at ? { at } : {}) });
      if (me !== run) return;
      if (!s.started && !s.title) Object.assign(s, p.info); // opened from a link: only its ID was known
      head();
      [from, to, count] = [p.offset, p.offset + p.messages.length, p.total];
      box.replaceChildren(...rows(p, true));
      usage(p);
      if (!box.children.length) box.append(h("p", { className: "note" }, "This session has no messages."));
      const el = at && byRef(at);
      if (el) el.scrollIntoView({ block: hit ? "center" : "start" });
      else sc.scrollTop = 0;
      paint();
      await fill();
      follow();
    } catch (err) {
      if (me !== run) return;
      box.replaceChildren(err.status === 404
        ? problem("This session is not here", new Error(`${agentName(s.agent)} session ${s.session} is not in the index. It may be deleted, or not synced from ${s.machine || "its machine"} yet.`), () => read(at))
        : problem("Could not open this session", err, () => read(at)));
    } finally {
      clearTimeout(slow);
    }
  }

  // One line of a transcript can hold thinking and an answer, which then share a ref: take
  // the one with the given text, else the answer.
  const byRef = (ref, text) => {
    const all = [...box.children].filter((e) => e.dataset.ref === ref);
    return (text && all.find((e) => e.textContent.toLowerCase().includes(text.toLowerCase()))) || all.find((e) => !e.matches(".thinking")) || all[0];
  };
  const gap = (tools, after) => {
    const g = group(tools, { session: id(), after, cwd: s.cwd });
    if (toolsOpen()) watch.observe(g);
    return g;
  };
  const rows = (p) => [p.lead ? gap(p.lead, "") : null, ...p.messages.flatMap((m) => [message(m), m.tools ? gap(m.tools, m.ref) : null])].filter(Boolean);

  function message(m) {
    const cls = m.ref === hit ? " hit" : "", data = { ref: m.ref, ts: m.ts };
    if (m.kind === "summary") {
      const size = m.before && m.after ? `${tokens(m.before)} → ${tokens(m.after)} tokens` : m.before ? `at ${tokens(m.before)} tokens` : "";
      const body = h("div", { className: "body" }, markdown(m.text));
      return h("details", { className: "compacted" + cls, open: !!cls, data }, h("summary", { title: "The agent replaced the earlier messages with this to free up its context. The numbers are the tokens in the context at the last reply before and the first reply after." },
        h("b", {}, "Context compacted"), h("span", {}, size)), body, whole(m, body));
    }
    if (m.role === "thinking") {
      const line = m.text.split("\n")[0].replace(/\*\*/g, "");
      return h("details", { className: "thinking" + cls, open: !!cls, data }, h("summary", {}, h("b", {}, "Thinking"), h("span", {}, line)), h("div", { className: "body" }, markdown(m.text)));
    }
    const note = m.role === "user" && NOTES.find(([start]) => m.text.startsWith(start));
    if (note) {
      const line = m.text.slice(note[0].length).replace(/<[^>]*>/g, "").trim().split("\n")[0].replace(/\]$/, "");
      return h("details", { className: "thinking" + cls, open: !!cls, data }, h("summary", {}, h("b", {}, note[1]), h("span", {}, note[2] ? base(line) : line)), h("div", { className: "body" }, markdown(m.text)));
    }
    const user = m.role === "user", body = h("div", { className: "body" }, markdown(m.text));
    const time = m.ts ? h("time", { title: new Date(m.ts).toLocaleString() }, `${shortDate(m.ts)}, ${clock(m.ts)}`) : null;
    const el = h("section", { className: `msg ${user ? "user" : "agent-msg"}${cls}`, data: { ...data, model: user ? "" : m.model || "" } },
      h("div", { className: "who" }, user ? h("b", {}, s.helper ? "Prompt" : "You")
        : [agentIcon(s.agent), h("b", {}, agentName(s.agent)), m.model ? h("span", { title: m.model }, shortModel(m.model)) : null], time), body, whole(m, body));
    if (user && (m.text.length > 3000 || m.text.split("\n").length > 40)) {
      body.classList.add("clamp");
      const b = h("button", { className: "link more" }, "Show all of this prompt");
      b.onclick = () => { body.classList.remove("clamp"); b.remove(); };
      if (cls) body.classList.remove("clamp");
      else el.append(b);
    }
    return el;
  }

  // whole offers the full text of a long message; the index holds only its first part.
  function whole(m, body) {
    if (!m.cut) return null;
    const b = h("button", { className: "link more" }, "Show the full text"), who = id();
    b.onclick = async () => {
      b.textContent = "Loading…";
      try {
        body.replaceChildren(...markdown((await api("event", { ...who, ref: m.ref })).text));
        body.classList.remove("clamp");
        b.remove();
        paint();
      } catch (err) {
        b.textContent = "Could not load it: " + err.message;
      }
    };
    return b;
  }

  // usage shows the models of the session and how full its context was at the end.
  function usage(p) {
    const share = p.size ? Math.round((100 * p.used) / p.size) : 0;
    const names = [...new Set((p.models || []).map(shortModel))]; // pi writes a model with and without its provider
    const out = [plural(count, "message")];
    if (names.length) out.push(h("span", { title: p.models.join("\n") }, names.slice(0, 2).join(", ") + (names.length > 2 ? ` +${names.length - 2}` : "")));
    if (p.used) out.push(h("span", { id: "context", className: share >= 90 ? "full" : "", title: `${p.used.toLocaleString()} tokens in the context after the last reply`
      + (p.size ? `, of ${p.size.toLocaleString()}` : ". This agent does not record the size of its context.") },
      p.size ? `${tokens(p.used)} of ${tokens(p.size)} context (${share}%)` : `${tokens(p.used)} context`));
    $("usage").replaceChildren(...out.flatMap((x, i) => (i ? [" · ", x] : [x])));
  }

  // fill loads the next or previous page when the reader is near an end.
  async function fill() {
    const me = run;
    if (!s || filling === me) return;
    const down = to < count && sc.scrollTop + sc.clientHeight > sc.scrollHeight - 1500;
    const up = !down && from > 0 && sc.scrollTop < 1000;
    if ((!down && !up) || box.querySelector(":scope > .problem")) return;
    filling = me;
    try {
      const offset = down ? to : Math.max(0, from - PAGE), limit = down ? PAGE : from - offset;
      const p = await api("session", { ...id(), offset, limit });
      if (me !== run) return;
      if (down) {
        box.append(...rows(p));
        to = p.messages.length ? offset + p.messages.length : count;
      } else {
        const before = sc.scrollHeight, top = sc.scrollTop;
        box.prepend(...rows(p));
        sc.scrollTop = top + sc.scrollHeight - before;
        from = offset;
      }
      paint();
    } catch (err) {
      if (me !== run) return;
      const p = problem("Could not load more messages", err, () => { p.remove(); fill(); });
      down ? box.append(p) : box.prepend(p);
      return;
    } finally {
      if (filling === me) filling = 0;
    }
    return fill();
  }

  // ---- tool calls

  const toolsOpen = () => store.get("tools") === "open";
  // With all calls shown, a group loads when it comes near the screen.
  const watch = new IntersectionObserver((es) => es.forEach((e) => {
    if (e.isIntersecting) { watch.unobserve(e.target); e.target.open = true; }
  }), { root: sc, rootMargin: "600px" });
  $("tools").onclick = () => {
    const show = !toolsOpen();
    store.set("tools", show ? "open" : "");
    $("tools").ariaPressed = show;
    const top = current();
    const at = top?.getBoundingClientRect().top;
    box.querySelectorAll(":scope > .tools").forEach((g) => { if (show) watch.observe(g); else { watch.unobserve(g); g.open = false; } });
    if (top) sc.scrollTop += top.getBoundingClientRect().top - at;
  };
  $("tools").ariaPressed = toolsOpen();

  // ---- places

  // current is the message at the top of the screen.
  function current() {
    const top = sc.getBoundingClientRect().top + 24, all = [...box.children].filter((e) => e.dataset.ref);
    let a = 0, b = all.length;
    while (a < b) { const m = (a + b) >> 1; if (all[m].getBoundingClientRect().bottom > top) b = m; else a = m + 1; }
    return all[a];
  }

  async function go(ref, after, text) {
    const target = after ?? ref;
    const me = s;
    if (target ? !byRef(target) : from > 0) await read(target);
    if (s !== me) return;
    let el = target ? byRef(target, text) : box.firstElementChild;
    if (after != null) {
      let g = target ? el?.nextElementSibling : el;
      while (g && !g.reveal && g.dataset.ref === target) g = g.nextElementSibling; // thinking and answer on one line
      if (g?.reveal) el = await g.reveal(ref);
      paint();
    }
    if (!el || s !== me) return;
    el.querySelector(":scope > .clamp")?.classList.remove("clamp");
    if (el.matches(".compacted, .thinking")) el.open = true;
    el.scrollIntoView({ block: el.offsetHeight > sc.clientHeight - 80 ? "start" : after != null ? "center" : "start" });
    el.classList.remove("flash");
    void el.offsetWidth; // starts the animation again
    el.classList.add("flash");
    fill();
  }

  let timer;
  function follow() {
    clearTimeout(timer);
    timer = setTimeout(() => {
      const el = s && current();
      if (!el) return;
      on.place(sc.scrollTop < 40 && !from ? "" : el.dataset.ref);
      drawPlace(el);
    }, 120);
  }
  sc.onscroll = () => { fill(); follow(); };

  // ---- outline: the prompts of the user

  async function loadOutline() {
    marks = [];
    $("marks").replaceChildren();
    $("outline").classList.add("none"); // until it is known that there are prompts
    const me = s;
    try {
      const r = await api("outline", id());
      if (s !== me) return;
      for (const m of r.marks) m.text = m.text.replace(/<\/?pasted_content[^>]*>/g, " ").trim() || "Pasted text";
      marks = r.marks.filter((m, i) => m.kind === "summary" || m.text !== r.marks[i - 1]?.text);
    } catch (err) {
      if (s === me) missing = !!err.offline;
      if (s === me && !err.offline && err.status !== 404) { $("marks").replaceChildren(problem("Could not load the prompts", err, loadOutline)); $("outline").classList.remove("none"); }
      return;
    }
    let day = "";
    $("marks").replaceChildren(...marks.flatMap((m, i) => {
      const d = m.ts ? dayName(m.ts) : "", out = d && d !== day ? [h("h3", {}, (day = d))] : [];
      m.el = h("button", { className: m.kind === "summary" ? "cut" : "", title: m.text, onclick: () => { if (innerWidth < 1100) showOutline(false); go(m.ref); } }, m.kind === "summary" ? "Context compacted" : m.text);
      return [...out, m.el];
    }));
    $("outline").classList.toggle("none", marks.length < 2);
    const el = current();
    if (el) drawPlace(el);
  }
  // here is the index of the outline entry that the given message belongs to.
  function here(el) {
    const at = new Map(marks.map((m, i) => [m.ref, i]));
    for (let e = el; e; e = e.previousElementSibling) if (at.has(e.dataset?.ref)) return at.get(e.dataset.ref);
    const ts = +el.dataset.ts;
    return ts ? marks.findLastIndex((m) => m.ts <= ts) : -1;
  }
  function drawPlace(el) {
    const i = here(el);
    marks.forEach((m, n) => m.el?.classList.toggle("here", n === i));
    marks[i]?.el?.scrollIntoView({ block: "nearest" });
    const n = marks.slice(0, i + 1).filter((m) => m.kind !== "summary").length, all = marks.filter((m) => m.kind !== "summary").length;
    $("outline-count").textContent = all ? `${n || 1} of ${all.toLocaleString()}` : "";
  }
  function step(by) {
    const el = current();
    if (!el || !marks.length) return;
    let i = here(el);
    // Going back from the middle of an answer goes to its own prompt first.
    if (by < 0 && i >= 0 && marks[i].ref !== el.dataset.ref) i++;
    const m = marks[Math.max(0, Math.min(marks.length - 1, i + by))];
    if (m) go(m.ref);
  }
  const wide = () => innerWidth >= 1100;
  function showOutline(show) {
    if (wide()) store.set("outline", show ? "" : "closed");
    $("outline").hidden = !show;
    $("toggle-outline").ariaPressed = show;
  }
  $("toggle-outline").onclick = () => showOutline($("outline").hidden);
  showOutline(wide() && store.get("outline") !== "closed");
  $("outline-close").onclick = () => showOutline(false);

  // ---- find in this session

  function openFind() {
    $("find").hidden = false;
    $("find-text").focus();
    $("find-text").select();
  }
  function closeFind() {
    if ($("find").hidden) return;
    $("find").hidden = true;
    findRun++;
    finds = [];
    found = -1;
    $("find-text").value = $("find-count").textContent = "";
    paint();
  }
  let typing;
  $("find-text").oninput = () => { clearTimeout(typing); typing = setTimeout(find, 200); };
  async function find() {
    const me = ++findRun, q = $("find-text").value;
    paint();
    if (q.trim().length < 2) { finds = []; found = -1; $("find-count").textContent = ""; return; }
    try {
      const r = await api("find", { ...id(), text: q });
      if (me !== findRun) return;
      finds = r.marks;
    } catch (err) {
      if (me === findRun) $("find-count").textContent = "Could not search";
      return on.toast("Could not search: " + err.message);
    }
    // Start at the first match after the place on the screen.
    const ts = +(current()?.dataset.ts || 0);
    found = Math.max(0, finds.findIndex((m) => m.ts >= ts)) - 1;
    if (finds.length) nextFind(1);
    else $("find-count").textContent = "No match";
  }
  function nextFind(by) {
    if (!finds.length) return;
    found = (found + by + finds.length) % finds.length;
    const m = finds[found];
    $("find-count").textContent = `${(found + 1).toLocaleString()} of ${finds.length === 1000 ? "1,000+" : finds.length.toLocaleString()}`;
    go(m.ref, m.kind === "tool" ? m.after || "" : undefined, $("find-text").value);
  }
  $("find-text").onkeydown = (e) => {
    if (e.key === "Enter") { e.preventDefault(); clearTimeout(typing); finds.length ? nextFind(e.shiftKey ? -1 : 1) : find(); }
    if (e.key === "Escape") { e.stopPropagation(); closeFind(); sc.focus(); }
  };
  $("find-prev").onclick = () => nextFind(-1);
  $("find-next").onclick = () => nextFind(1);
  $("find-close").onclick = closeFind;
  $("open-find").onclick = () => ($("find").hidden ? openFind() : closeFind());

  // paint marks the text to find, or the words of the search that led here.
  function paint() {
    mark(box, !$("find").hidden ? exactly($("find-text").value) : hit ? anyOf(on.query()) : null);
  }
  box.addEventListener("drawn", paint);

  // ---- the session that started this one, and the ones it started

  async function loadRelated() {
    const el = $("related"), me = s;
    el.replaceChildren();
    el.hidden = true;
    if (s.deleted) return;
    let r;
    try {
      r = await api("related", { agent: s.agent, session: s.session });
    } catch (err) {
      if (s !== me || err.offline) return;
      return on.toast("Could not load the helper sessions: " + err.message);
    }
    if (s !== me) return;
    const link = (x) => h("button", { className: "link", title: titleOf(x), onclick: () => on.open(x) }, titleOf(x));
    if (r.parent.length) el.append(h("p", {}, "Started by ", agentIcon(r.parent[0].agent), link(r.parent[0])));
    if (r.helpers.length) {
      el.append(h("details", {}, h("summary", {}, h("b", {}, plural(r.helpers.length, "helper session"))),
        h("ul", {}, r.helpers.map((x) => h("li", {}, agentIcon(x.agent), link(x),
          h("span", {}, [agentName(x.agent), plural(x.messages, "message"), x.helpers ? plural(x.helpers, "helper") : "", x.started ? clock(x.started) : ""].filter(Boolean).join(" · ")))))));
    }
    el.hidden = !el.children.length;
  }

  // handoff is the text that lets any agent continue this session: what it is, and how to read it.
  function handoff() {
    const last = 40, cut = (t) => { t = t.replace(/\s+/g, " ").trim(); return t.length > 200 ? t.slice(0, 200) + "…" : t; };
    const skip = Math.max(0, count - last), resume = RESUME[s.agent]?.(s.session);
    return [
      "Continue the agent session below. Read it before you do anything, then tell me in a few lines where it stopped and carry on from there.",
      "",
      `Title: ${cut(titleOf(s))}`,
      `Session ID: ${s.session}`,
      `Agent: ${agentName(s.agent)}${s.model ? ` (${s.model})` : ""}, on machine ${s.machine}`,
      s.cwd && `Folder: ${s.cwd}${s.branch && s.branch !== "HEAD" ? ` (branch ${s.branch})` : ""}`,
      s.ended && `Last active: ${new Date(s.ended).toLocaleString("sv").slice(0, 16)}${count ? `, ${plural(count, "message")}` : ""}`,
      "",
      "How to read it, with agentlog:",
      `- MCP: call the tool session with session_id "${s.session}"${skip ? ` and offset ${skip} for the last ${last} messages, then go back as far as you need` : ""}. Use search with the same session_id to find details; include_tools adds commands and output.`,
      `- Shell: agentlog session ${skip ? `--offset ${skip} ` : ""}${s.session}`,
      resume && `- In ${agentName(s.agent)} on ${s.machine} you can also reopen it: ${resume}`,
      "",
      "Check the current state of the files first: they may have changed since. The session is history, so do not run its old commands again without a reason.",
    ].filter((x) => x || x === "").join("\n");
  }
  $("handoff").onclick = async () => {
    on.toast(await copy(handoff()) ? "Copied. Paste it into any agent to continue this session there." : "Your browser did not allow copying.");
  };

  for (const [b, name] of [["open-find", "find"], ["toggle-outline", "outline"], ["tools", "tools"], ["handoff", "ai"], ["delete", "trash"], ["back", "back"],
    ["find-prev", "up"], ["find-next", "down"], ["find-close", "close"], ["outline-close", "close"]]) $(b).prepend(icon(name));

  return { open, close, step, openFind, get session() { return s; }, handoff: () => $("handoff").click(), get loaded() { return !!box.querySelector(".msg"); }, get finding() { return !$("find").hidden; } };
}
