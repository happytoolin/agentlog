// Make the share images in docs/cards/ from the pictures that scripts/screenshots.mjs made.
// Usage: PLAYWRIGHT=<path of playwright-core> [CHROME=<browser>] node scripts/cards.mjs
//
// og-light.png and og-dark.png are 1280x640, the size of GitHub's social preview (Settings >
// General). The others are 1600x900, for posts and release notes.
import { mkdirSync, readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { join } from "node:path";

const root = join(import.meta.dirname, "..");
const { chromium } = createRequire(import.meta.url)(process.env.PLAYWRIGHT || "playwright-core");
const data = (f, type) => `data:${type};base64,${readFileSync(join(root, f)).toString("base64")}`;
const shot = (name) => `<img src="${data(`docs/${name}.png`, "image/png")}">`;
const agents = ["claude", "codex", "cursor", "pi", "droid", "copilot", "opencode", "zcode"];

const terminal = `<div class="term"><p><i>&gt;</i> Read https://raw.githubusercontent.com/<wbr>happytoolin/agentlog/main/INSTALL.md and set up agentlog on this machine with me.</p>
  <p class="dim">or by hand</p>
  <p><i>$</i> brew install happytoolin/happytap/agentlog<br><i>$</i> agentlog guide</p></div>`;

const cards = [
  { name: "og-light", og: true, title: "Your agents forget.<br><mark>agentlog doesn’t.</mark>", text: "A permanent archive of every coding agent session, and lossless context for your agents.", window: shot("ui-light") },
  { name: "og-dark", og: true, dark: true, title: "Your agents forget.<br><mark>agentlog doesn’t.</mark>", text: "A permanent archive of every coding agent session, and lossless context for your agents.", window: shot("ui-dark") },
  { name: "context", dark: true, title: "Compacted,<br><mark>not forgotten.</mark>", text: "Your agent can look up its earlier messages word for word, even after its context was cut down.", window: shot("compaction"), middle: true },
  { name: "search", title: "Find what<br><mark>any agent did.</mark>", text: "One search over every session, from every agent and every machine. For you, and for your agents over MCP.", window: shot("search"), middle: true },
  { name: "insights", title: "See where<br><mark>the tokens go.</mark>", text: "Sessions, tokens and tool calls by agent, model and project. Add charts of your own with SQL.", window: `<div class="main">${shot("insights-light")}</div>` },
  { name: "install", dark: true, title: "Your agent<br><mark>sets it up.</mark>", text: "Paste one line. It finds your agents, asks what you want, and starts the backup.", window: terminal, middle: true },
];

const page = (c) => `<!doctype html><style>
  * { box-sizing: border-box; margin: 0; }
  body { --ink: #171916; --bg: #f3f2ec; --dim: #55574f; --bar: #fff; --edge: #17191622; --mark: #ffdf6b; --on: #171916;
    width: ${c.og ? 1280 : 1600}px; height: ${c.og ? 640 : 900}px; position: relative; overflow: hidden; background: var(--bg); color: var(--ink);
    font-family: system-ui, sans-serif; -webkit-font-smoothing: antialiased; }
  body.dark { --ink: #f5f4ee; --bg: #171916; --dim: #b0b2a8; --bar: #232522; --edge: #ffffff24; }
  .copy { position: absolute; left: ${c.og ? 64 : 88}px; top: ${c.og ? 60 : 88}px; bottom: ${c.og ? 60 : 88}px; width: ${c.og ? 468 : 540}px; display: flex; flex-direction: column; }
  .brand { display: flex; align-items: center; gap: 12px; font-size: ${c.og ? 28 : 32}px; font-weight: 650; letter-spacing: -.02em; }
  .brand img { width: ${c.og ? 36 : 42}px; }
  .dark .mono { filter: invert(1); }
  h1 { margin: auto 0 0; font-size: ${c.og ? 50 : 70}px; line-height: 1.22; letter-spacing: -.035em; font-weight: 700; text-wrap: balance; }
  mark { background: var(--mark); color: var(--on); padding: 0 .12em .03em; margin-left: -.12em; white-space: nowrap; }
  .text { margin: ${c.og ? "22px 0 auto" : "30px 0 auto"}; font-size: ${c.og ? 23 : 28}px; line-height: 1.4; color: var(--dim); text-wrap: pretty; }
  .agents { display: flex; gap: 20px; align-items: center; }
  .agents img { height: ${c.og ? 26 : 30}px; width: ${c.og ? 26 : 30}px; object-fit: contain; }
  .window { position: absolute; left: ${c.og ? 580 : 700}px; top: ${c.middle ? "50%; translate: 0 -50%" : c.og ? "60px" : "88px"}; width: ${c.og ? 1000 : 1240}px; border-radius: 14px; overflow: hidden; background: var(--bar);
    box-shadow: 0 0 0 1px var(--edge), 0 30px 80px #0000002e; }
  .bar { height: 38px; display: flex; align-items: center; gap: 8px; padding: 0 16px; border-bottom: 1px solid var(--edge); }
  .bar b { width: 12px; height: 12px; border-radius: 50%; background: var(--ink); opacity: .2; }
  .window img { display: block; width: 100%; }
  .main { width: 900px; overflow: hidden; } .main img { width: 1271px; margin-left: -371px; } /* without the session list */
  .term { width: 830px; padding: 52px 48px 60px; font: 27px/1.6 ui-monospace, "SF Mono", Menlo, monospace; }
  .term p + p { margin-top: 36px; } .term i { font-style: normal; color: var(--mark); } .term .dim { color: var(--dim); font-family: system-ui, sans-serif; }
</style><body class="${c.dark ? "dark" : ""}">
<div class="copy"><div class="brand"><img class="mono" src="${data("logo.svg", "image/svg+xml")}">agentlog</div>
  <h1>${c.title}</h1><p class="text">${c.text}</p>
  <div class="agents">${agents.map((a) => `<img src="${data(`docs/logos/${a}.svg`, "image/svg+xml")}">`).join("")}</div></div>
<div class="window"><div class="bar"><b></b><b></b><b></b></div>${c.window}</div>`;

const out = join(root, "docs/cards");
mkdirSync(out, { recursive: true });
const browser = await chromium.launch({ executablePath: process.env.CHROME });
try {
  await Promise.all(cards.map(async (c) => {
    // A picture of twice the size keeps small text sharp, but GitHub takes at most 1 MB.
    const p = await browser.newPage({ viewport: c.og ? { width: 1280, height: 640 } : { width: 1600, height: 900 }, deviceScaleFactor: c.og ? 2 : 1.5, colorScheme: c.dark ? "dark" : "light" });
    await p.setContent(page(c), { waitUntil: "load" });
    await p.screenshot({ path: join(out, c.name + ".png") });
  }));
} finally {
  await browser.close();
}
