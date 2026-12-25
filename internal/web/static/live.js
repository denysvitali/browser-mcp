// Websocket plumbing: the live view and its reconnection.

export const ENDED = 4001;

export function socket(path) {
  const url = new URL(path, document.baseURI);
  url.protocol = url.protocol.replace("http", "ws");
  const ws = new WebSocket(url);
  ws.binaryType = "blob";
  return ws;
}

// LiveView draws a session's frames on a canvas while it is open.
export class LiveView {
  viewport = { width: 1280, height: 800 }; // CSS pixels of the remote page
  #canvas; #path; #thumb; #ws; #retry; #delay = 500; #next; #drawing = false;

  constructor(canvas, id, thumb = false) {
    this.#canvas = canvas;
    this.#thumb = thumb;
    this.#path = `api/sessions/${id}/frames${thumb ? "?thumb" : ""}`;
  }

  open() {
    if (this.#ws || this.#retry) return;
    const ws = this.#ws = socket(this.#path);
    ws.onmessage = ({ data }) => {
      this.#delay = 500;
      if (typeof data === "string") this.viewport = JSON.parse(data);
      else {
        this.#next = data;
        this.#draw();
      }
    };
    ws.onclose = ({ code }) => {
      if (this.#ws !== ws) return;
      this.#ws = null;
      if (code === ENDED) return;
      this.#retry = setTimeout(() => {
        this.#retry = null;
        this.open();
      }, this.#delay * (1 + Math.random() / 2));
      this.#delay = Math.min(this.#delay * 2, 10000);
    };
  }

  close() {
    clearTimeout(this.#retry);
    this.#retry = null;
    const ws = this.#ws;
    this.#ws = null;
    ws?.close();
  }

  // Decoding is asynchronous; only the newest waiting frame is worth drawing.
  async #draw() {
    if (this.#drawing) return;
    this.#drawing = true;
    while (this.#next) {
      const blob = this.#next;
      this.#next = null;
      try {
        const image = await createImageBitmap(blob, this.#thumb ? { resizeWidth: 640, resizeQuality: "medium" } : {});
        const c = this.#canvas;
        if (c.width !== image.width || c.height !== image.height) {
          c.width = image.width;
          c.height = image.height;
        }
        c.getContext("2d").drawImage(image, 0, 0);
        image.close();
      } catch { /* a broken frame is followed by a good one */ }
    }
    this.#drawing = false;
  }
}
