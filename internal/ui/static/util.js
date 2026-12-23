export const $ = (id) => document.getElementById(id);

// h builds an element. Transcript text only ever becomes text nodes, never HTML.
export function h(tag, props = {}, ...kids) {
  const { data, ...rest } = props;
  const e = Object.assign(document.createElement(tag), rest);
  if (data) Object.assign(e.dataset, data);
  e.append(...kids.flat().filter((k) => k != null && k !== "" && k !== false));
  return e;
}

// api calls the local server. Its errors are written for the user; one with offline set
// means that nothing answered, and also sends an "offline" event to the window.
export async function api(path, params, body, signal) {
  const url = "/api/" + path + (params ? "?" + new URLSearchParams(params) : "");
  let res, text;
  try {
    res = await fetch(url, body ? {
      method: "POST", headers: { "Content-Type": "application/json", "X-Agentlog": "1" }, body: JSON.stringify(body),
    } : { signal });
    text = await res.text();
  } catch (err) {
    if (err.name === "AbortError") throw err;
    dispatchEvent(new Event("agentlog-offline"));
    throw Object.assign(new Error("agentlog is not running."), { offline: true });
  }
  let data;
  try { data = JSON.parse(text); } catch { /* not from the API */ }
  if (!res.ok) throw Object.assign(new Error(sentence(data?.error || `The server answered ${res.status}.`)), { status: res.status });
  if (!data) throw new Error("The server sent an answer that this page can't read. Reload the page.");
  return data;
}
const sentence = (s) => { s = s.trim(); return s && s[0].toUpperCase() + s.slice(1) + (/[.!?]$/.test(s) ? "" : "."); };

// problem says what failed, with a button to try it again.
export function problem(what, err, retry) {
  return h("div", { className: "problem", role: "alert" }, h("b", {}, what), h("p", {}, err.message), retry ? h("button", { onclick: retry }, "Try again") : null);
}

// copy puts text on the clipboard and says if that worked. Some browsers refuse the
// clipboard API, so it falls back to a hidden field.
export async function copy(text) {
  try { await navigator.clipboard.writeText(text); return true; } catch { /* below */ }
  const t = h("textarea", { value: text, className: "offscreen" });
  document.body.append(t);
  t.select();
  try { return document.execCommand("copy"); } catch { return false; } finally { t.remove(); }
}

// ---- text

export const base = (p) => p.replace(/[\\/]+$/, "").split(/[\\/]/).pop() || p;
export const plural = (n, w) => `${n.toLocaleString()} ${w}${n === 1 ? "" : "s"}`;
export const clock = (ms) => new Date(ms).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
export const shortDate = (ms) => (ms ? new Date(ms).toLocaleDateString([], { day: "numeric", month: "short" }) : "");
export function dayName(ms) {
  if (!ms) return "No date";
  const d = new Date(ms), now = new Date();
  const days = Math.round((new Date(now).setHours(0, 0, 0, 0) - new Date(d).setHours(0, 0, 0, 0)) / 864e5);
  if (days === 0) return "Today";
  if (days === 1) return "Yesterday";
  const year = d.getFullYear() === now.getFullYear() ? undefined : "numeric";
  return d.toLocaleDateString([], { weekday: days < 7 ? "long" : undefined, day: "numeric", month: "long", year });
}
export const shortModel = (m) => (m || "").replace(/^claude-/, "").replace(/-20\d{6}$/, "").split("/").pop();
export const tokens = (n) => (n < 1000 ? `${n}` : n < 999500 ? `${Math.round(n / 1000)}k` : `${(n / 1e6).toFixed(1)}M`);
const sessionTitle = (s) => s.title || s.prompt || "Untitled session";
// Codex checks risky commands in sessions of their own, which all start with the same text.
export const isCheck = (s) => s.agent === "codex" && sessionTitle(s).startsWith("The following is the Codex agent history");
export const titleOf = (s) => (isCheck(s) ? "Approval check" : sessionTitle(s));
export const keyOf = (s) => `${s.agent}|${s.machine}|${s.session}`;
export const toolName = (n) => n.replace(/^mcp__/, "").replaceAll("__", " · ");

// ---- icons of the page itself, drawn with lines on a 16 px grid

const ICONS = {
  chart: "M2.5 13.5h11M4 11V8M7 11V4.5M10 11V7M13 11V2.5",
  outline: "M2.5 4h1M6 4h7.5M2.5 8h1M6 8h7.5M2.5 12h1M6 12h7.5",
  find: "M7 12A5 5 0 1 0 7 2a5 5 0 0 0 0 10zM10.7 10.7 14 14",
  tools: "M2.5 4.5 5.5 8l-3 3.5M8 12h5.5",
  ai: "M6.5 3.5 7.8 7.2 11.5 8.5 7.8 9.8 6.5 13.5 5.2 9.8 1.5 8.5 5.2 7.2zM12 1.8l.7 1.9 1.8.6-1.8.7-.7 1.8-.7-1.8-1.8-.7 1.8-.6z",
  copy: "M5.5 5.5v-3h8v8h-3M2.5 5.5h8v8h-8z",
  trash: "M2.5 4h11M6 4V2.5h4V4M4 4l.7 9.5h6.6L12 4M6.7 7v3.8M9.3 7v3.8",
  back: "M9.5 3 4.5 8l5 5",
  up: "M3.5 10 8 5.5l4.5 4.5",
  down: "M3.5 6 8 10.5 12.5 6",
  close: "M3.5 3.5l9 9M12.5 3.5l-9 9",
  check: "M3 8.5 6.5 12 13 4.5",
  auto: "M8 2a6 6 0 1 0 0 12zM8 2a6 6 0 0 1 0 12",
  light: "M8 5a3 3 0 1 0 0 6 3 3 0 0 0 0-6zM8 1.5v1M8 13.5v1M1.5 8h1M13.5 8h1M3.4 3.4l.7.7M11.9 11.9l.7.7M3.4 12.6l.7-.7M11.9 4.1l.7-.7",
  dark: "M13.5 9.5A5.8 5.8 0 0 1 6.5 2.5a5.8 5.8 0 1 0 7 7z",
};
export function icon(name) {
  const NS = "http://www.w3.org/2000/svg", s = document.createElementNS(NS, "svg"), p = document.createElementNS(NS, "path");
  s.setAttribute("viewBox", "0 0 16 16");
  s.setAttribute("class", "icon");
  s.setAttribute("aria-hidden", "true");
  p.setAttribute("d", ICONS[name]);
  s.append(p);
  return s;
}

// store keeps small choices of the page, such as the theme, in the browser.
export const store = {
  get: (k) => { try { return localStorage.getItem("agentlog." + k); } catch { return null; } },
  set: (k, v) => { try { localStorage.setItem("agentlog." + k, v); } catch { /* private window */ } },
};
