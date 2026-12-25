// Takeover: forwards pointer, wheel, keyboard and text to the remote page.
import { socket } from "./live.js";

const MOVE_INTERVAL = 40; // ms
const BUTTONS = ["left", "middle", "right"];
const MAC = /Mac|iPhone|iPad/.test(navigator.platform);
// Phones only report Backspace through a change of the field, so it is never empty.
const PAD = "        ";
const MAX_PASTE = 200000;

// Control owns the session from start until stop. onEnd receives a reason if
// the connection ended by itself.
export class Control {
  active = false;
  #ws; #view; #canvas; #sink; #onStart; #onEnd; #listeners = new AbortController();
  #queued = new Map(); #timer; #held = null; #click = { time: 0, x: 0, y: 0, count: 0 };
  #touch = null; #keys = new Map(); #typed = PAD;

  constructor(id, view, canvas, sink, onStart, onEnd) {
    this.#view = view;
    this.#canvas = canvas;
    this.#sink = sink;
    this.#onStart = onStart;
    this.#onEnd = onEnd;
    this.#ws = socket(`api/sessions/${id}/control`);
    this.#ws.onmessage = () => this.#start();
    this.#ws.onclose = ({ reason }) => this.#end(reason || (this.active ? "Connection lost. The agent is in control again." : "Could not take over."));
  }

  stop() {
    this.#releaseAll();
    this.#end();
    this.#ws.close();
  }

  #start() {
    this.active = true;
    const on = (target, type, fn) => target.addEventListener(type, fn, { signal: this.#listeners.signal, passive: false });
    const c = this.#canvas, s = this.#sink;
    on(c, "pointerdown", (e) => this.#pointerDown(e));
    on(c, "pointermove", (e) => this.#pointerMove(e));
    on(c, "pointerup", (e) => this.#pointerUp(e));
    on(c, "pointercancel", () => { this.#touch = null; this.#releaseButton(); });
    on(c, "mousedown", (e) => e.preventDefault()); // keeps the focus on the sink
    on(c, "contextmenu", (e) => e.preventDefault());
    on(c, "wheel", (e) => this.#wheel(e));
    on(s, "keydown", (e) => this.#keyDown(e));
    on(s, "keyup", (e) => this.#keyUp(e));
    on(s, "input", (e) => this.#input(e));
    on(s, "compositionend", () => this.#reset());
    on(s, "blur", () => this.#releaseKeys());
    on(s, "paste", (e) => {
      e.preventDefault();
      const text = e.clipboardData.getData("text/plain").slice(0, MAX_PASTE);
      if (text) this.#send({ type: "text", text });
    });
    s.hidden = false;
    this.#reset();
    this.#onStart();
  }

  #end(reason) {
    if (this.#listeners.signal.aborted) return;
    this.#listeners.abort();
    clearTimeout(this.#timer);
    this.active = false;
    this.#sink.hidden = true;
    this.#onEnd(reason);
  }

  #send(event) {
    this.#flush();
    this.#write(event);
  }

  #write(event) {
    if (this.#ws.readyState === WebSocket.OPEN) this.#ws.send(JSON.stringify(event));
  }

  // Moves and scrolls come faster than needed: merge them, one batch per interval.
  #throttle(event) {
    const old = this.#queued.get(event.type);
    if (old && event.type === "wheel") {
      event.dx += old.dx;
      event.dy += old.dy;
    }
    this.#queued.set(event.type, event);
    this.#timer ??= setTimeout(() => this.#flush(), MOVE_INTERVAL);
  }

  #flush() {
    clearTimeout(this.#timer);
    this.#timer = null;
    for (const event of this.#queued.values()) this.#write(event);
    this.#queued.clear();
  }

  // Position on the remote page, from the scaled image.
  #at(e) {
    const box = this.#canvas.getBoundingClientRect();
    const { width, height } = this.#view.viewport;
    const clamp = (v, max) => Math.min(Math.max(v, 0), max - 1);
    return {
      x: clamp((e.clientX - box.left) / box.width * width, width),
      y: clamp((e.clientY - box.top) / box.height * height, height),
      modifiers: modifiers(e),
    };
  }

  #scale() {
    return this.#view.viewport.width / this.#canvas.getBoundingClientRect().width;
  }

  #clicks(e) {
    const last = this.#click;
    const again = e.timeStamp - last.time < 500 && Math.hypot(e.clientX - last.x, e.clientY - last.y) < 6;
    this.#click = { time: e.timeStamp, x: e.clientX, y: e.clientY, count: again ? last.count % 3 + 1 : 1 };
    return this.#click.count;
  }

  #pointerDown(e) {
    e.preventDefault();
    if (e.pointerType === "touch") {
      if (e.isPrimary) this.#touch = { x: e.clientX, y: e.clientY, scrolling: false };
      return;
    }
    this.focus();
    const button = BUTTONS[e.button];
    if (!button) return;
    this.#canvas.setPointerCapture(e.pointerId);
    this.#held = { ...this.#at(e), button, clicks: this.#clicks(e) };
    this.#send({ type: "mousedown", ...this.#held });
  }

  #pointerMove(e) {
    if (e.pointerType !== "touch") {
      const at = this.#at(e);
      if (this.#held) Object.assign(this.#held, at);
      this.#throttle({ type: "mousemove", ...at, button: this.#held?.button });
      return;
    }
    // A finger scrolls, as it would on the page itself.
    const t = this.#touch;
    if (!t || !e.isPrimary) return;
    const dx = t.x - e.clientX, dy = t.y - e.clientY;
    if (!t.scrolling && Math.hypot(dx, dy) < 8) return;
    this.#touch = { x: e.clientX, y: e.clientY, scrolling: true };
    this.#throttle({ type: "wheel", ...this.#at(e), dx: dx * this.#scale(), dy: dy * this.#scale() });
  }

  #pointerUp(e) {
    e.preventDefault();
    if (e.pointerType !== "touch") {
      this.#releaseButton();
      return;
    }
    if (this.#touch && !this.#touch.scrolling && e.isPrimary) {
      const event = { ...this.#at(e), button: "left", clicks: this.#clicks(e) };
      this.#send({ type: "mousemove", x: event.x, y: event.y });
      this.#send({ type: "mousedown", ...event });
      this.#send({ type: "mouseup", ...event });
    }
    this.#touch = null;
  }

  #releaseButton() {
    if (!this.#held) return;
    this.#send({ type: "mouseup", ...this.#held });
    this.#held = null;
  }

  #wheel(e) {
    e.preventDefault();
    const unit = [1, 40, this.#view.viewport.height][e.deltaMode];
    this.#throttle({ type: "wheel", ...this.#at(e), dx: e.deltaX * unit, dy: e.deltaY * unit });
  }

  focus() {
    this.#sink.focus({ preventScroll: true });
  }

  #keyDown(e) {
    if (e.ctrlKey && e.shiftKey && e.code === "Period") {
      e.preventDefault();
      this.#sink.blur();
      this.#sink.dispatchEvent(new CustomEvent("release", { bubbles: true }));
      return;
    }
    // Composed text and most phone keyboards arrive as input events instead.
    if (e.isComposing || e.keyCode === 229 || ["Unidentified", "Process", "Dead", "Meta"].includes(e.key)) return;
    const paste = (e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "v" || e.shiftKey && e.key === "Insert";
    if (paste) return; // lets the paste event happen, with this computer's clipboard
    e.preventDefault();
    const key = { key: e.key, code: e.code, keyCode: e.keyCode };
    this.#keys.set(e.code || e.key, key);
    this.#send({ type: "keydown", ...key, modifiers: modifiers(e) });
  }

  #keyUp(e) {
    if (e.key === "Meta") this.#releaseKeys(); // macOS hides the keyup of keys held with Command
    const id = e.code || e.key, key = this.#keys.get(id);
    if (!key) return;
    e.preventDefault();
    this.#keys.delete(id);
    this.#send({ type: "keyup", ...key, modifiers: modifiers(e) });
  }

  // Replays the difference in the field, which covers typing, autocorrection
  // and deletion on phones as well as input methods.
  #input(e) {
    const before = [...this.#typed], after = [...this.#sink.value];
    let same = 0;
    while (same < before.length && same < after.length && before[same] === after[same]) same++;
    const key = { key: "Backspace", code: "Backspace", keyCode: 8 };
    for (let i = same; i < before.length; i++) {
      this.#send({ type: "keydown", ...key });
      this.#send({ type: "keyup", ...key });
    }
    const text = after.slice(same).join("");
    if (text) this.#send({ type: "text", text });
    this.#typed = this.#sink.value;
    if (!e.isComposing) this.#reset();
  }

  #reset() {
    this.#sink.value = this.#typed = PAD;
    this.#sink.setSelectionRange(PAD.length, PAD.length);
  }

  #releaseKeys() {
    for (const key of this.#keys.values()) this.#send({ type: "keyup", ...key });
    this.#keys.clear();
  }

  #releaseAll() {
    this.#releaseKeys();
    this.#releaseButton();
  }
}

// CDP's modifier bits. Command stands in for Ctrl, as the remote browser runs
// on Linux. AltGr types characters, so it must not look like Ctrl+Alt.
function modifiers(e) {
  const altGr = e.getModifierState("AltGraph");
  return (e.altKey && !altGr ? 1 : 0)
    | ((e.ctrlKey && !altGr) || (MAC && e.metaKey) ? 2 : 0)
    | (e.metaKey && !MAC ? 4 : 0)
    | (e.shiftKey ? 8 : 0);
}
