import { h, icon } from "./util.js";

// menu is a dropdown. Its items are { value, name, short, sub, count, icon }; the first one is
// the choice that filters nothing. With search, a field above the items narrows them, and
// anyOf names the choice of the typed text itself.
export function menu({ label, search, anyOf, onpick }) {
  let items = [], value = "", shown = [], at = 0;
  const text = h("span", {}), button = h("button", { className: "pick", type: "button", ariaHasPopup: "listbox" }, text, icon("down"));
  const list = h("div", { className: "options", role: "listbox", ariaLabel: label });
  const field = h("input", { type: "text", placeholder: search || "", ariaLabel: search || "", spellcheck: false, autocomplete: "off" });
  const pop = h("div", { className: "menu", popover: "auto" }, search ? field : null, list);
  const el = h("div", { className: "menu-box" }, button, pop);

  function draw() {
    const words = field.value.toLowerCase().split(/\s+/).filter(Boolean);
    shown = items.filter((x) => words.every((w) => (x.name + " " + (x.sub || "")).toLowerCase().includes(w)));
    if (words.length) shown = shown.filter((x) => x.value);
    shown = shown.slice(0, 200);
    if (words.length && anyOf) shown.push({ value: field.value.trim(), name: anyOf(field.value.trim()) });
    at = Math.max(0, words.length ? 0 : shown.findIndex((x) => x.value === value));
    list.replaceChildren(...shown.map((x) => {
      const o = h("div", { className: "option", role: "option", ariaSelected: x.value === value, title: x.sub || "", onclick: () => choose(x) },
        x.icon ? x.icon() : null, h("span", {}, x.name, x.sub ? h("small", {}, h("bdi", {}, x.sub)) : null), x.count ? h("i", {}, x.count.toLocaleString()) : null, x.value === value ? icon("check") : null);
      return o;
    }));
    if (!shown.length) list.append(h("p", { className: "note" }, "No match."));
    mark();
  }
  function mark() {
    [...list.children].forEach((o, i) => o.classList.toggle("at", i === at));
    list.children[at]?.scrollIntoView({ block: "nearest" });
  }
  function choose(x) {
    pop.hidePopover();
    button.focus();
    if (x.value === value) return;
    set(x.value);
    onpick(value);
  }
  function set(v) {
    value = v;
    const x = items.find((i) => i.value === v);
    text.textContent = v ? x?.short || x?.name || v : label;
    button.classList.toggle("on", !!v);
    button.title = v ? x?.sub || x?.name || v : `Filter by ${label.toLowerCase()}`;
  }

  button.onclick = () => {
    pop.togglePopover();
    if (!pop.matches(":popover-open")) return;
    const b = button.getBoundingClientRect();
    pop.style.left = Math.max(8, Math.min(b.left, innerWidth - pop.offsetWidth - 8)) + "px";
    pop.style.top = b.bottom + 4 + "px";
    pop.style.maxHeight = Math.min(420, innerHeight - b.bottom - 16) + "px";
    mark();
    if (search) field.focus();
  };
  pop.addEventListener("beforetoggle", (e) => { if (e.newState === "open") { field.value = ""; draw(); } });
  pop.addEventListener("toggle", (e) => button.setAttribute("aria-expanded", e.newState === "open"));
  field.oninput = draw;
  el.onkeydown = (e) => {
    if (!pop.matches(":popover-open")) return;
    e.stopPropagation();
    const step = { ArrowDown: 1, ArrowUp: -1 }[e.key];
    if (step) { at = (at + step + shown.length) % (shown.length || 1); mark(); }
    else if (e.key === "Enter") { if (shown[at]) choose(shown[at]); }
    else if (e.key !== "Tab" || !pop.contains(e.target)) return;
    e.preventDefault();
  };
  set("");
  return { el, set, get value() { return value; }, items(list) { items = list; set(value); }, disable: (d) => (button.disabled = d) };
}
