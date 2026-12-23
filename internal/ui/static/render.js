import { copy, h, icon } from "./util.js";

// ---- code

const COMMENT = { slash: String.raw`\/\/[^\n]*|\/\*[\s\S]*?\*\/`, hash: String.raw`(?<![\w$"'{])#[^\n]*`, dash: String.raw`--[^\n]*`, angle: String.raw`<!--[\s\S]*?-->` };
const FAMILY = {};
for (const [family, names] of Object.entries({
  slash: "js jsx ts tsx mjs cjs javascript typescript go rust rs java kt kotlin swift c h cpp cc hpp cs csharp php scala dart zig json jsonc json5 css scss less proto graphql astro vue svelte",
  hash: "py python sh bash zsh shell console fish rb ruby yaml yml toml ini conf env dockerfile makefile mk nix pl r elixir ex tf hcl nu",
  dash: "sql lua hs", angle: "html xml svg",
})) for (const n of names.split(" ")) FAMILY[n] = family;
const WORDS = new Set(("abstract and as async await begin bool boolean break case catch chan class const continue def default defer del do done else elif end enum export extends false " +
  "fi final finally fn for from func function go goto if impl implements import in interface is lambda let loop match mod module mut new nil none not null number of or package pass private " +
  "protected pub public raise range readonly return select self static string struct super switch then this throw true try type typeof undefined union unsafe use using var void when where while with yield " +
  "None True False echo exit local set unset source cd").split(" "));
const SQL = new Set(("select from where and or not in as on join left right inner outer full group by order limit offset having insert into values update set delete create table index view drop alter add " +
  "primary key references unique null is distinct union all case when then else end with desc asc between like exists cast count sum min max").split(" "));
const patterns = {};

// code splits source text into coloured pieces.
export function code(text, lang) {
  lang = (lang || "").toLowerCase();
  if (lang === "diff" || lang === "patch") return patch(text);
  const family = FAMILY[lang];
  if (!family || text.length > 60000) return [text];
  const re = (patterns[family] ??= new RegExp(`(${COMMENT[family]})|("(?:\\\\.|[^"\\\\\\n])*"|'(?:\\\\.|[^'\\\\\\n])*'${family === "slash" ? "|`(?:\\\\.|[^`\\\\])*`" : ""})|\\b(\\d[\\w.]*)\\b|([A-Za-z_$][\\w$]*)`, "g"));
  const out = [];
  let at = 0;
  const put = (m, cls) => {
    if (m.index > at) out.push(text.slice(at, m.index));
    out.push(h("span", { className: cls }, m[0]));
    at = m.index + m[0].length;
  };
  for (const m of text.matchAll(re)) {
    if (m[1]) put(m, "c-note");
    else if (m[2]) put(m, /^\s*:/.test(text.slice(m.index + m[0].length, m.index + m[0].length + 4)) ? "c-key" : "c-text");
    else if (m[3]) put(m, "c-num");
    else if (lang === "sql" ? SQL.has(m[4].toLowerCase()) : WORDS.has(m[4])) put(m, "c-word");
  }
  if (at < text.length) out.push(text.slice(at));
  return out;
}

export const langOf = (path) => (/(^|[\\/])(Dockerfile|Makefile)$/i.exec(path || "")?.[2] || (path || "").match(/\.(\w+)$/)?.[1] || "").toLowerCase();

// block is a box of code with a button to copy it.
export function block(kids, text, cls = "") {
  const b = h("button", { className: "copy", title: "Copy", ariaLabel: "Copy" }, icon("copy"));
  b.onclick = async () => {
    const ok = await copy(text);
    b.replaceChildren(icon(ok ? "check" : "close"));
    if (!ok) b.title = "Your browser did not allow copying";
    setTimeout(() => b.replaceChildren(icon("copy")), 1200);
  };
  return h("div", { className: "code " + cls }, h("pre", {}, h("code", {}, kids)), b);
}

// ---- changes

const line = (sign, text) => h("span", { className: { "+": "d-add", "-": "d-del", "@": "d-at" }[sign] || "d-same" }, sign === "@" ? text : sign + text, "\n");

// patch colours the lines of a unified diff, or of the patch format of Codex.
export function patch(text) {
  return text.replace(/\n$/, "").split("\n").map((l) =>
    /^(@@|\*\*\*|diff |index |---|\+\+\+)/.test(l) ? line("@", l) : l[0] === "+" || l[0] === "-" ? line(l[0], l.slice(1)) : h("span", { className: "d-same" }, l, "\n"));
}

// diff compares two texts by line.
export function diff(before, after) {
  const a = before === "" ? [] : before.split("\n"), b = after === "" ? [] : after.split("\n");
  let from = 0, ea = a.length, eb = b.length;
  while (from < ea && from < eb && a[from] === b[from]) from++;
  while (ea > from && eb > from && a[ea - 1] === b[eb - 1]) { ea--; eb--; }
  const out = a.slice(0, from).map((l) => line(" ", l)), n = ea - from, m = eb - from;
  if (n * m > 2e6) { // too large to compare: everything old, then everything new
    out.push(...a.slice(from, ea).map((l) => line("-", l)), ...b.slice(from, eb).map((l) => line("+", l)));
  } else {
    // same[i][j] is the length of the longest common part of the rests from i and j.
    const w = m + 1, same = new Uint32Array((n + 1) * w);
    for (let i = n - 1; i >= 0; i--) for (let j = m - 1; j >= 0; j--)
      same[i * w + j] = a[from + i] === b[from + j] ? same[(i + 1) * w + j + 1] + 1 : Math.max(same[(i + 1) * w + j], same[i * w + j + 1]);
    for (let i = 0, j = 0; i < n || j < m;) {
      if (i < n && j < m && a[from + i] === b[from + j]) { out.push(line(" ", a[from + i++])); j++; }
      else if (i < n && (j === m || same[(i + 1) * w + j] >= same[i * w + j + 1])) out.push(line("-", a[from + i++]));
      else out.push(line("+", b[from + j++]));
    }
  }
  out.push(...a.slice(ea).map((l) => line(" ", l)));
  return out;
}

// ---- text

// inline handles `code`, **bold** and links. A link shows its address on hover.
function inline(text) {
  return text.split(/(`[^`\n]+`|\*\*[^*\n]+\*\*|\[[^\]\n]+\]\(https?:\/\/[^\s)]+\)|https?:\/\/[^\s<>()"'`\]]*[^\s<>()"'`\].,;:!?])/).map((p, i) => {
    if (i % 2 === 0) return p;
    if (p[0] === "`") return h("code", {}, p.slice(1, -1));
    if (p[0] === "*") return h("strong", {}, p.slice(2, -2));
    const [, name, url] = p[0] === "[" ? p.match(/^\[(.+)\]\((.+)\)$/) : [0, p, p];
    return h("a", { href: url, target: "_blank", rel: "noopener noreferrer", title: url }, name);
  });
}

// markdown renders the common subset: fences, headings, lists, quotes, tables, paragraphs.
export function markdown(text) {
  const lines = text.split("\n"), out = [];
  let i = 0;
  const take = (re) => { const a = []; while (i < lines.length && re.test(lines[i])) a.push(lines[i++]); return a; };
  const LIST = /^\s*([-*+]|\d+[.)])\s+/, QUOTE = /^\s*>/, HEAD = /^#{1,6}\s+/, FENCE = /^\s*(```+|~~~+)\s*([\w+#-]*)/, TABLE = /^\s*\|.*\|\s*$/, RULE = /^\s*([-*_])(\s*\1){2,}\s*$/;
  const special = (l) => LIST.test(l) || QUOTE.test(l) || HEAD.test(l) || FENCE.test(l) || TABLE.test(l) || RULE.test(l);
  while (i < lines.length) {
    const l = lines[i];
    if (!l.trim()) { i++; continue; }
    const fence = l.match(FENCE);
    if (fence) {
      const body = [];
      for (i++; i < lines.length && !lines[i].trim().startsWith(fence[1]); i++) body.push(lines[i]);
      i++;
      const source = body.join("\n");
      out.push(block(code(source, fence[2]), source));
    } else if (RULE.test(l)) {
      out.push(h("hr"));
      i++;
    } else if (HEAD.test(l)) {
      out.push(h(l.startsWith("# ") || l.startsWith("## ") ? "h2" : "h3", {}, inline(l.replace(HEAD, ""))));
      i++;
    } else if (QUOTE.test(l)) {
      out.push(h("blockquote", {}, h("p", {}, inline(take(QUOTE).map((x) => x.replace(/^\s*>\s?/, "")).join("\n")))));
    } else if (TABLE.test(l)) {
      const rows = take(TABLE).filter((x) => !/^[\s|:-]+$/.test(x))
        .map((x) => x.trim().slice(1, -1).split(/(?<!\\)\|/).map((c) => c.trim().replaceAll("\\|", "|")));
      out.push(h("table", {}, rows.map((r, n) => h("tr", {}, r.map((c) => h(n ? "td" : "th", {}, inline(c)))))));
    } else if (LIST.test(l)) {
      const first = l.match(/^\s*(\d+)/), list = h(first ? "ol" : "ul", first ? { start: +first[1] } : {});
      while (i < lines.length && (LIST.test(lines[i]) || (/^\s+\S/.test(lines[i]) && !FENCE.test(lines[i])))) {
        const depth = lines[i].match(/^\s*/)[0].length, item = [lines[i++].replace(LIST, "")];
        while (i < lines.length && /^\s+\S/.test(lines[i]) && !special(lines[i])) item.push(lines[i++].trim());
        const li = h("li", {}, inline(item.join(" ")));
        if (depth > 1) li.style.marginLeft = Math.min(depth, 12) * 6 + "px";
        list.append(li);
      }
      out.push(list);
    } else {
      const para = [lines[i++]];
      while (i < lines.length && lines[i].trim() && !special(lines[i])) para.push(lines[i++]);
      out.push(h("p", {}, inline(para.join("\n"))));
    }
  }
  return out;
}

// ---- marks

// mark colours every match of re under root, without changing the elements.
export function mark(root, re) {
  if (!globalThis.Highlight) return;
  const found = new Highlight();
  if (re) {
    const walk = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
    for (let n; (n = walk.nextNode()) && found.size < 5000;) {
      for (const m of n.data.matchAll(re)) {
        if (!m[0]) continue;
        const r = new Range();
        r.setStart(n, m.index);
        r.setEnd(n, m.index + m[0].length);
        found.add(r);
      }
    }
  }
  CSS.highlights.set("found", found);
}
const escape = (w) => w.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
export const exactly = (text) => (text.trim() ? new RegExp(escape(text), "gi") : null);
export function anyOf(query) { // the words of a search
  const words = (query.match(/"[^"]+"|\S+/g) || []).map((w) => w.replace(/^"|"$|\*$/g, "")).filter((w) => w.length > 1);
  return words.length ? new RegExp(words.map(escape).join("|"), "gi") : null;
}
