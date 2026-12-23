// Make the pictures in docs/ from invented sessions, never from real ones.
// Usage: PLAYWRIGHT=<path of playwright-core> [CHROME=<browser>] node scripts/screenshots.mjs
//
// It writes made-up transcripts in the agents' own formats to a temporary home folder, runs
// the normal sync on them, and photographs `agentlog ui`.
import { execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { DatabaseSync } from "node:sqlite";

const root = join(import.meta.dirname, "..");
const { chromium } = createRequire(import.meta.url)(process.env.PLAYWRIGHT || "playwright-core");
const tmp = mkdtempSync(join(tmpdir(), "agentlog-demo-"));
const NOW = new Date("2026-03-12T16:42:00");
const at = (day, time) => +new Date(`2026-03-${String(day).padStart(2, "0")}T${time}:00`);
const id = (s) => createHash("sha256").update(s).digest("hex").replace(/^(.{8})(.{4})(.{4})(.{4})(.{12}).*/, "$1-$2-$3-$4-$5");

// ---- the invented sessions: [role, text] or ["tool", name, input, output]

const APP = "/home/demo/code/tidepool", SITE = "/home/demo/code/tidepool-site", INFRA = "/home/demo/code/infra";
const sessions = [
  { key: "offline", agent: "claude", machine: "laptop", t: at(12, "15:58"), cwd: APP, branch: "offline-sync", title: "Add offline sync to the tide log", turns: [
    ["user", "People lose entries when they log a tide without signal. Can we save them on the phone and send them later?"],
    ["tool", "Grep", { pattern: "saveEntry", path: "src" }, "src/log/save.ts:14: export async function saveEntry(entry: Entry)\nsrc/log/form.tsx:52: await saveEntry(draft)"],
    ["assistant", "Yes. Every entry goes through `saveEntry`, so one queue there covers the whole app.\n\n1. Write the entry to IndexedDB first, with an ID made on the phone.\n2. Send it when there is signal, and retry with a growing delay.\n3. Let the server ignore an ID it already has, so a retry never makes a copy.\n\nI'll ask Codex to write the queue tests and Cursor to do the \"waiting to send\" badge while I change the server."],
    ["tool", "Read", { file_path: APP + "/src/log/save.ts" }, "1\texport async function saveEntry(entry: Entry) {\n2\t  await api.post(\"/entries\", entry);\n3\t}"],
    ["tool", "Edit", { file_path: APP + "/src/log/save.ts", old_string: "export async function saveEntry(entry: Entry) {\n  await api.post(\"/entries\", entry);\n}",
      new_string: "export async function saveEntry(entry: Entry) {\n  await queue.put({ ...entry, id: entry.id ?? crypto.randomUUID() });\n  void flush(); // sends now if there is signal\n}" }, "The file has been updated."],
    ["tool", "Bash", { command: "npm test -- log queue", description: "Run the log and queue tests" }, "Test Files  9 passed (9)\n     Tests  54 passed (54)"],
    ["assistant", "The queue is in place:\n\n```ts\nexport async function saveEntry(entry: Entry) {\n  await queue.put({ ...entry, id: entry.id ?? crypto.randomUUID() });\n  void flush(); // sends now if there is signal\n}\n```\n\nAll 48 tests pass, and so do the 6 new ones for lost connections."],
    ["summary", "The user wants entries logged without signal to be saved on the phone and sent later. The queue in `src/log/save.ts` works and is tested. Next: decide what happens when two phones edit the same entry."],
    ["user", "What happens if the same entry is edited on two phones?"],
    ["assistant", "The later edit wins, **per field**. If one phone changes the height and the other the note, both changes stay. The server keeps the earlier version, so nothing is lost for good."],
  ] },
  { key: "queue-tests", agent: "codex", machine: "laptop", t: at(12, "16:05"), cwd: APP, branch: "offline-sync", title: "Test the offline queue", parent: "offline", turns: [
    ["user", "Write tests for the offline queue: lost connection, retry, and duplicate IDs."],
    ["tool", "shell", { command: "npm test -- queue" }, "6 passed"], ["assistant", "Added 6 tests. All pass."]] },
  { key: "badge", agent: "cursor", machine: "laptop", t: 0, cwd: APP, title: "Add the \"waiting to send\" badge", parent: "offline", turns: [
    ["user", "Show a small badge on entries that are not sent yet."], ["assistant", "The badge is in `EntryRow` and goes away once the entry is sent."]] },
  { key: "review", agent: "pi", machine: "laptop", t: at(12, "16:20"), cwd: APP, title: "Review the sync changes", parent: "offline", turns: [
    ["user", "Review the diff on offline-sync."], ["assistant", "One problem: `flush` can run twice at once. Hold a lock while it sends."]] },
  { key: "chart", agent: "codex", machine: "desktop", t: at(12, "14:31"), cwd: APP, branch: "main", title: "Fix the tide chart jumping at midnight", turns: [
    ["user", "The tide chart jumps at midnight."], ["tool", "shell", { command: "npm test -- chart" }, "12 passed"],
    ["assistant", "The chart used local days, but the tide data uses UTC days. It now converts once, when it loads."]] },
  { key: "deploy", agent: "claude", machine: "sandbox", t: at(12, "11:09"), cwd: INFRA, branch: "main", title: "Find why the nightly deploy failed", turns: [
    ["user", "The nightly deploy failed. Why?"], ["assistant", "The build cache filled the disk. I limited it to 5 GB and ran the deploy again: it passed."]] },
  { key: "stations", agent: "opencode", machine: "desktop", t: at(12, "09:47"), cwd: APP, title: "Import the new tide stations", turns: [
    ["user", "Import the stations in stations.csv."], ["assistant", "Imported 214 stations. Three have no position, so I listed them in `skipped.csv`."]] },
  { key: "size", agent: "pi", machine: "laptop", t: at(11, "18:22"), cwd: APP, title: "Make the app bundle smaller", turns: [
    ["user", "Why is the bundle 2 MB?"], ["assistant", "The map library is most of it. Loading it only on the map page saves 1.1 MB."]] },
  { key: "home", agent: "droid", machine: "desktop", t: at(11, "15:10"), cwd: SITE, title: "Write the new home page", turns: [
    ["user", "Write a shorter home page for the site"], ["assistant", "Done. It is one screen now: what Tidepool does, a picture, and the download button."]] },
  { key: "sync-idea", agent: "claude", machine: "desktop", t: at(11, "11:36"), cwd: APP, branch: "main", title: "Compare ways to sync offline data", turns: [
    ["user", "What are our options to sync offline data?"], ["assistant", "Three: a queue that sends later, a CRDT, or a sync service. A queue is enough here, because people rarely edit the same entry."]] },
  { key: "langs", agent: "zcode", machine: "laptop", t: at(10, "17:03"), cwd: APP, title: "Translate the app to Portuguese", turns: [
    ["user", "Translate the app to Portuguese."], ["assistant", "All 312 texts are translated. Please check the 9 I marked: they use local names for tides."]] },
  { key: "login", agent: "codex", machine: "laptop", t: at(10, "10:28"), cwd: APP, branch: "main", title: "Stop the login page from flashing", turns: [
    ["user", "The login page flashes before the app opens."], ["assistant", "The app drew the login page before it had read the saved session. It now waits for that."]] },
  { key: "alerts", agent: "claude", machine: "laptop", t: at(9, "13:55"), cwd: INFRA, branch: "alerts", title: "Send an alert when the tide feed stops", turns: [
    ["user", "Alert us when the tide feed stops."], ["assistant", "There is an alert now when no data came in for 20 minutes."]] },
];

// Older sessions, for the charts: a few each day in the eight weeks before, more on workdays.
let seed = 7;
const rnd = () => (seed = (seed * 48271) % 2147483647) / 2147483647;
const some = (...weighted) => { let x = rnd() * weighted.reduce((a, [, w]) => a + w, 0); return weighted.find(([, w]) => (x -= w) < 0)[0]; };
const TOOLS = { claude: [["Bash", 5], ["Read", 4], ["Edit", 3], ["Grep", 2]], codex: [["shell", 6], ["apply_patch", 2]] };
const TASKS = ["Tidy the station list", "Speed up the map", "Update the packages", "Fix the unit switch", "Check the feed parser", "Clean up old migrations", "Write the release notes"];
for (let day = 57; day > 2; day--) {
  const date = new Date(+NOW - day * 864e5), weekend = [0, 6].includes(date.getDay());
  for (let n = weekend ? some([0, 2], [1, 1]) : 2 + Math.floor(rnd() * 4); n > 0; n--) {
    const agent = some(["claude", 10], ["codex", 6], ["pi", 3], ["opencode", 2], ["zcode", 1]);
    const title = TASKS[Math.floor(rnd() * TASKS.length)], turns = [];
    for (let i = 4 + Math.floor(rnd() * 14); i > 0; i--) {
      if (rnd() < 0.4 || !turns.length) turns.push(["user", `${title}, part ${i}.`]);
      for (let c = TOOLS[agent] ? Math.floor(rnd() * 4) : 0; c > 0; c--) turns.push(["tool", some(...TOOLS[agent]), {}, "done"]);
      turns.push(["assistant", `Part ${i} is done.`, Math.round(1500 + rnd() * 5000)]);
    }
    date.setHours(some([9, 3], [10, 5], [11, 5], [13, 2], [14, 5], [15, 6], [16, 5], [17, 3], [20, 1], [21, 2]), Math.floor(rnd() * 60), 0);
    sessions.push({ key: `old-${sessions.length}`, agent, machine: some(["laptop", 6], ["desktop", 4], ["sandbox", 1]), t: +date,
      cwd: some([APP, 6], [SITE, 2], [INFRA, 2]), branch: "main", title, turns });
  }
}

// ---- transcripts in the agents' own formats

const homeOf = (m) => join(tmp, m);
const write = (machine, path, lines) => {
  const p = join(homeOf(machine), path);
  mkdirSync(dirname(p), { recursive: true });
  writeFileSync(p, lines.map((l) => JSON.stringify(l) + "\n").join(""));
};
function database(machine, path, statements) {
  const p = join(homeOf(machine), path);
  mkdirSync(dirname(p), { recursive: true });
  const db = new DatabaseSync(p);
  for (const [sql, ...args] of statements) db.prepare(sql).run(...args);
  db.close();
}
// events gives every turn a time; a tool turn becomes a call and its output.
const events = (s) => s.turns.flatMap((x, i) => {
  const ts = new Date(s.t + i * 95e3).toISOString();
  return x[0] === "tool" ? [{ ts, kind: "call", name: x[1], input: x[2], call: `call_${i}` }, { ts, kind: "output", name: x[1], text: x[3], call: `call_${i}` }]
    : [{ ts, kind: x[0], text: x[1], out: x[2] ?? 9_000 + (x[1].length * 37) % 6_000 }];
});
const MODELS = { claude: "claude-opus-5-5", codex: "gpt-6.3", pi: "glm-5.4", opencode: "glm-5.2", zcode: "GLM-5.4" };
// used is the tokens in the context after a reply: it grows, and drops after a summary.
const used = (s, e) => {
  const all = events(s), i = all.findIndex((x) => x.ts === e.ts), cut = all.findLastIndex((x, n) => n < i && x.kind === "summary");
  return cut < 0 ? 24_000 + i * (all.some((x) => x.kind === "summary") ? 24_600 : 5_300) : 31_000 + (i - cut) * 1_400;
};
// sent splits what a reply had in its context: new input, input from the cache, and output.
const sent = (s, e) => {
  const all = used(s, e) - e.out, cached = Math.round(Math.max(all, 0) * 0.9);
  return { all, cached, fresh: all - cached, out: e.out, total: used(s, e) };
};
const text = (t) => [{ type: "text", text: t }];

const writers = {
  claude: (s) => write(s.machine, `.claude/projects/demo/${s.id}.jsonl`, [
    ...events(s).map((e) => ({
      type: ["user", "output", "summary"].includes(e.kind) ? "user" : "assistant", timestamp: e.ts, isCompactSummary: e.kind === "summary" || undefined, sessionId: s.id, cwd: s.cwd, gitBranch: s.branch,
      message: e.kind === "call" ? { role: "assistant", content: [{ type: "tool_use", id: e.call, name: e.name, input: e.input }] }
        : e.kind === "output" ? { role: "user", content: [{ type: "tool_result", tool_use_id: e.call, content: e.text }] }
        : e.kind === "assistant" ? { role: e.kind, id: `msg_${s.key}_${e.ts}`, model: MODELS.claude, content: text(e.text),
          usage: { input_tokens: sent(s, e).fresh, cache_read_input_tokens: sent(s, e).cached, output_tokens: e.out } }
        : { role: "user", content: text(e.text) },
    })), { type: "ai-title", aiTitle: s.title, sessionId: s.id }]),
  codex: (s) => write(s.machine, `.codex/sessions/rollout-${s.id}.jsonl`, [
    { timestamp: new Date(s.t).toISOString(), type: "session_meta", payload: { id: s.id, cwd: s.cwd, git: { branch: s.branch } } },
    { timestamp: new Date(s.t).toISOString(), type: "turn_context", payload: { model: MODELS.codex } },
    ...events(s).flatMap((e, i) => [{ timestamp: e.ts, type: "response_item", payload: e.kind === "call" ? { type: "function_call", name: e.name, call_id: e.call, arguments: JSON.stringify(e.input) }
      : e.kind === "output" ? { type: "function_call_output", call_id: e.call, output: e.text } : { type: "message", role: e.kind, content: text(e.text) } },
      ...(e.kind === "assistant" ? [{ timestamp: e.ts, type: "event_msg", payload: { type: "token_count", info: { total_token_usage: { total_tokens: (i + 1) * 1e6 }, model_context_window: 258_400,
        last_token_usage: { input_tokens: sent(s, e).all, cached_input_tokens: sent(s, e).cached, output_tokens: e.out, total_tokens: used(s, e) } } } }] : [])]),
    { timestamp: new Date(s.t).toISOString(), type: "event_msg", payload: { type: "thread_name_updated", thread_name: s.title } }]),
  cursor: (s) => write(s.machine, `.cursor/projects/demo/agent-transcripts/${s.id}.jsonl`, events(s).map((e) => ({ role: e.kind, message: { content: text(e.text) } }))),
  pi: (s) => write(s.machine, `.pi/agent/sessions/demo/${s.id}.jsonl`, [{ type: "session", id: s.id, timestamp: new Date(s.t).toISOString(), cwd: s.cwd },
    { type: "session_info", name: s.title, timestamp: new Date(s.t).toISOString() },
    ...events(s).map((e) => ({ type: "message", timestamp: e.ts, message: { role: e.kind, content: text(e.text),
      ...(e.kind === "assistant" ? { model: MODELS.pi, usage: { input: sent(s, e).fresh, cacheRead: sent(s, e).cached, output: e.out, totalTokens: used(s, e) } } : {}) } }))]),
  droid: (s) => write(s.machine, `.factory/sessions/demo/${s.id}.jsonl`,
    events(s).map((e) => ({ type: "message", timestamp: e.ts, cwd: s.cwd, message: { role: e.kind, content: text(e.text) } }))),
  opencode: (s) => table(s, ".local/share/opencode/opencode.db"),
  zcode: (s) => table(s, ".zcode/cli/db/db.sqlite"),
};
const table = (s, path) => database(s.machine, path, [
  ["CREATE TABLE IF NOT EXISTS session(id text, parent_id text, directory text, title text, version text, time_created int, time_updated int)"],
  ["CREATE TABLE IF NOT EXISTS message(id text, session_id text, time_created int, time_updated int, data text)"],
  ["CREATE TABLE IF NOT EXISTS part(id text, message_id text, session_id text, time_created int, time_updated int, data text)"],
  ["INSERT INTO session VALUES (?, NULL, ?, ?, '1', ?, ?)", s.id, s.cwd, s.title, s.t, s.t],
  ...events(s).flatMap((e, i) => [["INSERT INTO message VALUES (?, ?, ?, 0, ?)", `${s.key}-m${i}`, s.id, Date.parse(e.ts), JSON.stringify({ role: e.kind, ...(e.kind === "assistant" ? { modelID: MODELS[s.agent], tokens: { input: sent(s, e).fresh, output: e.out, total: used(s, e), cache: { read: sent(s, e).cached, write: 0 } } } : {}) })],
    ["INSERT INTO part VALUES (?, ?, ?, ?, 0, ?)", `${s.key}-p${i}`, `${s.key}-m${i}`, s.id, Date.parse(e.ts), JSON.stringify({ type: "text", text: e.text })]])]);

// T3 Code's database says which session started which.
function links(machine) {
  const p = "orchestration_v2_projection_", driver = { claude: "claudeAgent" };
  const linked = sessions.filter((s) => s.machine === machine && (s.parent || sessions.some((x) => x.parent === s.key)));
  if (!linked.length) return;
  database(machine, ".t3/userdata/statev2.sqlite", [
    [`CREATE TABLE ${p}threads(thread_id text, title text, payload_json text)`],
    [`CREATE TABLE ${p}provider_threads(provider_thread_id text, thread_id text, driver text, updated_at int, payload_json text)`],
    [`CREATE TABLE ${p}subagents(child_thread_id text, run_id text, started_at int)`],
    [`CREATE TABLE ${p}runs(run_id text, provider_thread_id text)`],
    ...linked.flatMap((s) => [
      [`INSERT INTO ${p}threads VALUES (?, ?, ?)`, s.key, s.title, JSON.stringify({ worktreePath: s.cwd, branch: s.branch,
        lineage: { parentThreadId: s.parent ?? null, relationshipToParent: s.parent ? "subagent" : null, rootThreadId: s.parent ?? s.key } })],
      [`INSERT INTO ${p}provider_threads VALUES (?, ?, ?, 1, ?)`, "p-" + s.key, s.key, driver[s.agent] || s.agent, JSON.stringify({ nativeThreadRef: { nativeId: s.id } })]])]);
}

// ---- sync and photograph

const bin = join(tmp, "agentlog");
execFileSync("go", ["build", "-ldflags", "-X main.version=demo", "-o", bin, "./cmd/agentlog"], { cwd: root, stdio: "inherit" });
for (const s of sessions) writers[s.agent]({ ...s, id: (s.id = id(s.key)) });
let env;
for (const machine of ["desktop", "sandbox", "laptop"]) {
  links(machine);
  const conf = join(tmp, "config-" + machine);
  mkdirSync(conf);
  writeFileSync(join(conf, "config.toml"), `machine = "${machine}"\nstore = ${JSON.stringify(join(tmp, "store"))}\nsources = ["claude", "codex", "cursor", "pi", "droid", "opencode", "zcode", "t3"]\n`);
  env = { PATH: process.env.PATH, HOME: homeOf(machine), USERPROFILE: homeOf(machine), AGENTLOG_HOME: conf, AGENTLOG_STATE: join(tmp, "state-" + machine) };
  execFileSync(bin, ["sync"], { env, stdio: ["ignore", "ignore", "inherit"] });
}
const ui = spawn(bin, ["ui", "--no-open", "--port", "0"], { env });
const url = await new Promise((ok, fail) => {
  let out = "";
  for (const s of [ui.stdout, ui.stderr]) s.on("data", (d) => { out += d; const m = out.match(/http:\/\/[\d.:]+\//); if (m) ok(m[0]); });
  ui.on("exit", () => fail(new Error(out)));
});
const browser = await chromium.launch({ executablePath: process.env.CHROME });
const problems = [];
try {
  const docs = join(root, "docs");
  mkdirSync(docs, { recursive: true });
  for (const colorScheme of ["light", "dark"]) {
    const page = await browser.newPage({ viewport: { width: 1200, height: 760 }, deviceScaleFactor: 2, colorScheme, locale: "en-GB" });
    page.on("pageerror", (e) => problems.push(e.message));
    page.on("console", (m) => m.type() === "error" && problems.push(m.text()));
    await page.clock.setFixedTime(NOW);
    await page.route("**/api/meta", async (r) => {
      const res = await r.fetch();
      await r.fulfill({ response: res, json: { ...(await res.json()), updated: new Date(+NOW - 6e4).toISOString() } });
    });
    await page.goto(url);
    await page.getByRole("option", { name: /Add offline sync/ }).click();
    await page.locator(".msg").nth(3).waitFor();
    await page.mouse.move(900, 740);
    await page.screenshot({ path: join(docs, `ui-${colorScheme}.png`) });
    if (colorScheme === "light") {
      const group = page.locator(".tools", { hasText: "Edit" }).first();
      await group.locator(":scope > summary").click();
      await group.locator(".call", { hasText: "save.ts" }).last().locator("summary").click();
      await page.locator(".tools").nth(1).evaluate((e) => e.scrollIntoView({ block: "start" }));
      await page.mouse.move(900, 740);
      await page.screenshot({ path: join(docs, "tools.png") });
      await page.setViewportSize({ width: 1200, height: 480 });
      await page.fill("#q", "offline");
      await page.getByText("Best matches").waitFor();
      await page.getByRole("option", { name: /Test the offline queue/ }).click();
      await page.locator(".hit").waitFor();
      await page.mouse.move(900, 460);
      await page.screenshot({ path: join(docs, "search.png") });
    }
    // The server counts "last 30 days" from today, so ask it for the days before NOW instead.
    await page.route(/since=[36]0d/, (r) => r.continue({ url: r.request().url().replace("since=30d", "since=2026-02-10").replace("since=60d", "since=2026-01-11").replace("until=30d", "until=2026-02-10") }));
    await page.setViewportSize({ width: 1200, height: 1060 });
    await page.goto(url);
    await page.getByRole("button", { name: "Insights" }).click();
    await page.locator(".plot path").first().waitFor();
    await page.locator(".tile").first().hover();
    await page.screenshot({ path: join(docs, `insights-${colorScheme}.png`) });
    await page.close();
  }
  const img = (f, type) => `data:${type};base64,${readFileSync(f).toString("base64")}`;
  const card = await browser.newPage({ viewport: { width: 1280, height: 640 } });
  await card.setContent(`<style>
    body { margin: 0; height: 640px; overflow: hidden; position: relative; background: #f4f6ff; color: #1c1d20; font-family: system-ui, sans-serif; }
    div { position: absolute; left: 72px; top: 178px; width: 400px; }
    h1 { display: flex; align-items: center; gap: 18px; margin: 0 0 22px; font-size: 58px; letter-spacing: -1.5px; }
    p { margin: 0; font-size: 28px; line-height: 1.35; color: #4b4e57; }
    .sub { margin-top: 14px; font-size: 21px; opacity: .8; }
    .shot { position: absolute; left: 540px; top: 72px; width: 1000px; border-radius: 14px; box-shadow: 0 0 0 1px #0001, 0 24px 70px #3b5bdb33; }
  </style><div><h1><img width="68" src="${img(join(root, "internal/ui/static/icon.svg"), "image/svg+xml")}">agentlog</h1>
  <p>Your agents forget.<br>agentlog doesn't.</p><p class="sub">A permanent archive of every coding agent session, and lossless context for your agents.</p></div>
  <img class="shot" src="${img(join(docs, "ui-light.png"), "image/png")}">`);
  await card.screenshot({ path: join(docs, "social.png") });
} finally {
  await browser.close();
  ui.removeAllListeners("exit");
  ui.kill();
  rmSync(tmp, { recursive: true, force: true });
}
if (problems.length) throw new Error("page errors:\n" + problems.join("\n"));
