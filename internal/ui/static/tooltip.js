import { h } from "./util.js";

// Every element with a title gets a tooltip in the style of the page, on hover and on
// keyboard focus. Text in brackets at the end of the first line is a key: "Find in this session (f)".
const tip = h("div", { id: "tooltip", role: "tooltip", popover: "manual" });
document.body.append(tip);
let on = null, timer, warmUntil = 0;

// take moves the title out of the way, so the browser does not show its own tooltip too.
function take(el) {
  if (el.title) {
    el.dataset.tip = el.title;
    if (!el.ariaLabel && !el.textContent.trim()) el.ariaLabel = el.title;
    el.removeAttribute("title");
  }
  return el.dataset.tip;
}

function show(el) {
  if (!el.isConnected || !take(el)) return;
  const [line, ...more] = el.dataset.tip.split("\n"), [, first, key] = line.match(/^(.*?)(?:\s\(([^()\s]{1,3})\))?$/);
  tip.replaceChildren(h("p", {}, first, key ? h("kbd", {}, key) : null), ...more.filter(Boolean).map((x) => h("small", {}, x)));
  if (!tip.matches(":popover-open")) tip.showPopover(); // the top layer: above menus and dialogs
  const at = el.getBoundingClientRect(), w = tip.offsetWidth, t = tip.offsetHeight;
  const beside = el.matches(".row"), below = at.bottom + 6 + t < innerHeight - 6;
  const x = beside ? at.right + 8 : at.left + at.width / 2 - w / 2, y = beside ? at.top : below ? at.bottom + 6 : at.top - t - 6;
  tip.style.left = Math.max(6, Math.min(x, innerWidth - w - 6)) + "px";
  tip.style.top = Math.max(6, Math.min(y, innerHeight - t - 6)) + "px";
}
function hide() {
  clearTimeout(timer);
  if (tip.matches(":popover-open")) { tip.hidePopover(); warmUntil = Date.now() + 300; }
  on = null;
}
function enter(el, wait) {
  if (el === on) return;
  hide();
  if (!el || !take(el)) return;
  on = el;
  timer = setTimeout(() => show(el), Date.now() < warmUntil ? 60 : wait);
}
const owner = (e) => e.target.closest?.("[title], [data-tip]");
document.addEventListener("pointerover", (e) => { if (e.pointerType !== "touch") { const el = owner(e); enter(el, el?.matches(".row") ? 700 : 400); } });
document.addEventListener("pointerleave", hide);
document.addEventListener("focusin", (e) => { if (e.target.matches(":focus-visible")) enter(owner(e), 400); });
for (const e of ["focusout", "pointerdown", "keydown", "scroll", "wheel"]) document.addEventListener(e, hide, { capture: true, passive: true });
