import { agentIcon, agentName } from "./icons.js";
import { api, base, h, icon, problem, shortDate, titleOf, toolName } from "./util.js";

// Each agent keeps its colour whatever the filters show. The order is that of the palette,
// whose neighbours stay apart for colour-blind readers too.
const SLOTS = ["claude", "codex", "cursor", "pi", "droid", "copilot", "opencode", "zcode"];
const colour = (agent) => `var(--s${SLOTS.indexOf(agent) + 1})`; // --s0 is for all others
const slot = (agent) => (SLOTS.indexOf(agent) + 1) || 9;

const METRICS = { output_tokens: "Output tokens", cost_usd: "API cost", prompts: "Prompts", sessions: "Sessions", tool_calls: "Tool calls" };
const DAYS = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"];
const NS = "http://www.w3.org/2000/svg";

const pad = (n) => String(n).padStart(2, "0");
const iso = (d) => `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
const short = (n) => (n < 1e4 ? Math.round(n).toLocaleString() : new Intl.NumberFormat([], { notation: "compact", maximumFractionDigits: 1 }).format(n));

const money = (n) => (!n ? "$0" : n >= 1e4 ? "$" + short(n) : "$" + n.toLocaleString([], { minimumFractionDigits: n < 100 ? 2 : 0, maximumFractionDigits: n < 100 ? 2 : 0 }));
const amount = (field, n) => (field === "cost_usd" ? money(n) : short(n));
const exact = (field, n) => (field === "cost_usd" ? money(n) : n.toLocaleString());

function svg(tag, attrs, ...kids) {
  const e = document.createElementNS(NS, tag);
  for (const k in attrs) e.setAttribute(k, attrs[k]);
  e.append(...kids);
  return e;
}

export function insights({ root, setProject, setAgent, open }) {
  let metric = "output_tokens", data = null, before = null, run = 0, params = {};
  const tip = h("div", { id: "tip", hidden: true });
  document.body.append(tip);
  const body = h("div", { className: "in-body" });
  const pick = h("div", { className: "tabs", role: "group", ariaLabel: "What to count" }, Object.entries(METRICS).map(([k, v]) => {
    const b = h("button", { ariaPressed: k === metric }, v);
    b.onclick = () => { metric = k; [...pick.children].forEach((x) => (x.ariaPressed = x === b)); draw(); };
    return b;
  }));
  const back = h("button", { className: "in-back quiet", ariaLabel: "Back to the list" }, icon("back"));
  const span = h("p", {});
  root.append(h("header", {}, back, h("div", { className: "heading" }, h("h1", {}, "Insights"), span), pick), body);

  function show(e, title, rows) {
    tip.replaceChildren(h("p", {}, title), ...rows.map(([value, name, c]) => {
      const key = h("i", {});
      if (c) key.style.background = c;
      return h("div", {}, c ? key : null, h("b", {}, value), h("span", {}, name));
    }));
    tip.hidden = false;
    const at = e.target.getBoundingClientRect(), x = e.clientX || at.left + at.width / 2, y = e.clientY || at.top;
    tip.style.left = Math.max(6, Math.min(x + 14, innerWidth - tip.offsetWidth - 6)) + "px";
    tip.style.top = Math.max(6, Math.min(y + 14, innerHeight - tip.offsetHeight - 6)) + "px";
  }
  const hide = () => (tip.hidden = true);
  function hover(el, title, rows) {
    el.addEventListener("pointermove", (e) => show(e, title, rows()));
    el.addEventListener("pointerleave", hide);
    el.addEventListener("focus", (e) => show(e, title, rows()));
    el.addEventListener("blur", hide);
  }

  const card = (title, sub, ...kids) => h("section", { className: "card" }, h("h2", {}, title), sub ? h("p", { className: "sub" }, sub) : null, ...kids);
  // grid is a table. Its first column is text, and so are the columns that isText names.
  const grid = (head, rows, isText = () => false) => {
    const cell = (tag) => (x, i) => h(tag, { className: isText(i) ? "text" : "" }, String(x));
    return h("div", { className: "scroll" }, h("table", {}, h("tr", {}, ...head.map(cell("th"))), ...rows.map((r) => h("tr", {}, ...r.map(cell("td"))))));
  };
  const table = (head, rows) => h("details", {}, h("summary", {}, "Show as a table"), grid(head, rows));

  // ---- over time

  const unit = () => ({ "1d": "hour", "": "week" })[params.since] || "day";
  function buckets(keys) {
    if (!keys.length) return [];
    const parse = (k) => { const [d, hour = "0"] = k.split(" "), [y, m, x] = d.split("-"); return new Date(+y, m - 1, +x, +hour); };
    const u = unit(), out = [], end = u === "hour" ? new Date() : parse(keys.at(-1));
    const now = new Date();
    const at = u === "hour" ? new Date(now.getFullYear(), now.getMonth(), now.getDate(), now.getHours() - 23) : parse(keys[0]);
    for (; at <= end && out.length < 2000;) {
      out.push({ key: iso(at) + (u === "hour" ? " " + pad(at.getHours()) : ""), at: new Date(at) });
      if (u === "hour") at.setHours(at.getHours() + 1);
      else at.setDate(at.getDate() + (u === "week" ? 7 : 1));
    }
    return out;
  }
  const label = (d, long) => (unit() === "hour" ? d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })
    : (long && unit() === "week" ? "Week of " : "") + d.toLocaleDateString([], { day: "numeric", month: "short", weekday: long && unit() === "day" ? "short" : undefined, year: long ? "numeric" : undefined }));

  function overTime(groups) {
    const cells = new Map(), agents = new Set();
    for (const g of groups) {
      const v = g[metric], agent = g.keys.at(-1);
      if (!v) continue;
      agents.add(agent);
      const k = g.keys.slice(0, -1).join(" ");
      cells.set(k, { ...cells.get(k), [agent]: v });
    }
    const order = [...agents].sort((a, b) => slot(a) - slot(b) || a.localeCompare(b));
    const bs = buckets([...cells.keys()].sort());
    const chart = h("div", { className: "plot" });
    const total = (b) => Object.values(cells.get(b.key) || {}).reduce((a, v) => a + v, 0);
    const paint = () => {
      const W = chart.clientWidth, H = 220, L = 46, B = 22, T = 8;
      if (!W || !bs.length) return;
      const most = Math.max(...bs.map(total)), step = nice(most / 3), top = Math.ceil(most / step) * step;
      const y = (v) => T + (H - T - B) * (1 - v / top), slotW = (W - L) / bs.length;
      const w = Math.max(1, Math.min(24, slotW - (slotW > 5 ? 2 : 0.5)));
      const s = svg("svg", { width: W, height: H, role: "img", "aria-label": `${METRICS[metric]} over time, by agent` });
      for (let v = 0; v <= top + step / 2; v += step) {
        const text = svg("text", { x: L - 8, y: y(v) + 4, "text-anchor": "end" });
        text.textContent = amount(metric, v);
        s.append(svg("line", { x1: L, x2: W, y1: y(v), y2: y(v), class: "grid" }), text);
      }
      const every = Math.ceil(bs.length / Math.max(2, Math.floor((W - L) / 80)));
      bs.forEach((b, i) => {
        const x = L + slotW * i + (slotW - w) / 2, vals = cells.get(b.key) || {}, g = svg("g", { class: "col" });
        let sum = 0;
        const parts = order.filter((a) => vals[a]);
        parts.forEach((a, n) => {
          const y1 = y(sum), y0 = y((sum += vals[a])), gap = n ? Math.min(2, (y1 - y0) / 2) : 0, hgt = y1 - gap - y0;
          const r = n === parts.length - 1 ? Math.min(4, w / 2, hgt) : 0;
          const p = svg("path", { d: `M${x} ${y1 - gap}V${y0 + r}q0 ${-r} ${r} ${-r}H${x + w - r}q${r} 0 ${r} ${r}V${y1 - gap}z` });
          p.style.fill = colour(a);
          g.append(p);
        });
        const hit = svg("rect", { x: L + slotW * i, y: T, width: slotW, height: H - T - B, class: "hit" });
        g.append(hit);
        hover(hit, label(b.at, true), () => [...(parts.length > 1 ? [[amount(metric, total(b)), "in total"]] : []),
          ...parts.toReversed().map((a) => [amount(metric, vals[a]), agentName(a), colour(a)]), ...(parts.length ? [] : [["0", METRICS[metric].toLowerCase()]])]);
        s.append(g);
        if (i % every === 0 && L + slotW * i < W - 40) {
          const text = svg("text", { x: L + slotW * i + (every > 1 ? 0 : slotW / 2), y: H - 5, "text-anchor": every > 1 ? "start" : "middle" });
          text.textContent = label(b.at);
          s.append(text);
        }
      });
      chart.replaceChildren(s);
    };
    new ResizeObserver(paint).observe(chart);
    const legend = h("div", { className: "legend" }, ...order.map((a) => {
      const key = h("i", {});
      key.style.background = colour(a);
      return h("span", {}, key, agentName(a));
    }));
    const byUnit = { hour: "Per hour", day: "Per day", week: "Per week" }[unit()];
    return card(`${METRICS[metric]} over time`, byUnit + (order.length > 1 ? ", by agent" : order.length ? `, ${agentName(order[0])}` : ""), order.length > 1 ? legend : null,
      bs.length ? chart : h("p", { className: "note" }, "Nothing recorded here."),
      bs.length ? table(["", ...order.map(agentName)], bs.filter(total).toReversed().map((b) => [label(b.at, true), ...order.map((a) => exact(metric, cells.get(b.key)[a] || 0))])) : null);
  }
  const nice = (v) => { const p = 10 ** Math.floor(Math.log10(v || 1)); return Math.max(1, [1, 2, 2.5, 5, 10].find((m) => m * p >= v) * p); };

  // ---- ranked bars

  function bars(rows, open, field) {
    const max = Math.max(...rows.map((r) => r.value)), most = 8;
    const list = h("div", { className: "bars" });
    const line = (r) => {
      const fill = h("i", {});
      fill.style.width = (100 * r.value) / max + "%";
      const el = h(open && r.key ? "button" : "div", { className: "bar" }, h("span", {}, r.icon || null, r.name), h("em", {}, fill), h("b", {}, amount(field, r.value)));
      if (open && r.key) el.onclick = () => open(r.key);
      hover(el, typeof r.key === "string" && r.key.includes("/") ? r.key : r.name, () => r.tip || [[exact(field, r.value), ""]]);
      return el;
    };
    list.append(...rows.slice(0, most).map(line));
    if (rows.length > most) {
      const more = h("button", { className: "link" }, `Show ${Math.min(rows.length, 50) - most} more`);
      more.onclick = () => more.replaceWith(...rows.slice(most, 50).map(line));
      list.append(more);
    }
    return list;
  }
  function ranked(title, groups, field, make, open) {
    const rows = groups.filter((g) => g[field] > 0).sort((a, b) => b[field] - a[field]).map((g) => ({ value: g[field], ...make(g),
      tip: Object.entries({ ...METRICS, model_calls: "Model calls" }).filter(([k]) => g[k]).map(([k, v]) => [exact(k, g[k]), k === "cost_usd" ? "through the API" : v.toLowerCase()]) }));
    return card(title, { ...METRICS, tool_calls: "Calls" }[field], rows.length ? bars(rows, open, field) : h("p", { className: "note" }, "Nothing recorded here."));
  }

  // ---- tables of numbers that are not sums

  const seconds = (s) => (s == null ? "–" : s < 10 ? `${s.toFixed(1)} s` : s < 90 ? `${Math.round(s)} s` : s < 5400 ? `${Math.round(s / 60)} min` : `${(s / 3600).toFixed(1)} h`);
  const count = (n) => (n == null ? "–" : n.toLocaleString());
  const part = (n) => (n == null ? "–" : `${n}%`);

  // report shows columns of a table that the server makes: {column: [title, format]}.
  function report(title, sub, show, by, columns, keep = () => true) {
    const c = card(title, sub, h("p", { className: "note" }, "Loading…")), me = run, cols = Object.entries(columns);
    if (cols.length > 5) c.classList.add("wide");
    api("report", { ...params, show, by }).then((r) => {
      if (me !== run) return;
      const rows = r.rows.map((x) => Object.fromEntries(r.columns.map((k, i) => [k, x[i]]))).filter(keep).slice(0, 12);
      if (!rows.length) return c.remove();
      c.lastChild.replaceWith(grid(cols.map(([, [name]]) => name), rows.map((x) => cols.map(([k, [, f]]) => (f ? f(x[k]) : x[k] ?? "–"))), (i) => !cols[i][1][1]));
    }, (err) => c.lastChild.replaceWith(problem("Could not load this", err)));
    return c;
  }
  const reports = () => [
    report("Tools that fail", "A command counts as failed when its exit code is not 0", "tools", "tool",
      { tool: ["", toolName], finished: ["Calls", count], failed: ["Failed", count], failed_pct: ["", part], median_s: ["Median", seconds], p90_s: ["90% within", seconds] }, (x) => x.failed > 0),
    report("Turns", "How long an agent works on one prompt", "turns", "agent",
      { agent: ["", agentName], completed: ["Done", count], failed: ["Failed", count], aborted: ["Stopped", count], median_s: ["Median", seconds], p90_s: ["90% within", seconds], first_token_median_s: ["First token", seconds] }),
    report("T3 Code runs", "How they ended, and what they waited for", "runs", "agent",
      { agent: ["", agentName], completed: ["Done", count], failed: ["Failed", count], interrupted: ["Stopped", count], median_s: ["Median", seconds], queued_median_s: ["In the queue", seconds], waits_for_you: ["Questions", count], waited_median_s: ["Your answer", seconds] }),
    report("Errors", "Failed requests and turns", "errors", "agent", { agent: ["", agentName], error: ["Error"], times: ["Times", count], last: ["Last", (t) => shortDate(Date.parse(t))] }),
    report("Context", "The fullest it got, and compactions", "context", "agent",
      { agent: ["", agentName], most_tokens: ["Most tokens", short], compactions: ["Compactions", count], avg_tokens_before: ["Before", (n) => (n ? short(n) : "–")], avg_tokens_after: ["After", (n) => (n ? short(n) : "–")] }),
    report("Limits", "The most that was used of each, by month", "limits", "month", { month: [""], limit: ["Limit"], window: ["Window"], highest_used_pct: ["Highest", part] }, (x) => x.highest_used_pct > 0),
  ];

  // ---- when

  function hours(groups) {
    const at = {};
    let max = 0;
    for (const g of groups) max = Math.max(max, (at[g.keys.join(":")] = g.prompts));
    const grid = h("div", { className: "heat" }, h("span", {}));
    for (let x = 0; x < 24; x++) grid.append(h("span", { className: "hour" }, x % 6 ? "" : `${pad(x)}:00`));
    DAYS.forEach((d, i) => {
      grid.append(h("span", {}, d));
      for (let x = 0; x < 24; x++) {
        const n = at[`${i + 1}:${pad(x)}`] || 0, c = h("i", {});
        if (n) c.style.background = `color-mix(in oklab, var(--s1) ${Math.round(18 + (82 * n) / max)}%, var(--bg))`;
        hover(c, `${d}, ${pad(x)}:00 to ${pad((x + 1) % 24)}:00`, () => [[n.toLocaleString(), n === 1 ? "prompt" : "prompts"]]);
        grid.append(c);
      }
    });
    return card("When you work", "Prompts by weekday and hour, in this computer's time zone", max ? grid : h("p", { className: "note" }, "Nothing recorded here."),
      max ? table(["", ...DAYS], Array.from({ length: 24 }, (_, x) => [`${pad(x)}:00`, ...DAYS.map((_, i) => at[`${i + 1}:${pad(x)}`] || 0)])) : null);
  }

  // ---- the user's own charts

  function own(title, i) {
    const c = card(title, "", h("p", { className: "note" }, "Loading…"));
    api("chart", { i }).then((r) => {
      const rows = r.rows.map(([name, value]) => ({ name: String(name ?? ""), value: Number(value) || 0 }));
      c.lastChild.replaceWith(rows.length ? bars(rows) : h("p", { className: "note" }, "The query returned nothing."));
    }, (err) => c.lastChild.replaceWith(problem("This chart did not work", err)));
    return c;
  }

  // The sessions with the most of the chosen measure.
  function longest(top) {
    const field = top[metric] ? metric : "output_tokens", { sessions, groups } = top[field];
    const rows = sessions.map((s, i) => ({ key: s, name: titleOf(s), icon: agentIcon(s.agent), value: groups[i][field],
      tip: [[money(groups[i].cost_usd), "through the API"], [groups[i].output_tokens.toLocaleString(), "output tokens"], [groups[i].prompts.toLocaleString(), "prompts"], [groups[i].tool_calls.toLocaleString(), "tool calls"],
        ["", [s.cwd && base(s.cwd), s.machine, shortDate(s.started)].filter(Boolean).join(" · ")]] }));
    const c = card("Largest sessions", `${METRICS[field]}. Click one to read it.`, rows.length ? bars(rows, open, field) : h("p", { className: "note" }, "Nothing recorded here."));
    c.classList.add("wide");
    return c;
  }

  // change compares a number with the same number in the period before.
  function change(now, was) {
    if (!before || !was) return null;
    const p = Math.round((100 * (now - was)) / was);
    return h("small", { title: `${Math.round(was).toLocaleString()} in the ${before.name} before` }, p ? `${p > 0 ? "↑" : "↓"} ${p > 999 ? "10× or more" : Math.abs(p) + "%"}` : "no change");
  }

  // tiles are the totals, with their change since the period before once that is known.
  function tiles() {
    const all = data.groups[0][0] || {}, was = before?.all || {};
    const input = (all.input_tokens || 0) + (all.cached_input_tokens || 0);
    const tile = (name, value, title, k, note) => h("div", { className: "tile", title: title || "" }, h("span", {}, name), h("b", {}, value), k ? change(all[k] || 0, was[k]) : null, note ? h("small", {}, note) : null);
    return h("div", { className: "tiles" },
        tile("Sessions", short(all.sessions || 0), "Sessions you started. The ones that agents start count in the numbers below, but not here.", "sessions"),
        tile("Prompts", short(all.prompts || 0), "Messages you sent", "prompts"),
        tile("Tool calls", short(all.tool_calls || 0), "", "tool_calls"),
        tile("Output tokens", short(all.output_tokens || 0), "Each model call counts once. Cursor and some other agents do not record tokens.", "output_tokens", input ? `${short(input + all.output_tokens)} with input` : ""),
        tile("API cost", all.cost_usd ? money(all.cost_usd) : "–", `What this would cost through the API, at the prices of each day. A subscription costs something else.${all.unpriced_tokens ? ` ${short(all.unpriced_tokens)} tokens are of models without a known price.` : ""}`, "cost_usd"),
        tile("Input from cache", input ? `${Math.round((100 * all.cached_input_tokens) / input)}%` : "–", `${input.toLocaleString()} input tokens in total. Without caches, the API would cost this much more.`, "", all.cache_saved_usd > 0 ? `saves ${money(all.cache_saved_usd)}` : ""),
        parseInt(params.since) ? h("p", { className: "than" }, before ? `Arrows compare with the ${before.name} before.` : "") : null);
  }

  function draw() {
    if (!data) return;
    hide();
    const [, time, agents, models, projects, tools, when, machines, , efforts, pulls] = data.groups;
    body.replaceChildren(...[
      tiles(),
      overTime(time),
      h("div", { className: "pair" },
        ranked("Agents", agents, metric, (g) => ({ key: g.keys[0], name: agentName(g.keys[0]), icon: agentIcon(g.keys[0]) }), setAgent),
        ranked("Models", models, metric === "cost_usd" ? metric : "output_tokens", (g) => ({ name: g.keys[0].replace(/^claude-/, "") })),
        ranked("Projects", projects, metric, (g) => ({ key: g.keys[0], name: g.keys[0] ? base(g.keys[0]) : "No folder" }), setProject),
        ranked("Tools", tools, "tool_calls", (g) => ({ name: toolName(g.keys[0]) })),
        ranked("Reasoning effort", efforts, "cost_usd", (g) => ({ name: g.keys[0] || "Not recorded" })),
        ranked("Pull requests", pulls.filter((g) => g.keys[0]), "cost_usd", (g) => ({ name: g.keys[0].replace(/^.*\/([^/]+)\/pull\/(\d+)$/, "#$2 $1") })),
        longest(data.top),
        ...reports(),
        hours(when),
        machines.length > 1 ? ranked("Machines", machines, metric, (g) => ({ name: g.keys[0] })) : null,
        ...(data.charts || []).map(own))].filter(Boolean));
  }

  return {
    onBack: (fn) => (back.onclick = fn),
    hide,
    async load(p, charts) {
      params = p;
      const me = ++run;
      const u = unit(), q = new URLSearchParams(p);
      for (const by of ["", (u === "hour" ? "day,hour" : u) + ",agent", "agent", "model", "project", "tool", "weekday,hour", "machine", "session", "effort", "pr"]) q.append("by", by);
      body.classList.add("waiting");
      span.textContent = [p.agent && agentName(p.agent), p.machine, p.project && base(p.project),
        { "": "All time", "1d": "Last 24 hours" }[p.since] || `Last ${parseInt(p.since)} days`].filter(Boolean).join(" · ");
      try {
        const n = parseInt(p.since), days = n === 1 ? "24 hours" : `${n} days`;
        const d = await api("metrics", q);
        if (me !== run) return;
        data = { ...d, charts };
        before = null;
        draw();
        if (!n) return;
        body.classList.remove("waiting");
        const old = await api("metrics", { ...p, since: `${2 * n}d`, until: `${n}d`, by: "" }).catch(() => null);
        if (me !== run || !old) return;
        before = { name: days, all: old.groups[0][0] };
        body.querySelector(".tiles").replaceWith(tiles());
      } catch (err) {
        if (me === run) { data = null; body.replaceChildren(problem("Could not load Insights", err, () => this.load(p, charts))); }
      } finally {
        if (me === run) body.classList.remove("waiting");
      }
    },
  };
}
