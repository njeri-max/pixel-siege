import { COLORS, TEAMS } from "./teams";

const SIDE = 256, CELLS = SIDE * SIDE, SAME = 255;
const LENGTH = 20_000; // the whole war takes this many milliseconds, at most 15 frames a second

const $ = <T extends HTMLElement>(id: string) => document.getElementById(id) as T;
const film = $<HTMLCanvasElement>("film").getContext("2d")!;
const seek = $<HTMLInputElement>("seek");
const image = film.createImageData(SIDE, SIDE);
const paint = new Uint32Array(image.data.buffer);
const palette = COLORS.map((c) => { // as the bytes red, green, blue, opaque
  const [r, g, b] = [1, 3, 5].map((i) => parseInt(c.slice(i, i + 2), 16));
  return new Uint32Array(new Uint8Array([r, g, b, 255]).buffer)[0];
});

let times: number[] = [], frames: Uint8Array[] = [];
const now = new Uint8Array(CELLS);
let shown = -1, playing = false, timer = 0;

const bars = TEAMS.map((t) => {
  const row = document.createElement("div"), name = document.createElement("span"), n = document.createElement("b");
  const track = document.createElement("div"), bar = document.createElement("i");
  row.className = "team"; track.className = "track"; name.textContent = t.name;
  bar.style.setProperty("--c", t.color);
  track.append(bar); row.append(name, n, track); $("score").append(row);
  return { n, bar };
});

const clock = new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" });

// A frame only holds what changed, so going back means starting over. That is at
// most 300 small steps, quick enough to do while dragging the slider.
function show(i: number) {
  if (i < shown) { now.fill(0); shown = -1; }
  while (shown < i) {
    const f = frames[++shown];
    for (let p = 0; p < CELLS; p++) if (f[p] !== SAME) now[p] = f[p];
  }
  const held = new Array(COLORS.length).fill(0);
  for (let p = 0; p < CELLS; p++) { held[now[p]]++; paint[p] = palette[now[p]]; }
  film.putImageData(image, 0, 0);
  const most = Math.max(1, ...held.slice(1)); // full bar for the leader, as in the game
  bars.forEach(({ n, bar }, t) => {
    n.textContent = `${(100 * held[t + 1] / CELLS).toFixed(1)}%`;
    bar.style.width = `${100 * held[t + 1] / most}%`;
  });
  seek.value = String(i);
  $("time").textContent = times[i] ? clock.format(times[i]) : "The early days";
  seek.setAttribute("aria-valuetext", $("time").textContent!);
}

function play(on: boolean) {
  playing = on;
  clearInterval(timer);
  $("play").textContent = on ? "Pause" : shown === frames.length - 1 ? "Again" : "Play";
  if (!on) return;
  if (shown === frames.length - 1) show(0);
  timer = window.setInterval(() => {
    if (shown < frames.length - 1) show(shown + 1);
    if (shown === frames.length - 1) play(false);
  }, Math.min(250, Math.max(66, LENGTH / frames.length)));
}
$("play").onclick = () => play(!playing);
seek.oninput = () => { const i = Number(seek.value); play(false); show(i); play(false); };

async function load() {
  try {
    const res = await fetch("/api/timelapse");
    if (res.status === 503) { $("about").textContent = "Still reading the history books…"; setTimeout(load, 2000); return; }
    if (!res.ok) throw new Error(String(res.status));
    const data = await res.arrayBuffer(), view = new DataView(data), n = view.getUint32(0);
    times = Array.from({ length: n }, (_, i) => Number(view.getBigUint64(4 + 8 * i)));
    frames = times.map((_, i) => new Uint8Array(data, 4 + 8 * n + i * CELLS, CELLS));
  } catch (e) {
    console.warn(e);
    $("about").textContent = "The historian isn't answering. Try again in a moment.";
    return;
  }
  if (!frames.length) { $("about").textContent = "Nothing has happened yet. Go paint something!"; return; }
  $("about").textContent = "Quiet times are skipped.";
  $("controls").hidden = false;
  seek.max = String(frames.length - 1);
  show(0);
  if (matchMedia("(prefers-reduced-motion: reduce)").matches) { show(frames.length - 1); play(false); } else play(true);
}
load();
