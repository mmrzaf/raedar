// The one screen. The host and every app are rows; a row expands in place into
// its panel, which the server renders. The state is in the URL, so links,
// reloads and the back button land on the same panel. The rows, the status
// and the alerts column refresh themselves without touching an open panel.
import { drawAppCharts, drawCompareCharts, drawHostCharts, drawSparklines } from "./pages.js";
import { drawPatterns } from "./patterns.js";
import { setupLogs } from "./logs.js";
import { setupTables } from "./tables.js";
import { releaseCharts } from "./charts.js";

const screen = document.querySelector(".radar");

// mount draws everything inside root; listeners and streams end with signal.
function mount(root, signal) {
  drawSparklines(root);
  setupTables(root);
  setupLogs(root, signal);
  drawAppCharts(root);
  drawHostCharts(root);
  drawCompareCharts(root);
  drawPatterns(root);
  for (const select of root.querySelectorAll("select[data-autosubmit]")) {
    select.addEventListener("change", () => select.form.requestSubmit(), { signal });
  }
}

// markShown marks the links to the state on screen, such as the incident an
// open panel shows.
function markShown() {
  const here = location.pathname + location.search;
  for (const link of document.querySelectorAll(".radar-side a[href^='/?']")) {
    if (link.getAttribute("href") === here) link.setAttribute("aria-current", "true");
    else link.removeAttribute("aria-current");
  }
}

// The open panel: its subject's section and what ends its listeners.
let open = null;

const subjectOf = (selector) => screen.querySelector(`.subject[data-subject="${CSS.escape(selector)}"]`);
const rowOf = (subject) => subject.querySelector(":scope > a");

function close() {
  if (!open) return;
  const { subject, controller } = open;
  controller.abort();
  const slot = subject.querySelector(".slot");
  releaseCharts(slot);
  slot.replaceChildren();
  subject.classList.remove("is-open");
  rowOf(subject).setAttribute("aria-expanded", "false");
  open = null;
  document.title = `${screen.dataset.host} · Raedar`;
}

// show loads the panel of url and puts it under its subject's row. The URL
// becomes the page's when push is set; it is already when the browser moved.
let loading = null;
async function show(url, push) {
  const target = new URL(url, location.href);
  loading?.abort();
  const request = new AbortController();
  loading = request;
  const pending = open?.subject;
  pending?.classList.add("is-loading");
  try {
    const response = await fetch(`/panel${target.search}`, { signal: request.signal });
    if (!response.ok) throw new Error(`${response.status} ${(await response.text()).trim()}`);
    const page = new DOMParser().parseFromString(await response.text(), "text/html");
    const panel = page.querySelector(".panel");
    const subject = subjectOf(panel.dataset.subject);
    if (!subject) throw new Error(`no row for ${panel.dataset.subject}`);
    const moved = open?.subject !== subject;
    const slot = subject.querySelector(".slot");
    const height = slot.offsetHeight;
    close();
    slot.style.minHeight = moved ? "" : `${height}px`;
    slot.replaceChildren(document.adoptNode(panel));
    subject.classList.add("is-open");
    rowOf(subject).setAttribute("aria-expanded", "true");
    const controller = new AbortController();
    open = { subject, controller };
    mount(panel, controller.signal);
    requestAnimationFrame(() => { slot.style.minHeight = ""; });
    document.title = `${panel.dataset.title} · Raedar`;
    if (push) history.pushState(null, "", target.pathname + target.search);
    markShown();
    if (moved) subject.scrollIntoView({ block: "start", behavior: "smooth" });
  } catch (error) {
    if (error.name === "AbortError") return;
    console.error("panel:", error);
    if (push) location.assign(target);
  } finally {
    pending?.classList.remove("is-loading");
    if (loading === request) loading = null;
  }
}

// collapse closes the panel and drops its state from the URL.
function collapse() {
  close();
  history.pushState(null, "", "/");
  markShown();
}

const opensPanel = (url) => url.origin === location.origin && url.pathname === "/" && url.search !== "";

// Links to a state of the screen open it in place; a row of an open subject
// closes it. Modified clicks keep their usual meaning, such as a new tab.
document.addEventListener("click", (event) => {
  const link = event.target.closest("a[href]");
  if (!link || !screen || event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
  const url = new URL(link.href);
  const row = link.matches(".subject > a");
  if (row && link.closest(".subject").classList.contains("is-open")) {
    event.preventDefault();
    collapse();
  } else if (link.matches(".panel-close")) {
    event.preventDefault();
    collapse();
  } else if (opensPanel(url)) {
    event.preventDefault();
    show(url, true);
  } else if (url.pathname === location.pathname && url.hash && !url.search) {
    reveal(url.hash.slice(1));
  }
});

// Forms of a panel (patterns, compare) change the panel's state.
document.addEventListener("submit", (event) => {
  const form = event.target;
  if (!screen || form.method !== "get" || !form.closest(".panel")) return;
  event.preventDefault();
  const url = new URL(form.action);
  url.search = new URLSearchParams(new FormData(form)).toString();
  show(url, true);
});

window.addEventListener("popstate", () => {
  if (opensPanel(new URL(location.href))) show(location.href, false);
  else close();
  markShown();
});

// reveal opens a folded section of the alerts column that a link points to.
function reveal(id) {
  const section = document.getElementById(id);
  if (section instanceof HTMLDetailsElement) section.open = true;
}

// typing reports whether the reader is in a form field inside element, which
// a refresh must not replace under their hands.
const typing = (element) => {
  const active = document.activeElement;
  return active !== null && element.contains(active) && active.matches("input, select, textarea");
};

// placeApps puts the app sections in the server's order, problems first and
// then by traffic, moving the sections as they are. It waits while a panel is
// open, so the app being read does not move away. It returns false when apps
// came or went, which only a reload can build.
function placeApps(fresh) {
  const list = screen.querySelector("[data-apps]");
  const order = [...fresh.querySelectorAll("[data-apps] [data-key]")].map((element) => element.dataset.key);
  const sections = new Map([...list.querySelectorAll(":scope > [data-key]")].map((element) => [element.dataset.key, element]));
  if (order.length !== sections.size || order.some((key) => !sections.has(key))) return false;
  if (!open) list.append(...order.map((key) => sections.get(key)));
  return true;
}

// refresh replaces the live parts with the server's current ones. When apps
// come or go, the page reloads once no panel is open and nothing is typed.
async function refresh() {
  const time = document.querySelector(".pulse-time");
  try {
    const response = await fetch("/live", { cache: "no-store" });
    if (!response.ok) throw new Error(`${response.status}`);
    const fresh = new DOMParser().parseFromString(await response.text(), "text/html");
    if (!placeApps(fresh) && !open && !typing(document.body)) {
      location.reload();
      return;
    }
    for (const part of fresh.querySelectorAll("[data-live]")) {
      const target = document.querySelector(`[data-live="${CSS.escape(part.dataset.live)}"]`);
      if (!target || typing(target)) continue;
      target.replaceChildren(...[...part.childNodes].map((node) => document.adoptNode(node)));
      if (part.dataset.status) target.className = `app-row status-${part.dataset.status}`;
      drawSparklines(target);
    }
    markShown();
  } catch (error) {
    console.error("refresh:", error);
    if (time) {
      time.classList.add("is-stale");
      time.title = "Could not update; showing the last state";
    }
  }
}

// The theme button cycles system -> light -> dark. Charts take their colors
// when they are drawn, so a change reloads the page.
const themeButton = document.querySelector(".theme-toggle");
if (themeButton) {
  const order = [null, "light", "dark"];
  themeButton.addEventListener("click", () => {
    const current = document.documentElement.dataset.theme || null;
    const next = order[(order.indexOf(current) + 1) % order.length];
    try {
      if (next) localStorage.setItem("raedar-theme", next);
      else localStorage.removeItem("raedar-theme");
    } catch (_) { /* the choice lasts until the reload only */ }
    if (next) document.documentElement.dataset.theme = next;
    else delete document.documentElement.dataset.theme;
    location.reload();
  });
  themeButton.textContent = `Theme: ${document.documentElement.dataset.theme || "system"}`;
}

if (screen) {
  drawSparklines(screen);
  setupTables(screen);
  const panel = screen.querySelector(".panel");
  if (panel) {
    const controller = new AbortController();
    open = { subject: panel.closest(".subject"), controller };
    mount(panel, controller.signal);
  }
  if (location.hash) reveal(location.hash.slice(1));
  markShown();
  const every = Number(screen.dataset.refresh) * 1000;
  setInterval(() => { if (!document.hidden && !loading) refresh(); }, every);
  document.addEventListener("visibilitychange", () => { if (!document.hidden) refresh(); });
} else {
  setupTables(document);
}
