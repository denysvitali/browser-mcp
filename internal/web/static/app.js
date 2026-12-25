// Everything a page can influence (titles, URLs, dialogs, names) is untrusted:
// it only ever reaches the document through textContent.
import { LiveView } from "./live.js";
import { Control } from "./control.js";

const POLL = 1500; // ms
const $ = (id) => document.getElementById(id);

let view = null; // the Overview or Detail on screen
let clockSkew = 0; // server time minus ours
let latest = null; // last list of sessions

function instantiate(id) {
  const root = $(id).content.cloneNode(true);
  const parts = {};
  for (const el of root.querySelectorAll("[data-id]")) parts[el.dataset.id] = el;
  return [root, parts];
}

function el(tag, text, className) {
  const e = document.createElement(tag);
  if (text != null) e.textContent = text;
  if (className) e.className = className;
  return e;
}

function setText(e, text) {
  if (e.textContent !== text) e.textContent = text;
}

let toastTimer;
function toast(text) {
  $("toast").textContent = text;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { $("toast").textContent = ""; }, 6000);
}

async function getJSON(path) {
  const r = await fetch(path, { signal: AbortSignal.timeout(15000) });
  if (!r.ok) throw new Error(await r.text());
  return r.json();
}

async function post(path, body) {
  try {
    const r = await fetch(path, { method: "POST", body: body && JSON.stringify(body) });
    if (!r.ok) toast((await r.text()).trim());
  } catch {
    toast("Cannot reach the server.");
  }
  refresh();
}

const displayName = (s) => s.name || `Session ${s.id.slice(0, 6)}`;

// The host of a URL, or all of it where there is none, as in about:blank.
function host(url) {
  return URL.parse(url)?.host || url || "No page";
}

function duration(seconds) {
  seconds = Math.max(0, Math.round(seconds));
  if (seconds < 60) return `${seconds}s`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m`;
  return `${Math.floor(seconds / 3600)}h ${Math.floor(seconds % 3600 / 60)}m`;
}

function ago(time) {
  const seconds = (Date.now() + clockSkew - Date.parse(time)) / 1000;
  return seconds < 2 ? "now" : `${duration(seconds)} ago`;
}

function size(bytes) {
  const units = ["B", "kB", "MB", "GB"];
  let i = 0;
  for (; bytes >= 1000 && i < units.length - 1; i++) bytes /= 1000;
  return `${i && bytes < 10 ? bytes.toFixed(1) : Math.round(bytes)} ${units[i]}`;
}

function showStatus(badge, s, mine = false) {
  const [kind, text] = s.state.human_control ? ["human", mine ? "You are in control" : "Human in control"]
    : s.state.dialog ? ["dialog", "Dialog open"]
    : s.state.loading ? ["loading", "Loading"]
    : s.idle_seconds >= 60 ? ["idle", `Idle ${duration(s.idle_seconds)}`]
    : ["active", "Active"];
  badge.dataset.kind = kind;
  setText(badge, text);
}

class Overview {
  #cards = new Map();
  #parts;
  #observer = new IntersectionObserver((entries) => {
    for (const e of entries) {
      const card = this.#cards.get(e.target.dataset.session);
      if (!card) continue;
      card.visible = e.isIntersecting;
      this.#stream(card);
    }
  }, { rootMargin: "100px" });

  constructor() {
    const [root, parts] = instantiate("overview");
    this.#parts = parts;
    $("main").replaceChildren(root);
    document.title = "Browser sessions";
  }

  #stream(card) {
    if (card.visible && !document.hidden) card.live.open();
    else card.live.close();
  }

  render(sessions) {
    const p = this.#parts;
    p.empty.hidden = sessions.length > 0;
    setText(p.count, sessions.length ? `${sessions.length} open` : "");
    const gone = new Set(this.#cards.keys());
    for (const s of sessions) {
      gone.delete(s.id);
      let card = this.#cards.get(s.id);
      if (!card) {
        const [root, parts] = instantiate("card");
        const item = root.firstElementChild;
        item.dataset.session = s.id;
        item.querySelector("a").href = `#/s/${s.id}`;
        card = { item, parts, visible: false, live: new LiveView(item.querySelector("canvas"), s.id, true) };
        this.#cards.set(s.id, card);
        p.grid.append(item); // the server lists the oldest first
        this.#observer.observe(item);
      }
      const c = card.parts, a = s.last_action;
      setText(c.name, displayName(s));
      setText(c.title, s.state.title || "Untitled page");
      setText(c.owner, s.owner);
      setText(c.activity, `${host(s.state.url)} · ${a ? `${a.action}, ${ago(a.time)}` : "no actions yet"}`);
      showStatus(c.status, s);
    }
    for (const id of gone) {
      const card = this.#cards.get(id);
      this.#cards.delete(id);
      this.#observer.unobserve(card.item);
      card.live.close();
      card.item.remove();
    }
  }

  visibility() {
    for (const card of this.#cards.values()) this.#stream(card);
  }

  destroy() {
    this.#observer.disconnect();
    for (const card of this.#cards.values()) card.live.close();
  }
}

class Detail {
  #id; #parts; #live; #control = null; #session = null; #shown = {};

  constructor(id) {
    this.#id = id;
    const [root, p] = instantiate("detail");
    this.#parts = p;
    $("main").replaceChildren(root);
    this.#live = new LiveView(p.screen, id);
    this.visibility();

    p.take.onclick = () => this.#take();
    p.give.onclick = () => this.#control?.stop();
    p.keyboard.onclick = () => this.#control?.focus();
    p.sink.addEventListener("release", () => p.give.focus());
    p.kill.onclick = () => { p.confirm.returnValue = ""; p.confirm.showModal(); };
    p.confirm.onclose = () => {
      if (p.confirm.returnValue === "kill") post(this.#path("kill"));
    };
    p.dialog.onsubmit = (e) => { e.preventDefault(); this.#answer(true); };
    p.dismiss.onclick = () => this.#answer(false);
  }

  #path(rest) {
    return `api/sessions/${this.#id}/${rest}`;
  }

  #take() {
    const p = this.#parts;
    p.take.disabled = true;
    this.#control = new Control(this.#id, this.#live, p.screen, p.sink, () => {
      this.#showControl(true);
      if (matchMedia("(hover: hover)").matches) this.#control.focus();
      else p.give.focus();
      refresh();
    }, (reason) => {
      this.#control = null;
      const hadFocus = p.give === document.activeElement;
      this.#showControl(false);
      if (hadFocus) p.take.focus();
      if (reason) toast(reason);
      refresh();
    });
  }

  #showControl(mine) {
    const p = this.#parts;
    p.viewer.classList.toggle("controlled", mine);
    p.bar.hidden = p.give.hidden = !mine;
    p.take.hidden = mine;
    p.take.disabled = false;
  }

  async #answer(accept) {
    const p = this.#parts;
    p.accept.disabled = p.dismiss.disabled = true;
    await post(this.#path("dialog"), { accept, text: p.dialogInput.value });
    p.accept.disabled = p.dismiss.disabled = false;
    if (this.#control?.active) this.#control.focus();
  }

  render(sessions) {
    const p = this.#parts;
    const s = sessions.find((s) => s.id === this.#id);
    if (!s) {
      this.#ended();
      return;
    }
    this.#session = s;
    const mine = !!this.#control?.active;
    document.title = `${displayName(s)} - Browser sessions`;
    setText(p.name, displayName(s));
    setText(p.meta, `${s.owner ? `${s.owner}, ` : ""}opened ${ago(s.created)}`);
    showStatus(p.status, s, mine);
    if (!this.#control) {
      p.take.disabled = !!s.state.human_control;
      p.take.title = s.state.human_control ? "Someone else is in control" : "";
    }
    p.screen.setAttribute("aria-label", `Live view of ${s.state.title || "the page"}`);
    const noTab = !s.state.tabs?.length;
    p.notice.hidden = !noTab;
    if (noTab) setText(p.notice, "No open tab. The agent's next action opens one.");

    this.#changed("address", s.state.url, () => this.#renderAddress(s.state.url));
    this.#changed("tabs", s.state.tabs, () => this.#renderTabs(s.state.tabs ?? []));
    this.#changed("dialog", s.state.dialog, () => this.#renderDialog(s.state.dialog));
    this.#changed("downloads", s.state.downloads, () => this.#renderDownloads(s.state.downloads ?? []));
    this.#loadLog();
  }

  // Rebuilding only what changed keeps focus, selection and typed text.
  #changed(name, value, fn) {
    const json = JSON.stringify(value ?? null);
    if (this.#shown[name] === json) return;
    this.#shown[name] = json;
    fn();
  }

  #ended() {
    this.destroy();
    const box = el("div", null, "empty");
    const back = el("a", "All sessions");
    back.href = "#/";
    box.append(el("h2", "This session has ended"), back);
    $("main").replaceChildren(box);
    document.title = "Session ended - Browser sessions";
    view = null;
  }

  #renderAddress(url) {
    let link = null;
    if (/^https?:\/\//i.test(url)) {
      link = el("a", url);
      link.href = url;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
    }
    this.#parts.address.replaceChildren(link ?? url);
  }

  #renderTabs(tabs) {
    const list = this.#parts.tabs;
    const focused = list.contains(document.activeElement) ? document.activeElement.dataset.key : null;
    list.replaceChildren(...tabs.map((t) => {
      const item = el("li", null, t.active ? "current" : "");
      const label = t.title || t.url || "New tab";
      const open = el("button", label, "tab clip");
      open.title = label;
      open.dataset.key = `open ${t.id}`;
      if (t.active) open.setAttribute("aria-current", "true");
      open.onclick = () => post(this.#path(`tabs/${t.id}/activate`));
      const close = el("button", "\u00d7", "close");
      close.dataset.key = `close ${t.id}`;
      close.setAttribute("aria-label", `Close tab ${label}`);
      close.onclick = () => post(this.#path(`tabs/${t.id}/close`));
      item.append(open, close);
      return item;
    }));
    if (focused) [...list.querySelectorAll("button")].find((b) => b.dataset.key === focused)?.focus();
  }

  #renderDialog(d) {
    const p = this.#parts;
    p.dialog.hidden = !d;
    if (!d) return;
    const [kind, accept, dismiss] = {
      alert: ["The page shows a message", "OK"],
      beforeunload: ["The page asks whether to leave it", "Leave", "Stay"],
      prompt: ["The page asks for text", "Accept", "Dismiss"],
    }[d.type] ?? ["The page asks for confirmation", "Accept", "Dismiss"];
    p.dialogKind.textContent = kind;
    p.dialogText.textContent = d.message;
    p.dialogInput.hidden = d.type !== "prompt";
    p.dialogInput.value = d.default ?? "";
    p.accept.textContent = accept;
    p.dismiss.hidden = !dismiss;
    p.dismiss.textContent = dismiss ?? "";
  }

  #renderDownloads(downloads) {
    const states = { inProgress: "downloading", completed: "completed", canceled: "canceled" };
    const items = downloads.toReversed().map((d) => {
      const item = el("li");
      const progress = d.state === "inProgress" && d.total_bytes ? `${size(d.received_bytes)} of ${size(d.total_bytes)}` : size(d.received_bytes);
      item.append(el("div", d.name), el("div", `${progress}, ${d.error || states[d.state] || d.state}`, "small muted"));
      return item;
    });
    this.#parts.downloads.replaceChildren(...(items.length ? items : [el("li", "None", "none")]));
  }

  async #loadLog() {
    let log;
    try {
      log = await getJSON(this.#path("log"));
    } catch {
      return; // the next poll shows what is wrong
    }
    const tick = Math.floor(Date.now() / 10000); // refreshes the ages now and then
    this.#changed("log", [log.length, log.at(-1), tick], () => {
      const items = log.toReversed().map((e) => {
        const item = el("li");
        const head = el("div", null, "row");
        const time = el("span", ago(e.time), "small muted");
        time.title = new Date(e.time).toLocaleString();
        head.append(el("span", e.action), time);
        item.append(head);
        if (e.detail) item.append(el("div", e.detail, "small muted"));
        if (e.error) item.append(el("div", e.error, "small error"));
        return item;
      });
      this.#parts.log.replaceChildren(...(items.length ? items : [el("li", "No actions yet", "none")]));
    });
  }

  visibility() {
    if (document.hidden && !this.#control) this.#live.close();
    else this.#live.open();
  }

  destroy() {
    this.#control?.stop();
    this.#live.close();
  }
}

function route() {
  view?.destroy();
  const id = location.hash.match(/^#\/s\/([a-z0-9]+)$/)?.[1];
  view = id ? new Detail(id) : new Overview();
  scrollTo(0, 0);
  // The last list may predate the session, which does not mean it has ended.
  if (latest && (!id || latest.some((s) => s.id === id))) view.render(latest);
  refresh();
}

let pollTimer, polling = false, again = false;
async function refresh() {
  if (polling) {
    again = true;
    return;
  }
  polling = true;
  clearTimeout(pollTimer);
  try {
    const { now, sessions } = await getJSON("api/sessions");
    clockSkew = Date.parse(now) - Date.now();
    latest = sessions;
    $("offline").hidden = true;
    view?.render(sessions);
  } catch {
    $("offline").hidden = false;
  }
  polling = false;
  if (again) {
    again = false;
    refresh();
  } else if (!document.hidden) {
    pollTimer = setTimeout(refresh, POLL);
  }
}

addEventListener("hashchange", route);
document.addEventListener("visibilitychange", () => {
  view?.visibility();
  if (!document.hidden) refresh();
});
route();
