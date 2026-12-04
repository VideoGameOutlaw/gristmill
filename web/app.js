'use strict';
// The page drives the real store through functions the WebAssembly module
// registers on window (gmInit, gmPut, gmGet, gmState, gmToggle, gmWipe,
// gmFlip, gmScrub, gmCoeff).

const $ = (id) => document.getElementById(id);
const COLORS = ['#3f6f8a', '#8a3f5d', '#4f7a3a', '#a0662a', '#5b4f99', '#2f7f7a', '#9a3f2f', '#6b6b2f', '#3f4f8a', '#7a3f8a', '#2f6a4f', '#8a6a3f'];
let st = null;
let selected = null;

function status(msg, bad) {
  const s = $('status');
  s.textContent = msg;
  s.classList.toggle('bad-text', !!bad);
}

function parse(r) {
  const v = JSON.parse(r);
  if (v && v.error) throw new Error(v.error);
  return v;
}

function fillSelect(id, from, to, value) {
  const s = $(id);
  s.innerHTML = '';
  for (let i = from; i <= to; i++) {
    const o = document.createElement('option');
    o.value = o.textContent = String(i);
    s.append(o);
  }
  s.value = String(value);
}

function shape() {
  return { k: +$('k').value, m: +$('m').value, n: +$('n').value };
}

function fixDrives() {
  const { k, m } = shape();
  const n = Math.max(+$('n').value || 0, k + m);
  fillSelect('n', k + m, Math.min(12, k + m + 4), Math.min(12, n));
}

function reset() {
  const { k, m, n } = shape();
  st = parse(gmInit(k, m, n));
  selected = null;
  $('readout').textContent = '';
  render();
  status(`An empty mill: ${k}+${m} on ${n} drives. Any ${m} drives may fail.`);
}

function drawWheel() {
  const c = $('wheel'), g = c.getContext('2d');
  const w = c.width, cx = w / 2, cy = w / 2, R = w * 0.42;
  g.clearRect(0, 0, w, w);
  g.fillStyle = '#3f6f8a';
  g.fillRect(0, w * 0.78, w, w * 0.22);
  g.strokeStyle = '#7a4f2b';
  g.lineWidth = 6;
  g.beginPath(); g.arc(cx, cy, R, 0, Math.PI * 2); g.stroke();
  g.lineWidth = 3;
  for (let i = 0; i < 12; i++) {
    const a = (i / 12) * Math.PI * 2;
    g.beginPath(); g.moveTo(cx, cy); g.lineTo(cx + Math.cos(a) * R, cy + Math.sin(a) * R); g.stroke();
    g.fillStyle = '#5e3b1f';
    g.save(); g.translate(cx + Math.cos(a) * R, cy + Math.sin(a) * R); g.rotate(a);
    g.fillRect(-4, -10, 8, 20); g.restore();
  }
  g.fillStyle = '#7a4f2b';
  g.beginPath(); g.arc(cx, cy, 10, 0, Math.PI * 2); g.fill();
}

function drawStone() {
  const c = $('stone'), g = c.getContext('2d');
  const w = c.width, cx = w / 2, cy = w / 2, R = w * 0.44;
  g.clearRect(0, 0, w, w);
  // The stone and its furrows.
  g.fillStyle = '#cfc6b8';
  g.beginPath(); g.arc(cx, cy, R, 0, Math.PI * 2); g.fill();
  g.strokeStyle = '#a89f90';
  g.lineWidth = 1;
  for (let i = 0; i < 16; i++) {
    const a = (i / 16) * Math.PI * 2;
    g.beginPath(); g.moveTo(cx + Math.cos(a) * R * 0.2, cy + Math.sin(a) * R * 0.2);
    g.lineTo(cx + Math.cos(a + 0.35) * R * 0.95, cy + Math.sin(a + 0.35) * R * 0.95); g.stroke();
  }
  g.fillStyle = '#8f8778';
  g.beginPath(); g.arc(cx, cy, R * 0.12, 0, Math.PI * 2); g.fill();
  // Ring points: one notch per virtual node, coloured by drive.
  st.ring.forEach((p, i) => {
    const a = p * Math.PI * 2 - Math.PI / 2;
    g.strokeStyle = COLORS[st.ringDrive[i] % COLORS.length];
    g.lineWidth = 2;
    g.beginPath(); g.moveTo(cx + Math.cos(a) * R * 0.86, cy + Math.sin(a) * R * 0.86);
    g.lineTo(cx + Math.cos(a) * R, cy + Math.sin(a) * R); g.stroke();
  });
  // Objects: a grain on the rim.
  for (const o of st.objects) {
    const a = o.hash * Math.PI * 2 - Math.PI / 2;
    const sel = o.key === selected;
    g.fillStyle = sel ? '#b23a2a' : '#d7a84a';
    g.strokeStyle = '#3b2a1a';
    g.lineWidth = 1;
    g.beginPath(); g.arc(cx + Math.cos(a) * R * 0.75, cy + Math.sin(a) * R * 0.75, sel ? 8 : 5, 0, Math.PI * 2); g.fill(); g.stroke();
  }
}

function sackState(o, shard) {
  const s = o.shards[shard];
  if (s.Meta === 'offline') return 'lost';
  if (s.Meta !== 'ok' || !s.Blocks) return 'lost';
  return s.Blocks.flat().every(Boolean) ? 'ok' : 'rot';
}

function render() {
  drawStone();
  const box = $('drives');
  box.innerHTML = '';
  const { k } = shape();
  st.drives.forEach((d, di) => {
    const el = document.createElement('div');
    el.className = 'drive' + (d.offline ? ' off' : '');
    const h = document.createElement('h3');
    const sw = document.createElement('span');
    sw.className = 'swatch';
    sw.style.background = COLORS[di % COLORS.length];
    h.append(sw, document.createTextNode(d.id + (d.offline ? ' (out)' : '')));
    const sacks = document.createElement('div');
    sacks.className = 'sacks';
    st.objects.forEach((o, oi) => {
      const shard = o.dist.indexOf(di);
      if (shard < 0) return;
      const s = document.createElement('span');
      const state = sackState(o, shard);
      s.className = 'sack' + (shard >= k ? ' parity' : '') + (state === 'rot' ? ' rot' : '') + (state === 'lost' ? ' lost' : '');
      s.textContent = String.fromCharCode(65 + (oi % 26)) + shard;
      s.title = `${o.key}: shard ${shard} (${shard < k ? 'data' : 'parity'}), ${state}`;
      sacks.append(s);
    });
    const acts = document.createElement('div');
    acts.className = 'acts';
    const btn = (label, aria, fn) => {
      const b = document.createElement('button');
      b.type = 'button'; b.className = 'small'; b.textContent = label;
      b.setAttribute('aria-label', aria);
      b.addEventListener('click', fn);
      acts.append(b);
    };
    btn(d.offline ? 'Restore' : 'Knock out', `${d.offline ? 'Restore' : 'Knock out'} ${d.id}`, () => {
      st = parse(gmToggle(di)); render();
      status(`${d.id} ${d.offline ? 'is back, with whatever it held' : 'is out'}.`);
    });
    btn('Replace', `Replace ${d.id} with an empty drive`, () => {
      st = parse(gmWipe(di)); render();
      status(`${d.id} replaced with an empty drive. Scrub to refill it.`);
    });
    btn('Flip a bit', `Flip a bit on ${d.id}`, () => {
      const r = parse(gmFlip(di));
      st = parse(gmState()); render();
      status(r.path ? `Flipped one bit in ${r.path.replace(/^mill\//, '')} on ${d.id}.` : `${d.id} holds no sacks to damage.`, !r.path);
    });
    el.append(h, sacks, acts);
    box.append(el);
  });
  renderObjects();
}

function renderObjects() {
  const box = $('objects');
  box.innerHTML = '';
  const { k } = shape();
  if (!st.objects.length) {
    box.textContent = 'No objects yet.';
    return;
  }
  st.objects.forEach((o, oi) => {
    const el = document.createElement('div');
    el.className = 'obj';
    const h = document.createElement('h3');
    h.textContent = `${String.fromCharCode(65 + (oi % 26))}: ${o.key} — ${o.size} bytes, ${o.blocks} stripe${o.blocks === 1 ? '' : 's'}, ETag ${o.etag.slice(0, 10)}…${o.readable ? '' : ' (not enough agreeing drives)'}`;
    const grid = document.createElement('div');
    grid.className = 'grid';
    grid.setAttribute('role', 'img');
    grid.setAttribute('aria-label', `Shard map of ${o.key}`);
    grid.style.gridTemplateColumns = `repeat(${Math.max(1, o.blocks)}, minmax(10px, 1fr))`;
    o.shards.forEach((s, si) => {
      for (let b = 0; b < Math.max(1, o.blocks); b++) {
        const c = document.createElement('span');
        let cls = 'cell' + (si >= k ? ' p' : '');
        if (!s.Blocks || s.Meta !== 'ok') cls += ' gone';
        else if (!s.Blocks[0][b]) cls += ' bad';
        c.className = cls;
        grid.append(c);
      }
    });
    const b = document.createElement('button');
    b.type = 'button'; b.className = 'small';
    b.textContent = 'Read it back';
    b.setAttribute('aria-label', `Read ${o.key} back`);
    b.addEventListener('click', () => readBack(o.key));
    h.addEventListener('click', () => { selected = o.key; drawStone(); });
    el.append(h, grid, b);
    box.append(el);
  });
}

function readBack(key) {
  selected = key;
  drawStone();
  const out = $('readout');
  out.innerHTML = '';
  let r;
  try {
    r = parse(gmGet(key));
  } catch (e) {
    status(`Reading ${key} failed cleanly: ${e.message}. Restore drives or scrub, then try again.`, true);
    return;
  }
  const bytes = window.gmLastRead;
  if (r.type.startsWith('image/')) {
    const img = document.createElement('img');
    img.alt = `${key} as read back`;
    img.src = URL.createObjectURL(new Blob([bytes], { type: r.type }));
    out.append(img);
  } else {
    const pre = document.createElement('pre');
    pre.textContent = new TextDecoder().decode(bytes);
    out.append(pre);
  }
  status(`Read ${key}: ${r.size} bytes intact${r.bad ? `, after skipping ${r.bad} damaged or missing shard${r.bad === 1 ? '' : 's'}` : ''}.`);
}

function renderCoeff() {
  const rows = JSON.parse(gmCoeff());
  const t = $('coeff');
  t.innerHTML = '';
  const head = document.createElement('tr');
  head.append(document.createElement('th'));
  rows[0].forEach((_, j) => { const th = document.createElement('th'); th.textContent = `d${j}`; head.append(th); });
  t.append(head);
  rows.forEach((row, i) => {
    const tr = document.createElement('tr');
    const th = document.createElement('th'); th.textContent = `p${i}`; tr.append(th);
    row.forEach((v) => { const td = document.createElement('td'); td.textContent = '0x' + v.toString(16).padStart(2, '0'); tr.append(td); });
    t.append(tr);
  });
}

function store(name, bytes, type) {
  if (!name.trim()) { status('Give the object a name.', true); return; }
  try {
    st = parse(gmPut(name, bytes, type));
  } catch (e) {
    status(`Storing ${name} failed: ${e.message}. Too many drives are out to reach the write quorum.`, true);
    return;
  }
  selected = name;
  render();
  status(`Stored ${name}: ${bytes.length} bytes ground into ${shape().k}+${shape().m} sacks.`);
}

async function boot() {
  drawWheel();
  fillSelect('k', 2, 8, 4);
  fillSelect('m', 1, 4, 2);
  fixDrives();
  $('n').value = '8';
  const go = new Go();
  const res = await WebAssembly.instantiateStreaming(fetch('gristmill.wasm'), go.importObject);
  go.run(res.instance);
  reset();
  renderCoeff();
  store($('name').value, new TextEncoder().encode($('text').value), 'text/plain; charset=utf-8');
  for (const id of ['k', 'm']) $(id).addEventListener('change', () => { fixDrives(); reset(); renderCoeff(); });
  $('n').addEventListener('change', reset);
  $('reset').addEventListener('click', () => { reset(); renderCoeff(); });
  $('put').addEventListener('click', () => store($('name').value, new TextEncoder().encode($('text').value), 'text/plain; charset=utf-8'));
  $('file').addEventListener('change', async (e) => {
    const f = e.target.files[0];
    if (!f) return;
    if (f.size > 256 * 1024) { status('Images up to 256 KB, please: the page keeps everything in memory.', true); return; }
    store('images/' + f.name, new Uint8Array(await f.arrayBuffer()), f.type || 'application/octet-stream');
  });
  $('scrub').addEventListener('click', () => {
    const r = JSON.parse(gmScrub());
    st = parse(gmState());
    render();
    status(`Scrubbed ${r.objects} object${r.objects === 1 ? '' : 's'}: ${r.repaired} shard${r.repaired === 1 ? '' : 's'} rebuilt${r.failed ? `, ${r.failed} could not be healed (too many drives out)` : ''}.`, r.failed > 0);
  });
  document.documentElement.setAttribute('data-ready', 'yes');
}

boot().catch((e) => status('The mill would not start: ' + e.message, true));
