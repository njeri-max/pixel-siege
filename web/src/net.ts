export const SIZE = 1024;
const UPDATE_BYTES = 5;

type Reply = { t: "hello" | "ack" | "err" | "online"; id?: string; msg?: string; n?: number; ink?: number };

export interface Handlers {
  world(px: Uint8Array): void;
  pixel(x: number, y: number, team: number): void;
  rejected(id: string, msg: string): void;
  acked(id: string): void;
  /** The server's count of our ink, as it was when it handled pixel id. */
  ink(left: number, id?: string): void;
  online(n: number): void;
  status(up: boolean): void;
}

/** Keeps a live copy of the world, reconnecting forever with backoff and jitter. */
export class Net {
  private ws?: WebSocket;
  private attempt = 0;
  private live = false;

  constructor(private on: Handlers) { this.connect(); }

  place(id: string, x: number, y: number, team: number): boolean {
    if (!this.live || this.ws?.readyState !== WebSocket.OPEN) return false;
    this.ws.send(JSON.stringify({ t: "place", id, x, y, team }));
    return true;
  }

  /** Connects again at once, so the server sees who we are now. */
  rejoin() { this.attempt = 0; this.now = true; this.ws?.close(); }
  private now = false;

  private connect() {
    const ws = new WebSocket(`${location.protocol === "https:" ? "wss" : "ws"}://${location.host}/ws`);
    ws.binaryType = "arraybuffer";
    this.ws = ws;

    // Subscribe first, snapshot second. Updates that arrive while the snapshot
    // is downloading are held and replayed on top, so none can be missed.
    let held: ArrayBuffer[] | null = [];

    ws.onopen = async () => {
      try {
        const res = await fetch("/api/canvas");
        if (!res.ok) throw new Error(`canvas: HTTP ${res.status}`);
        const px = new Uint8Array(await res.arrayBuffer());
        if (px.length !== SIZE * SIZE) throw new Error("canvas: wrong size");
        if (this.ws !== ws || ws.readyState !== WebSocket.OPEN) return;
        this.on.world(px);
        held!.forEach((b) => this.apply(b));
        held = null;
        this.live = true;
        this.attempt = 0;
        this.on.status(true);
      } catch (e) {
        console.warn(e);
        ws.close();
      }
    };

    ws.onmessage = ({ data }) => {
      if (data instanceof ArrayBuffer) {
        if (held) held.push(data); else this.apply(data);
        return;
      }
      const r: Reply = JSON.parse(data);
      if (r.t === "hello") { this.on.ink(r.ink ?? 0); return; }
      if (r.t === "online") this.on.online(r.n ?? 0);
      else if (r.t === "err") this.on.rejected(r.id ?? "", r.msg ?? "rejected");
      else this.on.acked(r.id ?? "");
      if (r.ink !== undefined) this.on.ink(r.ink, r.id);
    };

    ws.onclose = () => {
      this.live = false;
      this.on.status(false);
      // Jitter stops every player reconnecting in the same instant.
      const wait = Math.min(10_000, 500 * 2 ** this.attempt++) * (0.5 + Math.random() / 2);
      setTimeout(() => this.connect(), this.now ? 0 : wait);
      this.now = false;
    };
  }

  private apply(buf: ArrayBuffer) {
    const v = new DataView(buf);
    for (let i = 0; i + UPDATE_BYTES <= v.byteLength; i += UPDATE_BYTES) {
      this.on.pixel(v.getUint16(i), v.getUint16(i + 2), v.getUint8(i + 4));
    }
  }
}
