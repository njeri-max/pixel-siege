type Server = {
  service: string; name: string; up: number; slow?: number; fail?: number;
  facts?: { chunks?: number; players?: number; saved?: number; fast?: number; bad?: number; shop?: string; bots?: number };
};
type Fleet = { servers: Server[]; owners: string[] };

const $ = <T extends HTMLElement>(id: string) => document.getElementById(id) as T;
const DOWN_FOR = 12, FAULT_FOR = 20;

const GROUPS = [
  { service: "gateway", title: "Gateways", about: "Hold the players' connections.", plural: true, faults: ["crash"] },
  { service: "canvas", title: "Canvas nodes", about: "Each looks after part of the canvas.", plural: true, faults: ["crash", "slow", "fail"] },
  { service: "shop", title: "Shop", about: "Coins, bombs and shields.", plural: false, faults: ["crash", "slow", "fail"] },
  { service: "historian", title: "Historian", about: "The timelapse and the commentary.", plural: false, faults: ["crash"] },
  { service: "scores", title: "Leaderboard", about: "Counts pixels from the event log.", plural: false, faults: ["crash"] },
];
const FAULTS: Record<string, { label: string; amount: number; seconds: number; said: string }> = {
  crash: { label: "Crash", amount: 0, seconds: DOWN_FOR, said: "told to crash" },
  slow: { label: "Slow", amount: 700, seconds: FAULT_FOR, said: "made 700 ms slower" },
  fail: { label: "Fail", amount: 50, seconds: FAULT_FOR, said: "made to fail half the time" },
  heal: { label: "Heal", amount: 0, seconds: 0, said: "healed" },
};

// A canvas node keeps its letter and colour for as long as this page is open, also
// while it is dead.
const HUES = ["#338ced", "#e76624", "#00a888", "#d28e05", "#e24d8b", "#0aac23", "#9887ef", "#eb6263"];
const labels = new Map<string, { letter: string; color: string }>();
function label(name: string) {
  let l = labels.get(name);
  if (!l) {
    const n = labels.size;
    l = { letter: String.fromCharCode(65 + (n % 26)), color: HUES[n] ?? "#9c9c9c" };
    labels.set(name, l);
  }
  return l;
}
const title = (s: { service: string; name: string }) =>
  s.service === "canvas" ? `Canvas ${label(s.name).letter}` : s.service === "gateway" ? `Gateway ${s.name.slice(0, 4)}` : s.service === "shop" ? "Shop" : "Leaderboard";

function say(text: string) {
  const li = document.createElement("li"), t = document.createElement("time");
  t.textContent = new Date().toLocaleTimeString([], { hour12: false });
  li.append(t, text);
  $("events").prepend(li);
  while ($("events").children.length > 60) $("events").lastChild!.remove();
}

async function order(service: string, name: string, what: string, amount: number, seconds: number) {
  const res = await fetch("/api/chaos", {
    method: "POST", headers: { "Content-Type": "application/json", "X-Control-Room": "yes" },
    body: JSON.stringify({ service, name, do: what, amount, seconds }),
  }).catch(() => null);
  if (!res?.ok) say(`That order didn't get through${res ? `: ${(await res.text()).trim()}` : ""}`);
  return !!res?.ok;
}

// --- Chunks ---
const cells = Array.from({ length: 64 }, () => $("chunks").appendChild(document.createElement("i")));
let orphaned = false;
function showChunks(owners: string[]) {
  const alone = owners.filter((o) => !o).length;
  owners.forEach((o, i) => {
    const l = o ? label(o) : null;
    cells[i].className = l ? "" : "none";
    cells[i].textContent = l?.letter ?? "";
    if (l) cells[i].style.setProperty("--c", l.color);
  });
  $("orphans").textContent = alone ? `${alone} chunks have no server. Painting there is refused until another node takes over.` : "Every chunk has a server.";
  if (alone && !orphaned) say(`${alone} chunks lost their server`);
  if (!alone && orphaned) say("Every chunk has a server again");
  orphaned = alone > 0;
}

// --- Servers ---
type Row = { el: HTMLElement; info: HTMLElement; server: Server; seen: number; down: boolean; buttons: Record<string, HTMLButtonElement> };
const rows = new Map<string, Row>();
const lists = new Map(GROUPS.map((g) => {
  const box = document.createElement("div"), h = document.createElement("h2"), p = document.createElement("p"), list = document.createElement("div");
  box.className = "group";
  h.textContent = g.title;
  p.textContent = g.about;
  box.append(h, p, list);
  $("servers").append(box);
  return [g.service, list];
}));

function addRow(s: Server): Row {
  const el = document.createElement("div"), badge = document.createElement("span"), text = document.createElement("div"), info = document.createElement("small"), acts = document.createElement("div");
  el.className = "server";
  badge.className = "badge";
  acts.className = "row";
  if (s.service === "canvas") { badge.textContent = label(s.name).letter; badge.style.setProperty("--c", label(s.name).color); }
  else { badge.classList.add("plain"); badge.textContent = title(s)[0]; }
  text.append(title(s), info);
  const buttons: Row["buttons"] = {};
  for (const f of [...GROUPS.find((g) => g.service === s.service)!.faults, "heal"]) {
    const b = document.createElement("button"), d = FAULTS[f];
    b.textContent = d.label;
    b.setAttribute("aria-label", `${d.label} ${title(s)}`);
    b.onclick = async () => { if (await order(s.service, s.name, f, d.amount, d.seconds)) say(`${title(s)} ${d.said}`); };
    if (f !== "heal" || s.service === "canvas" || s.service === "shop") acts.append(b);
    buttons[f] = b;
  }
  el.append(badge, text, acts);
  lists.get(s.service)!.append(el);
  say(`${title(s)} is here`);
  return { el, info, server: s, seen: 0, down: false, buttons };
}

function showServers(servers: Server[], now: number) {
  for (const s of servers) {
    if (!lists.has(s.service)) continue;
    const key = `${s.service}:${s.name}`;
    let r = rows.get(key);
    if (!r) rows.set(key, (r = addRow(s)));
    if (r.down) say(`${title(s)} is back`);
    if (r.server.facts?.shop && s.facts?.shop !== r.server.facts.shop) {
      const said: Record<string, string> = { open: "stopped asking the shop, it keeps failing", trying: "checks if the shop works again", closed: "trusts the shop again" };
      say(`${title(s)} ${said[s.facts?.shop ?? ""] ?? ""}`);
    }
    Object.assign(r, { server: s, seen: now, down: false });
  }
  for (const [key, r] of rows) {
    const s = r.server;
    if (!r.down && now - r.seen > 1200) { r.down = true; say(`${title(s)} is gone`); }
    if (r.down && now - r.seen > 60_000) { r.el.remove(); rows.delete(key); continue; }
    const bits: string[] = [];
    if (r.down) bits.push(`gone for ${Math.round((now - r.seen) / 1000)} s`);
    else {
      if (s.facts?.chunks !== undefined) bits.push(`${s.facts.chunks} chunks`);
      if (s.facts?.players !== undefined) bits.push(`${s.facts.players} players`);
      if (s.slow) bits.push(`${s.slow} ms slower`);
      if (s.fail) bits.push(`failing ${s.fail}%`);
      if (s.facts?.shop && s.facts.shop !== "closed") bits.push("not asking the shop");
      bits.push(`up ${s.up < 120 ? `${s.up} s` : `${Math.round(s.up / 60)} min`}`);
    }
    r.info.textContent = bits.join(" · ");
    r.el.className = `server${r.down ? " down" : s.slow || s.fail || s.facts?.shop === "open" ? " sick" : ""}`;
    for (const [f, b] of Object.entries(r.buttons)) b.disabled = r.down || (f === "heal" && !s.slow && !s.fail);
  }
}

// --- Numbers. Each gateway counts since it started; we add up what is new. ---
type Counts = { saved: number; fast: number; bad: number };
const before = new Map<string, Counts>();
let history: (Counts & { at: number; span: number })[] = [], last = 0;
function showNumbers(servers: Server[], now: number) {
  const sum = { saved: 0, fast: 0, bad: 0 };
  let players = 0;
  for (const { name, service, facts } of servers) {
    if (service === "swarm") $("botcount").textContent = facts?.bots ? `${facts.bots.toLocaleString()} bots playing` : "";
    if (service !== "gateway") continue;
    players += facts?.players ?? 0;
    const c: Counts = { saved: facts?.saved ?? 0, fast: facts?.fast ?? 0, bad: facts?.bad ?? 0 };
    const b = before.get(name);
    if (b) for (const k of ["saved", "fast", "bad"] as const) sum[k] += c[k] >= b[k] ? c[k] - b[k] : c[k]; // it restarted
    before.set(name, c);
  }
  if (last) history.push({ ...sum, at: now, span: (now - last) / 1000 });
  last = now;
  history = history.filter((h) => now - h.at < 120_000);
  const over = (ms: number) => history.filter((h) => now - h.at < ms).reduce((a, h) => ({ saved: a.saved + h.saved, fast: a.fast + h.fast, bad: a.bad + h.bad, span: a.span + h.span }), { saved: 0, fast: 0, bad: 0, span: 0 });
  const a = over(3000), k = over(10_000);
  $("rate").textContent = a.span ? Math.round(a.saved / a.span).toLocaleString() : "–";
  $("bad").textContent = a.span ? Math.round(a.bad / a.span).toLocaleString() : "–";
  $("kept").textContent = k.saved + k.bad ? `${((100 * k.fast) / (k.saved + k.bad)).toFixed(1)}%` : "–";
  $("players").textContent = players.toLocaleString();
  graph(now);
}
function graph(now: number) {
  const c = $<HTMLCanvasElement>("graph"), d = devicePixelRatio || 1, w = c.clientWidth, h = 64;
  c.width = w * d; c.height = h * d;
  const g = c.getContext("2d")!;
  g.scale(d, d);
  const smooth = history.map((_, i) => {
    const part = history.slice(Math.max(0, i - 2), i + 1), span = part.reduce((a, p) => a + p.span, 0);
    return { at: history[i].at, saved: part.reduce((a, p) => a + p.saved, 0) / span, bad: part.reduce((a, p) => a + p.bad, 0) / span };
  });
  const top = Math.max(10, ...smooth.map((p) => Math.max(p.saved, p.bad)));
  g.strokeStyle = "#43296f";
  g.strokeRect(0, h - 1, w, 0);
  g.fillStyle = "#cdbbe8";
  g.font = "600 11px system-ui";
  g.fillText(Math.round(top).toLocaleString(), 0, 10);
  for (const [key, color] of [["saved", "#338ced"], ["bad", "#e76624"]] as const) {
    g.beginPath();
    smooth.forEach((p) => g.lineTo(w - ((now - p.at) / 120_000) * w, h - 2 - (p[key] / top) * (h - 14)));
    g.strokeStyle = color; g.lineWidth = 2; g.lineJoin = "round";
    g.stroke();
  }
}

document.querySelectorAll<HTMLButtonElement>("#bots button").forEach((b) => {
  const n = Number(b.dataset.n);
  b.onclick = async () => { if (await order("swarm", "swarm", "bots", n, 60)) say(n ? `${n.toLocaleString()} bots are coming, for a minute` : "The bots go home"); };
});

let lost = false;
async function look() {
  try {
    const res = await fetch("/api/fleet", { signal: AbortSignal.timeout(2000) });
    if (!res.ok) throw new Error(String(res.status));
    const f: Fleet = await res.json(), now = performance.now();
    if (lost) say("Connected again");
    lost = false;
    showServers(f.servers, now);
    showChunks(f.owners);
    showNumbers(f.servers, now);
  } catch {
    if (!lost) say("Lost sight of the servers, trying again");
    lost = true;
  }
  setTimeout(look, 700);
}
look();
export {};
