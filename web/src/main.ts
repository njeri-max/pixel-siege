import { Net, SIZE } from "./net";

const TEAMS = [
  { name: "Ember", color: "#ff5d47" },
  { name: "Tide", color: "#27c2b5" },
  { name: "Moss", color: "#8bd450" },
  { name: "Sol", color: "#ffcb3d" },
];
const EMPTY = "#33215a";
const COLORS = [EMPTY, ...TEAMS.map((t) => t.color)];
const RGB = COLORS.map((c) => [1, 3, 5].map((i) => parseInt(c.slice(i, i + 2), 16)));

const $ = <T extends HTMLElement>(id: string) => document.getElementById(id) as T;
const board = $<HTMLCanvasElement>("board");
const map = $<HTMLCanvasElement>("map");
const ctx = board.getContext("2d")!;
const mapCtx = map.getContext("2d")!;

// The world is drawn once per pixel here, then scaled to the screen each frame.
const world = document.createElement("canvas");
world.width = world.height = SIZE;
const wctx = world.getContext("2d")!;
wctx.fillStyle = EMPTY;
wctx.fillRect(0, 0, SIZE, SIZE);

let px: Uint8Array = new Uint8Array(SIZE * SIZE);
let counts = [SIZE * SIZE, 0, 0, 0, 0];
let dirty = true;

function setPixel(x: number, y: number, team: number) {
  const i = y * SIZE + x;
  if (px[i] === team) return;
  counts[px[i]]--;
  counts[team]++;
  px[i] = team;
  wctx.fillStyle = COLORS[team];
  wctx.fillRect(x, y, 1, 1);
  dirty = true;
}

// --- Team choice, remembered between visits ---
let team = Number(localStorage.getItem("team"));
if (!(team >= 1 && team <= TEAMS.length)) team = 1 + Math.floor(Math.random() * TEAMS.length);
const buttons = TEAMS.map((t, i) => {
  const b = document.createElement("button");
  b.textContent = t.name;
  b.style.setProperty("--c", t.color);
  b.setAttribute("role", "radio");
  b.onclick = () => pickTeam(i + 1);
  $("teams").append(b);
  return b;
});
function pickTeam(n: number) {
  team = n;
  localStorage.setItem("team", String(n));
  buttons.forEach((b, i) => b.setAttribute("aria-checked", String(i + 1 === n)));
}
pickTeam(team);

const rows = TEAMS.map((t) => {
  const row = document.createElement("div");
  row.className = "score";
  row.style.setProperty("--c", t.color);
  const name = document.createElement("span"), value = document.createElement("span");
  const track = document.createElement("div"), bar = document.createElement("i");
  name.textContent = t.name;
  track.className = "track";
  track.append(bar);
  row.append(name, value, track);
  $("scores").append(row);
  return { value, bar };
});

// --- Ink: a token bucket. The server's count is the one that matters. We keep
// our own so that the bar moves smoothly, and correct it with every reply. ---
const INK_MAX = 60, INK_PER_SEC = 12;
let ink = INK_MAX, inkFrom = -1;

// --- Network ---
let up = false, online = 0;
function showStatus() {
  const el = $("status");
  el.textContent = up ? (online ? `${online} online` : "Connected") : "Connection lost. Reconnecting…";
  el.classList.toggle("bad", !up);
}
// Pixels appear instantly and are rolled back if the server refuses them.
const inflight = new Map<string, { x: number; y: number; was: number; now: number }>();
const net = new Net({
  world(next) {
    px = next;
    counts = [0, 0, 0, 0, 0];
    const img = wctx.createImageData(SIZE, SIZE);
    for (let i = 0; i < px.length; i++) {
      counts[px[i]]++;
      const [r, g, b] = RGB[px[i]];
      img.data.set([r, g, b, 255], i * 4);
    }
    wctx.putImageData(img, 0, 0);
    inflight.clear();
    dirty = true;
  },
  pixel: setPixel,
  acked: (id) => { inflight.delete(id); },
  rejected(id) {
    const p = inflight.get(id);
    inflight.delete(id);
    if (p && px[p.y * SIZE + p.x] === p.now) setPixel(p.x, p.y, p.was);
  },
  ink(left, id) {
    // Replies can overtake each other, so only the newest pixel's counts. Pixels
    // still on their way have not been charged yet.
    if (id === undefined) inkFrom = -1;
    else if (Number(id) < inkFrom) return;
    else inkFrom = Number(id);
    let unpaid = 0;
    for (const k of inflight.keys()) if (Number(k) > inkFrom) unpaid++;
    ink = Math.max(0, left - unpaid);
  },
  online(n) { online = n; showStatus(); },
  status(ok) { up = ok; showStatus(); },
});

// --- Who you are ---
let playing = false;
function setPlaying(yes: boolean) {
  playing = yes;
  $("join").hidden = yes;
  document.querySelector("footer")!.hidden = !yes;
}
async function whoAmI(): Promise<void> {
  try {
    const res = await fetch("/api/me");
    if (res.status === 401) { setPlaying(false); return; }
    if (!res.ok) throw new Error(`me: HTTP ${res.status}`);
    const me: { name: string; today: number; rank: number } = await res.json();
    setPlaying(true);
    $("mine").textContent = me.rank ? `You're #${me.rank} today with ${me.today.toLocaleString()}` : `Paint something, ${me.name}!`;
  } catch (e) { console.warn(e); }
}
$<HTMLFormElement>("join").onsubmit = async (e) => {
  e.preventDefault();
  const msg = $("joinmsg");
  msg.textContent = "";
  try {
    const res = await fetch("/api/join", {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name: $<HTMLInputElement>("name").value }),
    });
    if (!res.ok) { msg.textContent = (await res.text()).trim(); return; }
    await whoAmI();
    net.rejoin();
    board.focus();
  } catch { msg.textContent = "Can't reach the game. Try again in a moment."; }
};

// --- Leaderboard ---
type Row = { name: string; team: number; pixels: number };
let ever = false;
async function showTop() {
  try {
    const res = await fetch("/api/scores");
    if (!res.ok) return; // keep showing the last one
    const table: { today: Row[]; ever: Row[]; players: number } = await res.json();
    $("top").hidden = !table.ever.length;
    $("toplist").replaceChildren(...(ever ? table.ever : table.today).slice(0, 5).map((r) => {
      const li = document.createElement("li"), name = document.createElement("span"), n = document.createElement("b");
      li.style.setProperty("--c", COLORS[r.team] ?? EMPTY);
      name.textContent = r.name; // never as HTML: other players choose these
      n.textContent = r.pixels.toLocaleString();
      li.append(name, n);
      return li;
    }));
    $("toptitle").title = `${table.players.toLocaleString()} painters today`;
  } catch (e) { console.warn(e); }
}
$("when").onclick = () => { ever = !ever; $("when").textContent = ever ? "All time" : "Today"; showTop(); };
function refresh() { if (!document.hidden) { showTop(); whoAmI(); } }
refresh();
document.addEventListener("visibilitychange", refresh); // you may have joined in another tab
setInterval(() => { if (!document.hidden) { showTop(); if (playing) whoAmI(); } }, 3000);

let nextId = 0;
function paint(x: number, y: number) {
  if (x < 0 || y < 0 || x >= SIZE || y >= SIZE || !playing || ink < 1) return;
  const was = px[y * SIZE + x];
  if (was === team) return;
  const id = String(nextId++);
  if (!net.place(id, x, y, team)) return;
  ink--;
  inflight.set(id, { x, y, was, now: team });
  setPixel(x, y, team);
}

// --- Camera ---
const view = { x: SIZE / 2, y: SIZE / 2, zoom: 1 };
const dpr = () => window.devicePixelRatio || 1;
const minZoom = () => Math.min(innerWidth, innerHeight) / SIZE * 0.9;
function resize() {
  board.width = innerWidth * dpr();
  board.height = innerHeight * dpr();
  view.zoom = Math.max(view.zoom, minZoom());
  dirty = true;
}
addEventListener("resize", resize);
resize();
view.zoom = minZoom();

const toWorld = (cx: number, cy: number) => ({
  x: Math.floor(view.x + (cx - innerWidth / 2) / view.zoom),
  y: Math.floor(view.y + (cy - innerHeight / 2) / view.zoom),
});
function moveTo(x: number, y: number) {
  view.x = Math.min(SIZE, Math.max(0, x));
  view.y = Math.min(SIZE, Math.max(0, y));
  dirty = true;
}
function zoomAt(cx: number, cy: number, factor: number) {
  const dx = cx - innerWidth / 2, dy = cy - innerHeight / 2;
  const next = Math.min(40, Math.max(minZoom(), view.zoom * factor));
  moveTo(view.x + dx / view.zoom - dx / next, view.y + dy / view.zoom - dy / next);
  view.zoom = next;
}

let space = false;
addEventListener("keydown", (e) => {
  if (e.code === "Space" && !(e.target instanceof HTMLButtonElement)) {
    space = true;
    board.classList.add("pan");
    e.preventDefault();
  }
  const step = 60 / view.zoom;
  if (document.activeElement !== board) return;
  if (e.key === "ArrowLeft") moveTo(view.x - step, view.y);
  if (e.key === "ArrowRight") moveTo(view.x + step, view.y);
  if (e.key === "ArrowUp") moveTo(view.x, view.y - step);
  if (e.key === "ArrowDown") moveTo(view.x, view.y + step);
  if (e.key === "+" || e.key === "=") zoomAt(innerWidth / 2, innerHeight / 2, 1.3);
  if (e.key === "-") zoomAt(innerWidth / 2, innerHeight / 2, 1 / 1.3);
});
addEventListener("keyup", (e) => {
  if (e.code === "Space") { space = false; board.classList.remove("pan"); }
});

const pointers = new Map<number, { x: number; y: number }>();
let mode: "paint" | "pan" | null = null;
board.oncontextmenu = (e) => e.preventDefault();
board.onpointerdown = (e) => {
  board.setPointerCapture(e.pointerId);
  pointers.set(e.pointerId, { x: e.clientX, y: e.clientY });
  mode = space || e.button !== 0 || pointers.size > 1 ? "pan" : "paint";
  if (mode === "paint") { const p = toWorld(e.clientX, e.clientY); paint(p.x, p.y); }
};
board.onpointermove = (e) => {
  const from = pointers.get(e.pointerId);
  if (!from) return;
  const to = { x: e.clientX, y: e.clientY };
  if (mode === "paint") {
    // Fill the gap between two pointer events so fast strokes stay solid.
    const a = toWorld(from.x, from.y), b = toWorld(to.x, to.y);
    const n = Math.max(Math.abs(b.x - a.x), Math.abs(b.y - a.y));
    for (let i = 1; i <= n; i++) {
      paint(Math.round(a.x + ((b.x - a.x) * i) / n), Math.round(a.y + ((b.y - a.y) * i) / n));
    }
  } else if (pointers.size === 1) {
    moveTo(view.x - (to.x - from.x) / view.zoom, view.y - (to.y - from.y) / view.zoom);
  } else {
    const other = [...pointers].find(([id]) => id !== e.pointerId)![1];
    const gap = (p: { x: number; y: number }) => Math.hypot(p.x - other.x, p.y - other.y) || 1;
    zoomAt((to.x + other.x) / 2, (to.y + other.y) / 2, gap(to) / gap(from));
    moveTo(view.x - (to.x - from.x) / 2 / view.zoom, view.y - (to.y - from.y) / 2 / view.zoom);
  }
  pointers.set(e.pointerId, to);
};
board.onpointerup = board.onpointercancel = (e) => {
  pointers.delete(e.pointerId);
  if (!pointers.size) mode = null;
};
board.addEventListener("wheel", (e) => {
  e.preventDefault();
  zoomAt(e.clientX, e.clientY, Math.exp(-e.deltaY * (e.ctrlKey ? 0.01 : 0.002)));
}, { passive: false });
map.onclick = (e) => {
  moveTo((e.offsetX / map.clientWidth) * SIZE, (e.offsetY / map.clientHeight) * SIZE);
  if (view.zoom < 4) view.zoom = 4;
};

// --- Drawing ---
function draw() {
  const d = dpr(), z = view.zoom;
  const left = innerWidth / 2 - view.x * z, top = innerHeight / 2 - view.y * z;
  ctx.setTransform(d, 0, 0, d, 0, 0);
  ctx.fillStyle = "#1c1030";
  ctx.fillRect(0, 0, innerWidth, innerHeight);
  ctx.imageSmoothingEnabled = z < 1;
  ctx.drawImage(world, left, top, SIZE * z, SIZE * z);
  if (z >= 10) {
    const a = toWorld(0, 0), b = toWorld(innerWidth, innerHeight);
    ctx.strokeStyle = "#1c103055";
    ctx.beginPath();
    for (let x = Math.max(0, a.x); x <= Math.min(SIZE, b.x + 1); x++) {
      ctx.moveTo(left + x * z, Math.max(0, top));
      ctx.lineTo(left + x * z, Math.min(innerHeight, top + SIZE * z));
    }
    for (let y = Math.max(0, a.y); y <= Math.min(SIZE, b.y + 1); y++) {
      ctx.moveTo(Math.max(0, left), top + y * z);
      ctx.lineTo(Math.min(innerWidth, left + SIZE * z), top + y * z);
    }
    ctx.stroke();
  }
  mapCtx.drawImage(world, 0, 0, map.width, map.height);
  const s = map.width / SIZE;
  mapCtx.strokeStyle = "#fff4e6";
  mapCtx.lineWidth = 2;
  mapCtx.strokeRect((view.x - innerWidth / 2 / z) * s, (view.y - innerHeight / 2 / z) * s, (innerWidth / z) * s, (innerHeight / z) * s);

  const best = Math.max(1, ...counts.slice(1));
  rows.forEach((r, i) => {
    r.value.textContent = counts[i + 1].toLocaleString();
    r.bar.style.width = `${(counts[i + 1] / best) * 100}%`;
  });
}

let last = performance.now();
function frame(now: number) {
  ink = Math.min(INK_MAX, ink + ((now - last) / 1000) * INK_PER_SEC);
  last = now;
  $("inkbar").style.width = `${(ink / INK_MAX) * 100}%`;
  $("inktext").textContent = `Ink ${Math.floor(ink)}`;
  $("ink").classList.toggle("dry", ink < 1);
  if (dirty) { dirty = false; draw(); }
  requestAnimationFrame(frame);
}
requestAnimationFrame(frame);
