import { agentIcon, agentName } from "./icons.js";
import { api, base, h, icon, problem, shortDate, titleOf, toolName } from "./util.js";

// Each agent keeps its colour whatever the filters show. The order is that of the palette,
// whose neighbours stay apart for colour-blind readers too.
const SLOTS = ["claude", "codex", "cursor", "pi", "droid", "copilot", "opencode", "zcode"];
const colour = (agent) => `var(--s${SLOTS.indexOf(agent) + 1})`; // --s0 is for all others
const slot = (agent) => (SLOTS.indexOf(agent) + 1) || 9;

const METRICS = { output_tokens: "Output tokens", prompts: "Prompts", sessions: "Sessions", tool_calls: "Tool calls" };
const DAYS = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"];
const NS = "http://www.w3.org/2000/svg";

const pad = (n) => String(n).padStart(2, "0");
const iso = (d) => `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
const short = (n) => (n < 1e4 ? Math.round(n).toLocaleString() : new Intl.NumberFormat([], { notation: "compact", maximumFractionDigits: 1 }).format(n));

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
  const table = (head, rows) => h("details", {}, h("summary", {}, "Show as a table"), h("div", { className: "scroll" },
    h("table", {}, h("tr", {}, ...head.map((x) => h("th", {}, x))), ...rows.map((r) => h("tr", {}, ...r.map((x) => h("td", {}, String(x))))))));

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
        text.textContent = short(v);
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
        hover(hit, label(b.at, true), () => [...(parts.length > 1 ? [[short(total(b)), "in total"]] : []),
          ...parts.toReversed().map((a) => [short(vals[a]), agentName(a), colour(a)]), ...(parts.length ? [] : [["0", METRICS[metric].toLowerCase()]])]);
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
      bs.length ? table(["", ...order.map(agentName)], bs.filter(total).toReversed().map((b) => [label(b.at, true), ...order.map((a) => (cells.get(b.key)[a] || 0).toLocaleString())])) : null);
  }
  const nice = (v) => { const p = 10 ** Math.floor(Math.log10(v || 1)); return Math.max(1, [1, 2, 2.5, 5, 10].find((m) => m * p >= v) * p); };

  // ---- ranked bars

  function bars(rows, open) {
    const max = Math.max(...rows.map((r) => r.value)), most = 8;
    const list = h("div", { className: "bars" });
    const line = (r) => {
      const fill = h("i", {});
      fill.style.width = (100 * r.value) / max + "%";
      const el = h(open && r.key ? "button" : "div", { className: "bar" }, h("span", {}, r.icon || null, r.name), h("em", {}, fill), h("b", {}, short(r.value)));
      if (open && r.key) el.onclick = () => open(r.key);
      hover(el, typeof r.key === "string" && r.key.includes("/") ? r.key : r.name, () => r.tip || [[r.value.toLocaleString(), ""]]);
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
      tip: Object.entries({ ...METRICS, model_calls: "Model calls" }).filter(([k]) => g[k]).map(([k, v]) => [g[k].toLocaleString(), v.toLowerCase()]) }));
    return card(title, { ...METRICS, tool_calls: "Calls" }[field], rows.length ? bars(rows, open) : h("p", { className: "note" }, "Nothing recorded here."));
  }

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
      tip: [[groups[i].output_tokens.toLocaleString(), "output tokens"], [groups[i].prompts.toLocaleString(), "prompts"], [groups[i].tool_calls.toLocaleString(), "tool calls"],
        ["", [s.cwd && base(s.cwd), s.machine, shortDate(s.started)].filter(Boolean).join(" · ")]] }));
    const c = card("Largest sessions", `${METRICS[field]}. Click one to read it.`, rows.length ? bars(rows, open) : h("p", { className: "note" }, "Nothing recorded here."));
    c.classList.add("wide");
    return c;
  }

  // change compares a number with the same number in the period before.
  function change(now, was) {
    if (!before || !was) return null;
    const p = Math.round((100 * (now - was)) / was);
    return h("small", { title: `${was.toLocaleString()} in the ${before.name} before` }, p ? `${p > 0 ? "↑" : "↓"} ${p > 999 ? "10× or more" : Math.abs(p) + "%"}` : "no change");
  }

  // tiles are the totals, with their change since the period before once that is known.
  function tiles() {
    const all = data.groups[0][0] || {}, was = before?.all || {};
    const input = (all.input_tokens || 0) + (all.cached_input_tokens || 0);
    const tile = (name, value, title, k) => h("div", { className: "tile", title: title || "" }, h("span", {}, name), h("b", {}, value), k ? change(all[k] || 0, was[k]) : null);
    return h("div", { className: "tiles" },
        tile("Sessions", short(all.sessions || 0), "Sessions you started. The ones that agents start count in the numbers below, but not here.", "sessions"),
        tile("Prompts", short(all.prompts || 0), "Messages you sent", "prompts"),
        tile("Tool calls", short(all.tool_calls || 0), "", "tool_calls"),
        tile("Output tokens", short(all.output_tokens || 0), "Each model call counts once. Cursor and some other agents do not record tokens.", "output_tokens"),
        tile("Input from cache", input ? `${Math.round((100 * all.cached_input_tokens) / input)}%` : "–", `${input.toLocaleString()} input tokens in total`),
        parseInt(params.since) ? h("p", { className: "than" }, before ? `Arrows compare with the ${before.name} before.` : "") : null);
  }

  function draw() {
    if (!data) return;
    hide();
    const [, time, agents, models, projects, tools, when, machines] = data.groups;
    body.replaceChildren(...[
      tiles(),
      overTime(time),
      h("div", { className: "pair" },
        ranked("Agents", agents, metric, (g) => ({ key: g.keys[0], name: agentName(g.keys[0]), icon: agentIcon(g.keys[0]) }), setAgent),
        ranked("Models", models, "output_tokens", (g) => ({ name: g.keys[0].replace(/^claude-/, "") })),
        ranked("Projects", projects, metric, (g) => ({ key: g.keys[0], name: g.keys[0] ? base(g.keys[0]) : "No folder" }), setProject),
        ranked("Tools", tools, "tool_calls", (g) => ({ name: toolName(g.keys[0]) })),
        longest(data.top),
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
      for (const by of ["", (u === "hour" ? "day,hour" : u) + ",agent", "agent", "model", "project", "tool", "weekday,hour", "machine", "session"]) q.append("by", by);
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
