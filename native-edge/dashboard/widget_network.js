// Network Scanner > L2 / LAN: the client-authoritative L2 admin view (devices, DHCP, ARP and conflicts, flows, the
// userspace stack, capture, events and the segment). Read-only for now: the reservation and policy buttons are shown
// disabled. It polls /api/l2/* and /api/stack/* every 2 s while it is visible, never with two requests in flight.
// Every MAC, name, vendor and reason comes from the network and is hostile: it is only ever written with textContent.
(function () {
'use strict';
const POLL_MS = 2000, TIMEOUT_MS = 5000;
const css = document.createElement('style');
css.textContent = [
  '.l2{--l2-line:#e1e5eb;--l2-soft:#f6f8fb;--l2-mut:#6b7480;--l2-ok:#00875a;--l2-warn:#a8651b;--l2-bad:#c0392b;--l2-acc:#2f6fdf;--l2-surf:#fff;--l2-bar:#dfe4ea;font-size:12px;line-height:1.45;font-variant-numeric:tabular-nums}',
  'html[data-theme=dark] .l2{--l2-line:#2f343d;--l2-soft:#1b1e24;--l2-mut:#98a1ad;--l2-ok:#3ecf8e;--l2-warn:#f0b34a;--l2-bad:#ff7a6e;--l2-acc:#8fb0ff;--l2-surf:#1a1d23;--l2-bar:#2f343d}',
  '.l2 [hidden],.l2[hidden]{display:none!important}.l2 *{box-sizing:border-box}.l2-key{display:flex;gap:14px;flex-wrap:wrap}.l2-key i{display:inline-block;width:10px;height:10px;border-radius:2px;margin-right:5px;border:1px solid var(--l2-mut)}.l2-key .r{background:var(--l2-acc);border-color:var(--l2-acc)}.l2-key .d{background:var(--l2-ok);border-color:var(--l2-ok)}',
  '.l2-views{display:flex;gap:2px;flex-wrap:wrap;border-bottom:1px solid var(--l2-line);margin:0 0 8px}.l2-views button{border:0;border-bottom:2px solid transparent;border-radius:0;background:transparent;padding:7px 10px;font-size:12px}.l2-views button[aria-selected=true]{border-bottom-color:var(--l2-acc);color:var(--l2-acc);font-weight:600}.l2-views .l2-meta{margin-left:auto;align-self:center;color:var(--l2-mut);white-space:nowrap;padding:0 4px}',
  '.l2-strip{display:flex;gap:8px;align-items:center;flex-wrap:wrap;margin:0 0 8px}.l2-strip .l2-chip{border:1px solid var(--l2-line);background:var(--l2-surf);border-radius:14px;padding:3px 10px;font-size:12px}.l2-strip .l2-chip[aria-pressed=true]{border-color:var(--l2-acc);color:var(--l2-acc)}.l2-strip input[type=search]{min-width:150px;flex:1 1 150px;max-width:300px;padding:5px 8px}.l2-strip select{padding:4px 10px}.l2-strip label{display:flex;gap:5px;align-items:center}.l2-toast{color:var(--l2-ok);min-width:56px}',
  '.l2-banner{border:1px solid var(--l2-warn);color:var(--l2-warn);border-radius:8px;padding:6px 10px;margin:0 0 8px}.l2-banner[hidden]{display:none}',
  '.l2-scroll{overflow-x:auto;border:1px solid var(--l2-line);border-radius:8px;margin:0 0 12px}.l2 table{width:100%;border-collapse:collapse;min-width:520px}.l2 th{padding:0;border-bottom:1px solid var(--l2-line);background:var(--l2-soft);font-weight:400;color:var(--l2-mut);white-space:nowrap}.l2 th>button{width:100%;text-align:left;border:0;border-radius:0;background:transparent;padding:6px 8px;color:inherit;font-size:11px}.l2 th[aria-sort] > button{color:inherit;font-weight:600}.l2 td{padding:5px 8px;border-bottom:1px solid var(--l2-line);vertical-align:middle;white-space:nowrap}.l2 tr:nth-child(even){background:transparent}.l2 tbody tr:last-child td{border-bottom:0}.l2 td.num{text-align:right}.l2 th.l2-numh>button{text-align:right}.l2 td.wrap{white-space:normal;min-width:120px}',
  '.l2 tr[aria-selected=true]{background:var(--l2-soft);box-shadow:inset 3px 0 0 var(--l2-acc)}.l2 tbody tr.l2-row{cursor:pointer}.l2 tbody tr.l2-row:hover{background:var(--l2-soft)}.l2 tr:focus-visible,.l2 button:focus-visible,.l2 input:focus-visible,.l2 select:focus-visible{outline:2px solid var(--l2-acc);outline-offset:-2px}',
  '.l2-copy{border:0;background:transparent;padding:0 2px;border-radius:4px;font:inherit;cursor:copy}.l2-copy:hover{background:var(--l2-soft);text-decoration:underline dotted}',
  '.l2-mono{font-family:Consolas,"Cascadia Mono",monospace;font-size:11.5px}.l2-mut{color:var(--l2-mut)}.l2-ok{color:var(--l2-ok)}.l2-warn{color:var(--l2-warn)}.l2-bad{color:var(--l2-bad)}.l2-hot{color:var(--l2-bad);font-weight:700}',
  '.l2-state{display:inline-flex;gap:5px;align-items:center}.l2-badge{display:inline-block;border:1px solid var(--l2-line);border-radius:10px;padding:0 7px;font-size:11px;margin-right:4px}.l2-badge.warn{border-color:var(--l2-warn);color:var(--l2-warn)}.l2-badge.bad{border-color:var(--l2-bad);color:var(--l2-bad)}.l2-badge.ok{border-color:var(--l2-ok);color:var(--l2-ok)}',
  '.l2-tbar{display:inline-flex;width:60px;height:6px;border-radius:3px;background:var(--l2-bar);overflow:hidden;vertical-align:middle;margin-right:6px}.l2-tbar i{display:block;height:100%}.l2-tbar i:first-child{background:var(--l2-acc)}.l2-tbar i:last-child{background:var(--l2-ok)}',
  '.l2-pool{display:flex;height:16px;border-radius:8px;overflow:hidden;background:var(--l2-bar);margin:6px 0}.l2-pool i{display:block;height:100%}.l2-pool .r{background:var(--l2-acc)}.l2-pool .d{background:var(--l2-ok)}',
  '.l2-sec{border:1px solid var(--l2-line);border-radius:8px;padding:10px 12px;margin:0 0 12px;background:var(--l2-surf)}.l2-sec h3{margin:0 0 6px;font-size:13px;display:flex;gap:8px;align-items:center;flex-wrap:wrap}.l2-sec h3 small{font-weight:400;color:var(--l2-mut)}.l2 p{margin:4px 0}',
  '.l2-grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(280px,1fr));gap:12px}.l2-grid>.l2-sec{margin:0}.l2-kv{display:grid;grid-template-columns:minmax(90px,max-content) 1fr;gap:2px 12px;margin:0}.l2-kv dt{color:var(--l2-mut)}.l2-kv dd{margin:0;overflow-wrap:anywhere}',
  '.l2-empty{border:1px dashed var(--l2-line);border-radius:8px;padding:16px;color:var(--l2-mut);text-align:center;margin:0 0 12px}.l2-empty b{display:block;color:inherit;margin-bottom:4px}',
  '.l2-tip{display:inline-block}.l2-drawer-bg{position:fixed;inset:0;background:#0005;z-index:60}.l2-drawer-bg[hidden]{display:none}',
  '.l2-drawer{position:fixed;top:0;right:0;bottom:0;width:min(440px,100vw);overflow:auto;background:var(--l2-surf);border-left:1px solid var(--l2-line);box-shadow:-8px 0 30px #0004;z-index:61;padding:14px;color:inherit;font-size:12px}.l2-drawer:focus{outline:none}.l2-dh{display:flex;gap:8px;align-items:flex-start;margin:0 0 10px}.l2-dh h2{flex:1;margin:0;font-size:16px;overflow-wrap:anywhere}.l2-acts{display:flex;gap:6px;flex-wrap:wrap}',
  '.l2-sr{position:absolute;width:1px;height:1px;overflow:hidden;clip:rect(0 0 0 0);white-space:nowrap}.l2-wide{grid-template-columns:repeat(auto-fill,minmax(min(100%,520px),1fr))}.l2-grp{margin:0 0 8px}.l2-grp>summary{cursor:pointer;padding:5px 2px;font-weight:600;color:var(--l2-mut)}.l2-grp>summary:focus-visible{outline:2px solid var(--l2-acc);outline-offset:2px}.l2-badge:empty{display:none}',
  '@media(max-width:600px){.l2 .l2-opt{display:none}.l2-views .l2-meta{width:100%;margin:0}}',
  '@media(prefers-reduced-motion:no-preference){.l2-drawer{animation:l2in .16s ease-out}@keyframes l2in{from{transform:translateX(24px);opacity:0}}}'
].join('');
document.head.append(css);

// ---------- helpers ----------
function h(tag, cls, text, attrs) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text != null && text !== '') e.textContent = String(text);
  if (attrs) for (const k in attrs) if (attrs[k] != null) e.setAttribute(k, attrs[k]);
  return e;
}
let skew = 0;
const nowS = () => Date.now() / 1000 + skew;
function rel(ts) {
  if (!ts) return '—';
  const d = Math.max(0, nowS() - ts);
  if (d < 2) return 'now';
  if (d < 60) return Math.floor(d) + ' s ago';
  if (d < 3600) return Math.floor(d / 60) + ' min ago';
  if (d < 86400) return Math.floor(d / 3600) + ' h ago';
  return Math.floor(d / 86400) + ' d ago';
}
function cd(ts) {
  if (!ts) return '—';
  const d = Math.floor(ts - nowS());
  if (d <= 0) return 'expired';
  if (d < 60) return d + ' s';
  if (d < 3600) return Math.floor(d / 60) + ' m ' + String(d % 60).padStart(2, '0') + ' s';
  return Math.floor(d / 3600) + ' h ' + String(Math.floor(d % 3600 / 60)).padStart(2, '0') + ' m';
}
function age(sec) { sec = Number(sec); if (!isFinite(sec) || sec < 0) return '—'; if (sec < 60) return Math.floor(sec) + ' s'; if (sec < 3600) return Math.floor(sec / 60) + ' min'; if (sec < 86400) return Math.floor(sec / 3600) + ' h'; return Math.floor(sec / 86400) + ' d'; }
function nbytes(n) { n = Number(n) || 0; const u = ['B', 'KB', 'MB', 'GB', 'TB']; let i = 0; while (n >= 1024 && i < 4) { n /= 1024; i++; } return (i ? n.toFixed(n < 10 ? 2 : 1) : String(Math.round(n))) + ' ' + u[i]; }
const num = n => (Number(n) || 0).toLocaleString();
function tspan(ts, mode) {
  const s = h('span', null, mode === 'cd' ? cd(ts) : rel(ts), { 'data-ts': ts || '', 'data-mode': mode || 'rel' });
  if (ts) s.title = new Date(ts * 1000).toLocaleString();
  return s;
}
let toastTimer = 0, toastEl = null;
function toast(msg) { if (!toastEl) return; toastEl.textContent = msg; clearTimeout(toastTimer); toastTimer = setTimeout(() => { toastEl.textContent = ''; }, 1400); }
function copy(text) {
  const done = () => toast('Copied ' + text);
  const fallback = () => { const ta = h('textarea'); ta.value = text; ta.style.cssText = 'position:fixed;opacity:0'; document.body.append(ta); ta.select(); try { document.execCommand('copy') && done(); } catch (e) { toast('Copy failed'); } ta.remove(); };
  if (navigator.clipboard && window.isSecureContext) navigator.clipboard.writeText(text).then(done, fallback); else fallback();
}
function copyBtn(text) {
  if (!text) return h('span', 'l2-mut', '—');
  const b = h('button', 'l2-copy l2-mono', text, { type: 'button', title: 'Click to copy', 'aria-label': 'Copy ' + text });
  b.onclick = e => { e.stopPropagation(); copy(text); };
  return b;
}
function stateEl(state) {
  const m = { online: ['●', 'l2-ok', 'Online'], idle: ['◐', 'l2-warn', 'Idle'], offline: ['○', 'l2-mut', 'Offline'] }[state] || ['?', 'l2-mut', state || 'Unknown'];
  const s = h('span', 'l2-state');
  s.append(h('span', m[1], m[0], { 'aria-hidden': 'true' }), h('span', null, m[2]));
  return s;
}
function okWord(ok, yes, no) { const s = h('span', 'l2-state'); s.append(h('span', ok ? 'l2-ok' : 'l2-bad', ok ? '●' : '○', { 'aria-hidden': 'true' }), h('span', null, ok ? yes : no)); return s; }
function kindLabel(k) { return ({ reserved: 'Reserved', dynamic: 'Dynamic', unknown: 'Unknown' })[k] || (k || 'Unknown'); }
function attnLabel(a) {
  a = String(a);
  if (a === 'no_lease') return 'No lease';
  if (a === 'arp_conflict') return 'ARP conflict';
  if (a.startsWith('unanswered:')) return 'Unanswered: ' + a.slice(11);
  return a;
}
function disabledBtn(label) {
  const w = h('span', 'l2-tip', null, { title: 'available in a later phase' });
  w.append(h('button', null, label, { type: 'button', disabled: '', 'aria-disabled': 'true', title: 'available in a later phase' }));
  return w;
}
function empty(title, body) { const d = h('div', 'l2-empty'); d.append(h('b', null, title), h('span', null, body)); return d; }
function sec(title, sub) { const s = h('section', 'l2-sec'); const hd = h('h3', null, title); if (sub) hd.append(h('small', null, sub)); s.append(hd); return s; }
function kv(pairs) {
  const dl = h('dl', 'l2-kv');
  for (const [k, v] of pairs) { const dd = h('dd'); if (v instanceof Node) dd.append(v); else dd.textContent = v == null || v === '' ? '—' : String(v); dl.append(h('dt', null, k), dd); }
  return dl;
}
const RISK = /drop|err|fail|invalid|malformed|bad|checksum|unreach|no_?route|lost|overflow|exceed|discard|reject|timeout|retrans|nak|conflict|unanswered/i;
function flat(o, p, out) {
  out = out || [];
  for (const k of Object.keys(o || {})) { const v = o[k], key = p ? p + '.' + k : k; if (v && typeof v === 'object' && !Array.isArray(v)) flat(v, key, out); else out.push([key, v]); }
  return out;
}

// ---------- state ----------
const L2 = {
  view: 'devices', data: {}, errs: {}, okAt: 0, busy: false, timer: null, again: false, sig: '', q: '', filter: 'all',
  expired: false, zeros: false, proto: '', sort: {}, sel: '', drawer: '', opener: null, detail: null, evDev: '', rows: [], grpOpen: {}, rateGen: 0
};
const VIEWS = [['devices', 'Devices'], ['dhcp', 'DHCP'], ['arp', 'ARP & conflicts'], ['flows', 'Flows'], ['stack', 'Stack'], ['capture', 'Capture'], ['events', 'Events'], ['segment', 'Segment']];
const PATHS = { devices: 'l2/devices', segment: 'l2/segment', dhcp: 'l2/dhcp', arp: 'l2/arp', nics: 'stack/nics', stats: 'stack/stats', routes: 'stack/routes', nat: 'stack/nat' };
const NEEDS = { devices: [], dhcp: ['dhcp'], arp: ['arp'], flows: ['flows'], stack: ['nics', 'stats', 'routes', 'nat'], capture: [], events: ['arp'], segment: [] };

// ---------- DOM skeleton ----------
const root = h('div', 'l2', null, { hidden: '' });
const viewBar = h('div', 'l2-views', null, { role: 'tablist', 'aria-label': 'Network views' });
const metaEl = h('span', 'l2-meta');
const strip = h('div', 'l2-strip');
const banner = h('div', 'l2-banner', null, { role: 'status', hidden: '' });
const content = h('div', 'l2-content', null, { role: 'tabpanel', tabindex: '-1' });
const chipOn = h('button', 'l2-chip', null, { type: 'button', 'aria-pressed': 'false' });
const chipOff = h('button', 'l2-chip', null, { type: 'button', 'aria-pressed': 'false' });
const chipAttn = h('button', 'l2-chip', null, { type: 'button', 'aria-pressed': 'false' });
const search = h('input', null, null, { type: 'search', placeholder: 'Search MAC / IP / name  ( / )', 'aria-label': 'Search devices', autocomplete: 'off', spellcheck: 'false' });
const filterSel = h('select', null, null, { 'aria-label': 'Filter by state or kind' });
for (const [v, t] of [['all', 'All devices'], ['online', 'Online'], ['idle', 'Idle'], ['offline', 'Offline'], ['attention', 'Needs attention'], ['reserved', 'Reserved'], ['dynamic', 'Dynamic'], ['unknown', 'Unknown kind']]) filterSel.append(h('option', null, t, { value: v }));
const protoSel = h('select', null, null, { 'aria-label': 'Filter by protocol' });
for (const [v, t] of [['', 'All protocols'], ['tcp', 'TCP'], ['udp', 'UDP'], ['icmp', 'ICMP']]) protoSel.append(h('option', null, t, { value: v }));
const expLabel = h('label'), expBox = h('input', null, null, { type: 'checkbox' });
expLabel.append(expBox, h('span', null, 'Show expired'));
const zeroLabel = h('label'), zeroBox = h('input', null, null, { type: 'checkbox' });
zeroLabel.append(zeroBox, h('span', null, 'Show zero counters'));
toastEl = h('span', 'l2-toast', null, { role: 'status', 'aria-live': 'polite' });
const reserveTip = disabledBtn('+ Reserve');
strip.append(chipOn, chipOff, chipAttn, search, filterSel, protoSel, expLabel, zeroLabel, reserveTip, toastEl);
const bg = h('div', 'l2-drawer-bg', null, { hidden: '' });
const drawer = h('aside', 'l2 l2-drawer', null, { role: 'dialog', 'aria-modal': 'true', 'aria-label': 'Device details', tabindex: '-1', hidden: '' });
root.append(viewBar, strip, banner, content);
document.body.append(bg, drawer);
const viewBtns = {};
for (const [id, label] of VIEWS) {
  const b = h('button', null, label, { type: 'button', role: 'tab', 'aria-selected': id === L2.view ? 'true' : 'false', 'data-fk': 'view:' + id });
  b.onclick = () => setView(id);
  viewBtns[id] = b; viewBar.append(b);
}
viewBar.append(metaEl);
viewBar.addEventListener('keydown', e => {
  if (e.key !== 'ArrowRight' && e.key !== 'ArrowLeft') return;
  const i = VIEWS.findIndex(v => v[0] === L2.view), n = (i + (e.key === 'ArrowRight' ? 1 : VIEWS.length - 1)) % VIEWS.length;
  setView(VIEWS[n][0]); viewBtns[VIEWS[n][0]].focus(); e.preventDefault();
});
scanPanel.append(root);

const l2Sub = h('button', 'seg', 'L2 / LAN', { role: 'tab', 'aria-selected': 'false' });
subTabs.append(l2Sub);
l2Sub.onclick = () => showScannerSub('l2');
const showBefore = showScannerSub;
showScannerSub = function (which) {
  showBefore(which);
  const on = which === 'l2';
  root.hidden = !on; l2Sub.classList.toggle('active', on); l2Sub.setAttribute('aria-selected', on ? 'true' : 'false');
  if (on) { L2.sig = ''; kick(); }
};
const selectBefore = selectTab;
selectTab = function (id) { selectBefore(id); if (id === 'scanner' && scannerSub === 'l2') { L2.sig = ''; kick(); } };

const visible = () => scannerSub === 'l2' && !document.hidden && !!$('scanner') && $('scanner').classList.contains('active') && !root.hidden;
document.addEventListener('visibilitychange', () => { if (!document.hidden) kick(); });

// ---------- fetching ----------
async function get(path) {
  const c = new AbortController(), t = setTimeout(() => c.abort(), TIMEOUT_MS);
  try {
    const r = await fetch('/api/' + path, { headers: H, signal: c.signal, cache: 'no-store' });
    let d = null; try { d = await r.json(); } catch (e) { /* not JSON */ }
    if (!r.ok) { const er = new Error((d && d.error) || 'HTTP ' + r.status); er.status = r.status; throw er; }
    if (d == null || typeof d !== 'object') throw new Error('unexpected response');
    return d;
  } finally { clearTimeout(t); }
}
function flowsPath() { return 'stack/flows' + (L2.proto ? '?proto=' + encodeURIComponent(L2.proto) : ''); }
function detailMac() { return L2.drawer || (L2.view === 'events' ? L2.evDev : ''); }
async function fetchAll() {
  const started = L2.view;
  const keys = ['devices', 'segment', ...NEEDS[started]];
  const jobs = keys.map(k => [k, k === 'flows' ? flowsPath() : PATHS[k]]);
  const mac = detailMac();
  if (mac) jobs.push(['detail:' + mac, 'l2/devices/' + encodeURIComponent(mac)]);
  const res = await Promise.allSettled(jobs.map(j => get(j[1])));
  let ok = 0, pendingRate = false;
  res.forEach((r, i) => {
    const k = jobs[i][0];
    if (r.status === 'fulfilled') {
      ok++; L2.errs[k] = null;
      if (k.startsWith('detail:')) L2.detail = { mac: k.slice(7), d: r.value }; else L2.data[k] = r.value;
      if (k === 'stats' || k === 'nics') pendingRate = true;
      if (r.value.generated) skew = r.value.generated - Date.now() / 1000;
    } else L2.errs[k] = r.reason;
  });
  if (pendingRate) ingestStack();
  if (ok) L2.okAt = Date.now();
  L2.fetched = started;
}
async function tick() {
  L2.timer = null;
  if (!visible() || L2.busy) return;
  L2.busy = true;
  try { await fetchAll(); } catch (e) { /* recorded per request */ } finally { L2.busy = false; }
  render();
  if (!visible()) return;
  L2.timer = setTimeout(tick, L2.fetched !== L2.view ? 0 : POLL_MS);
}
function kick() { if (L2.busy) return; clearTimeout(L2.timer); L2.timer = null; if (visible()) tick(); }

// ---------- tables ----------
function cmpVals(a, b) {
  if (a == null && b == null) return 0; if (a == null) return 1; if (b == null) return -1;
  if (typeof a === 'number' && typeof b === 'number') return a - b;
  return String(a).localeCompare(String(b), undefined, { numeric: true, sensitivity: 'base' });
}
// cols: {k,label,get(row),render(row)->Node|string,num,opt,wrap}. opts: {id,def:{k,dir},key(row),selectable,onOpen(row),empty}
function table(cols, rows, opts) {
  const id = opts.id, sid = opts.sortId || id, st = L2.sort[sid] || (L2.sort[sid] = Object.assign({ k: cols[0].k, dir: 1 }, opts.def || {}));
  const col = cols.find(c => c.k === st.k) || cols[0];
  rows = rows.slice().sort((a, b) => { const r = cmpVals(col.get(a), col.get(b)); return r === 0 ? (col.then ? col.then(a, b) : 0) : r * st.dir; });
  const wrap = h('div', 'l2-scroll'), t = h('table'), thd = h('thead'), tr = h('tr');
  if (opts.selectable) t.setAttribute('role', 'grid');
  t.setAttribute('aria-label', opts.label || id);
  for (const c of cols) {
    const th = h('th', (c.opt ? 'l2-opt ' : '') + (c.num ? 'l2-numh' : ''), null, { scope: 'col', 'aria-sort': c.k === st.k ? (st.dir > 0 ? 'ascending' : 'descending') : 'none' });
    const b = h('button', null, c.label + (c.k === st.k ? (st.dir > 0 ? ' ▲' : ' ▼') : ''), { type: 'button', 'data-fk': 'th:' + id + ':' + c.k, title: c.tip ? c.tip + ' (click to sort)' : 'Sort by ' + c.label });
    if (c.tip) b.append(h('span', 'l2-mut', ' ⓘ', { 'aria-hidden': 'true' }));
    b.onclick = () => { st.dir = st.k === c.k ? -st.dir : (c.num ? -1 : 1); st.k = c.k; L2.sig = ''; render(); };
    th.append(b); tr.append(th);
  }
  thd.append(tr); t.append(thd);
  const tb = h('tbody');
  for (const row of rows) {
    const r = h('tr', opts.onOpen ? 'l2-row' : null), key = opts.key ? opts.key(row) : '';
    if (opts.selectable) {
      const sel = key === L2.sel;
      r.setAttribute('aria-selected', sel ? 'true' : 'false'); r.tabIndex = sel ? 0 : -1; r.dataset.fk = 'row:' + key; r.dataset.key = key;
    }
    if (opts.onOpen) r.onclick = () => { L2.sel = key; opts.onOpen(row, r); };
    for (const c of cols) {
      const td = h('td', (c.num ? 'num ' : '') + (c.opt ? 'l2-opt ' : '') + (c.wrap ? 'wrap' : ''));
      const v = c.render ? c.render(row) : c.get(row);
      if (v instanceof Node) td.append(v); else td.textContent = v == null || v === '' ? '—' : String(v);
      r.append(td);
    }
    tb.append(r);
  }
  t.append(tb); wrap.append(t);
  if (!rows.length && opts.empty) { const f = h('div'); f.append(opts.empty); return f; }
  return wrap;
}
const TIMEKEY = /(^|_)(at|seen|issued|expires|ts|time)$|^(first_seen|last_seen|last_ok|last_offer|updated_at)$/;
function fmtVal(k, v) {
  if (v == null || v === '') return h('span', 'l2-mut', '—');
  if (typeof v === 'number' && v > 1e9 && TIMEKEY.test(k)) return tspan(v, /expires/.test(k) ? 'cd' : 'rel');
  if (typeof v === 'number' && /bytes/.test(k)) return h('span', null, nbytes(v));
  if (typeof v === 'number' && /age/.test(k) && /sec/.test(k)) return h('span', null, age(v));
  if (typeof v === 'string' && /(^|_)(mac|ip)$/.test(k)) return copyBtn(v);
  if (typeof v === 'boolean') return h('span', v ? 'l2-ok' : 'l2-mut', v ? 'yes' : 'no');
  if (typeof v === 'object') { const s = JSON.stringify(v); return h('span', 'l2-mono', s.length > 80 ? s.slice(0, 77) + '…' : s); }
  return h('span', null, v);
}
// The detail arrays (neighbors, flows, events, leases) have no fixed schema yet, so show whatever fields arrive.
function genericTable(rows, id, label, prefer, emptyNode) {
  rows = (rows || []).filter(r => r && typeof r === 'object');
  const seen = new Set(prefer.filter(k => rows.some(r => k in r)));
  for (const r of rows) for (const k of Object.keys(r)) if (seen.size < 7) seen.add(k);
  const cols = Array.from(seen, k => ({ k, label: k.replace(/_/g, ' '), get: r => (r[k] != null && typeof r[k] !== 'object' ? r[k] : null), num: rows.some(r => typeof r[k] === 'number'), render: r => fmtVal(k, r[k]) }));
  if (!cols.length) return emptyNode || h('p', 'l2-mut', 'Nothing recorded.');
  const first = cols.find(c => /(^|_)(at|ts|time|issued|first_seen|last_seen)$/.test(c.k));
  return table(cols, rows, { id, label, def: first ? { k: first.k, dir: -1 } : { k: cols[0].k, dir: 1 }, empty: emptyNode });
}

// ---------- devices ----------
function attnNotes(d) {
  const f = h('span');
  for (const a of d.attention || []) f.append(h('span', 'l2-badge ' + (a === 'no_lease' || a === 'arp_conflict' ? 'bad' : 'warn'), '⚠ ' + attnLabel(a)));
  const dh = d.dhcp || {};
  if ((d.attention || []).includes('no_lease') && dh.discover > 0 && !dh.offer) f.append(h('span', 'l2-mut', 'sent ' + dh.discover + ' Discover' + (dh.discover === 1 ? '' : 's') + ', 0 Offers'));
  else if (dh.nak > 0) f.append(h('span', 'l2-badge warn', dh.nak + ' NAK' + (dh.nak === 1 ? '' : 's')));
  return f;
}
function deviceName(d) { return d.name || d.vendor || '(unnamed)'; }
function matchDevice(d) {
  const f = L2.filter;
  if (f === 'attention' ? !(d.attention || []).length : ['online', 'idle', 'offline'].includes(f) ? d.state !== f : ['reserved', 'dynamic', 'unknown'].includes(f) ? d.kind !== f : false) return false;
  const q = L2.q.trim().toLowerCase();
  if (!q) return true;
  return [d.mac, d.ip, d.name, d.vendor, d.kind, d.state, d.port, (d.attention || []).map(attnLabel).join(' ')].join(' ').toLowerCase().includes(q);
}
function renderDevices(box) {
  const dv = L2.data.devices;
  if (!dv) { box.append(empty('Waiting for the first response', 'The device list appears as soon as the client answers.')); return; }
  const all = dv.devices || [];
  if (!all.length) { box.append(empty('No devices seen yet', 'Connect a console, laptop or access point to the bridged LAN port. Devices appear when they send their first frame.')); return; }
  const rows = all.filter(matchDevice);
  const maxT = Math.max(1, ...all.map(d => (d.bytes_up || 0) + (d.bytes_down || 0)));
  const cols = [
    { k: 'attn', label: 'Notes', get: d => (d.attention || []).length, wrap: true, render: attnNotes },
    { k: 'name', label: 'Name', get: d => deviceName(d).toLowerCase(), render: d => { const s = h('span'); s.append(h('b', null, deviceName(d))); if (d.name && d.vendor) s.append(h('span', 'l2-mut', '  ' + d.vendor)); return s; } },
    { k: 'mac', label: 'MAC', get: d => d.mac, render: d => copyBtn(d.mac) },
    { k: 'ip', label: 'IP', get: d => (d.ip || '').split('.').map(x => x.padStart(3, '0')).join('.') || null, render: d => copyBtn(d.ip) },
    { k: 'state', label: 'State', get: d => d.state, render: d => stateEl(d.state) },
    { k: 'kind', label: 'Lease type', opt: true, get: d => d.kind, render: d => kindLabel(d.kind) },
    { k: 'port', label: 'Port', opt: true, get: d => d.port },
    { k: 'last_seen', label: 'Last seen', num: true, get: d => d.last_seen || 0, render: d => tspan(d.last_seen) },
    { k: 'traffic', label: 'Traffic ↑ ↓', num: true, get: d => (d.bytes_up || 0) + (d.bytes_down || 0), render: d => { const w = h('span'), tot = (d.bytes_up || 0) + (d.bytes_down || 0), bar = h('span', 'l2-tbar', null, { 'aria-hidden': 'true' }); const sc = tot / maxT * 100; bar.append(h('i'), h('i')); bar.children[0].style.width = tot ? sc * (d.bytes_up || 0) / tot + '%' : '0'; bar.children[1].style.width = tot ? sc * (d.bytes_down || 0) / tot + '%' : '0'; w.append(bar, h('span', null, '↑ ' + nbytes(d.bytes_up) + '  ↓ ' + nbytes(d.bytes_down))); return w; } },
    { k: 'flows', label: 'Flows', opt: true, num: true, get: d => d.flows || 0 }
  ];
  const t = table(cols, rows, {
    id: 'devices', label: 'Devices', def: { k: 'attn', dir: -1 }, selectable: true, key: d => d.mac, onOpen: d => openDrawer(d.mac),
    empty: empty('No device matches', 'Clear the search box or set the filter back to All devices.')
  });
  box.append(t);
  L2.rows = rows.slice().sort((a, b) => { const st = L2.sort.devices, c = cols.find(x => x.k === st.k) || cols[0]; return cmpVals(c.get(a), c.get(b)) * st.dir; }).map(d => d.mac);
  if (dv.truncated) box.append(h('p', 'l2-mut', 'The list was truncated by the client; narrow it with the search box.'));
}

// ---------- drawer ----------
function drawerDevice() {
  const base = ((L2.data.devices || {}).devices || []).find(d => d.mac === L2.drawer) || {};
  const det = L2.detail && L2.detail.mac === L2.drawer ? L2.detail.d : {};
  const m = Object.assign({}, base, det); m.flow_count = base.flows != null ? base.flows : (typeof det.flows === 'number' ? det.flows : undefined); m.flows = Array.isArray(det.flow_list) ? det.flow_list : Array.isArray(det.flows) ? det.flows : undefined; return m;
}
function openDrawer(mac) {
  L2.opener = document.activeElement; L2.drawer = mac; L2.sel = mac; L2.detail = null; L2.dsig = '';
  bg.hidden = false; drawer.hidden = false; drawerRender(); drawer.focus();
  kick();
}
function closeDrawer() {
  if (!L2.drawer) return;
  const mac = L2.drawer; L2.drawer = ''; bg.hidden = true; drawer.hidden = true; drawer.replaceChildren(); L2.sig = '';
  const back = root.querySelector('[data-fk="row:' + CSS.escape(mac) + '"]') || (L2.opener && document.contains(L2.opener) ? L2.opener : null);
  render();
  const again = root.querySelector('[data-fk="row:' + CSS.escape(mac) + '"]') || back;
  if (again) again.focus({ preventScroll: true });
}
bg.onclick = closeDrawer;
drawer.addEventListener('keydown', e => {
  if (e.key !== 'Tab') return;
  const f = Array.from(drawer.querySelectorAll('button:not([disabled]),a[href],input,select,textarea,[tabindex="0"]')).filter(x => x.offsetParent !== null);
  if (!f.length) { e.preventDefault(); drawer.focus(); return; }
  const first = f[0], last = f[f.length - 1];
  if (e.shiftKey && (document.activeElement === first || document.activeElement === drawer)) { e.preventDefault(); last.focus(); }
  else if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first.focus(); }
});
function drawerRender() {
  if (!L2.drawer) return;
  const d = drawerDevice(), dh = d.dhcp || {};
  const sig = JSON.stringify(d) + L2.drawer + (L2.errs['detail:' + L2.drawer] ? '!' : '');
  if (sig === L2.dsig) return;
  L2.dsig = sig;
  const fk = drawer.contains(document.activeElement) ? document.activeElement.getAttribute('data-fk') : null, top = drawer.scrollTop;
  drawer.replaceChildren();
  drawer.setAttribute('aria-label', 'Device details: ' + (d.name || d.mac || L2.drawer));
  const hd = h('div', 'l2-dh'), title = h('h2', null, d.mac ? deviceName(d) : L2.drawer);
  const close = h('button', null, 'Close', { type: 'button', 'aria-label': 'Close device details (Esc)', 'data-fk': 'dclose' });
  close.onclick = closeDrawer; hd.append(title, close); drawer.append(hd);
  if (!d.mac) { drawer.append(empty('Device not in the current list', 'It may have aged out. Close this panel and pick another device.')); return; }
  const idS = sec('Identity');
  idS.append(kv([['State', stateEl(d.state)], ['Lease type', kindLabel(d.kind)], ['MAC', copyBtn(d.mac)], ['Vendor', d.vendor], ['Name', d.name], ['Port', d.port], ['First seen', tspan(d.first_seen)], ['Last seen', tspan(d.last_seen)]]));
  if ((d.attention || []).length) { const a = h('p'); a.append(attnNotes(d)); idS.append(a); }
  const addr = sec('Addresses and lease');
  addr.append(kv([['IP', copyBtn(d.ip)], ['Neighbor state', d.neighbor_state], ['Lease expires', d.lease_expires ? tspan(d.lease_expires, 'cd') : '—']]));
  const detErr = L2.errs['detail:' + L2.drawer];
  if (detErr) addr.append(h('p', 'l2-warn', 'Detail did not load (' + detErr.message + '). Retrying.'));
  else if (Array.isArray(d.neighbors) && d.neighbors.length) addr.append(genericTable(d.neighbors, 'd-neigh', 'Neighbors', ['ip', 'mac', 'state', 'nic'], null));
  if (Array.isArray(d.leases) && d.leases.length) addr.append(genericTable(d.leases, 'd-leases', 'Leases', ['ip', 'issued', 'expires'], null));
  const dhs = sec('DHCP counters');
  const grid = kv([['Discover', num(dh.discover)], ['Offer', num(dh.offer)], ['Request', num(dh.request)], ['Ack', num(dh.ack)], ['Nak', num(dh.nak)]]);
  dhs.append(grid);
  if (dh.discover > 0 && !dh.offer) dhs.append(h('p', 'l2-hot', '⚠ ' + dh.discover + ' Discover' + (dh.discover === 1 ? '' : 's') + ' sent, no Offer returned. The pool may be exhausted or the request was not answered.'));
  const tr = sec('Traffic');
  tr.append(kv([['Open flows', num(d.flow_count != null ? d.flow_count : Array.isArray(d.flows) ? d.flows.length : d.flows)], ['Sent', nbytes(d.bytes_up)], ['Received', nbytes(d.bytes_down)]]));
  const fl = sec('Flows', Array.isArray(d.flows_list) ? '' : '');
  fl.append(Array.isArray(d.flows) ? genericTable(d.flows, 'd-flows', 'Device flows', ['proto', 'src', 'dst', 'state', 'bytes_up', 'bytes_down'], h('p', 'l2-mut', 'No open flows for this device.')) : h('p', 'l2-mut', 'Flow detail is loading.'));
  const ev = sec('Events');
  ev.append(Array.isArray(d.events) ? genericTable(d.events, 'd-events', 'Device events', ['at', 'type', 'kind', 'detail'], h('p', 'l2-mut', 'No events recorded for this device yet.')) : h('p', 'l2-mut', 'Event detail is loading.'));
  const act = sec('Actions', 'writes arrive in a later phase');
  const row = h('div', 'l2-acts'); for (const l of ['Reserve', 'Block', 'Quarantine', 'Release lease']) row.append(disabledBtn(l));
  act.append(row);
  drawer.append(idS, addr, dhs, tr, fl, ev, act);
  drawer.scrollTop = top;
  if (fk) { const n = drawer.querySelector('[data-fk="' + fk + '"]'); if (n) n.focus({ preventScroll: true }); }
}

// ---------- other views ----------
function loadFail(box, key, what) {
  const er = L2.errs[key];
  if (!L2.data[key]) { box.append(empty(er ? what + ' is not available' : 'Loading ' + what, er ? (er.status === 404 ? 'This client build does not expose it yet.' : 'The client returned: ' + er.message + '. Retrying.') : 'Waiting for the client.')); return true; }
  return false;
}
function renderDhcp(box) {
  if (loadFail(box, 'dhcp', 'DHCP data')) return;
  const d = L2.data.dhcp, p = d.pool || {}, total = Math.max(1, p.total || 0);
  const ps = sec('Address pool', (d.range_start || '?') + ' – ' + (d.range_end || '?') + ' · lease ' + age(d.lease_seconds));
  const bar = h('div', 'l2-pool', null, { role: 'img', 'aria-label': (p.reserved || 0) + ' reserved, ' + (p.dynamic || 0) + ' dynamic, ' + (p.free || 0) + ' free of ' + (p.total || 0) });
  const r = h('i', 'r'), dy = h('i', 'd'); r.style.width = (p.reserved || 0) / total * 100 + '%'; dy.style.width = (p.dynamic || 0) / total * 100 + '%'; bar.append(r, dy);
  const fr = p.free || 0;
  const key = h('p', 'l2-key');
  for (const [c, t] of [['r', 'Reserved ' + num(p.reserved)], ['d', 'Dynamic ' + num(p.dynamic)], ['', 'Free ' + num(fr)], ['', 'Total ' + num(p.total)]]) { const s = h('span'); s.append(h('i', c, null, { 'aria-hidden': 'true' }), t); if (t.startsWith('Total')) s.firstChild.style.visibility = 'hidden'; key.append(s); }
  ps.append(bar, key);
  if (p.total && fr === 0) ps.append(h('p', 'l2-hot', '⚠ The pool is full: new devices will get no Offer.'));
  box.append(ps);
  const leases = (d.leases || []).filter(l => L2.expired || !l.expires || l.expires > nowS());
  const hidden = (d.leases || []).length - leases.length;
  const ls = sec('Leases', leases.length + ' shown' + (hidden ? ', ' + hidden + ' expired hidden' : ''));
  ls.append(table([
    { k: 'ip', label: 'IP', get: l => (l.ip || '').split('.').map(x => x.padStart(3, '0')).join('.'), render: l => copyBtn(l.ip) },
    { k: 'mac', label: 'MAC', get: l => l.mac, render: l => copyBtn(l.mac) },
    { k: 'name', label: 'Name', get: l => l.name || '' },
    { k: 'kind', label: 'Type', opt: true, get: l => l.kind, render: l => kindLabel(l.kind) },
    { k: 'issued', label: 'Issued', opt: true, num: true, get: l => l.issued || 0, render: l => tspan(l.issued) },
    { k: 'expires', label: 'Expires in', num: true, get: l => l.expires || 0, render: l => tspan(l.expires, 'cd') },
    { k: 'act', label: 'Action', get: () => '', render: () => disabledBtn('Reserve') }
  ], leases, { id: 'leases', label: 'Leases', def: { k: 'ip', dir: 1 }, empty: empty('No active leases', 'A lease appears here when a device completes DHCP. Tick Show expired to see old ones.') }));
  box.append(ls);
  const rs = sec('Reservations', (d.reservations || []).length + ' defined');
  rs.append(table([
    { k: 'name', label: 'Name', get: r2 => r2.name || '' }, { k: 'mac', label: 'MAC', get: r2 => r2.mac, render: r2 => copyBtn(r2.mac) },
    { k: 'ip', label: 'IP', get: r2 => (r2.ip || '').split('.').map(x => x.padStart(3, '0')).join('.'), render: r2 => copyBtn(r2.ip) }
  ], d.reservations || [], { id: 'resv', label: 'Reservations', def: { k: 'ip', dir: 1 }, empty: empty('No reservations', 'Reservations pin a device to one address. Editing arrives in a later phase.') }));
  box.append(rs);
  const ss = sec('DHCP servers seen on the segment');
  ss.append(table([
    { k: 'ip', label: 'IP', get: s => s.ip, render: s => copyBtn(s.ip) }, { k: 'mac', label: 'MAC', get: s => s.mac, render: s => copyBtn(s.mac) },
    { k: 'auth', label: 'Role', get: s => (s.authoritative ? 0 : 1), render: s => (s.authoritative ? h('span', 'l2-badge ok', '✓ Client stack (authoritative)') : h('span', 'l2-badge bad', '⚠ Other server: possible rogue')) },
    { k: 'last_offer', label: 'Last offer', num: true, get: s => s.last_offer || 0, render: s => tspan(s.last_offer) }
  ], d.servers_seen || [], { id: 'servers', label: 'DHCP servers', def: { k: 'auth', dir: -1 }, empty: empty('No DHCP server heard yet', 'The first Offer on the segment shows up here.') }));
  if (d.servers_note) ss.append(h('p', 'l2-mut', d.servers_note));
  box.append(ss);
  const c = flat(d.counters);
  if (c.length) { const cs = sec('DHCP counters'); cs.append(counterTable(c, 'dhcp-counters')); box.append(cs); }
}
function counterTable(pairs, id) {
  const shown = pairs.filter(([k, v]) => L2.zeros || typeof v !== 'number' || v !== 0);
  const rows = shown.map(([k, v]) => ({ k, v }));
  return table([
    { k: 'k', label: 'Counter', get: r => r.k, render: r => { const hot = RISK.test(r.k) && Number(r.v) > 0; return h('span', hot ? 'l2-hot' : null, (hot ? '⚠ ' : '') + r.k); } },
    { k: 'v', label: 'Value', num: true, get: r => (typeof r.v === 'number' ? r.v : String(r.v)), render: r => { const hot = RISK.test(r.k) && Number(r.v) > 0; return h('span', hot ? 'l2-hot' : null, typeof r.v === 'number' ? num(r.v) : r.v == null ? '—' : String(r.v)); } }
  ], rows, { id, label: 'Counters', def: { k: 'k', dir: 1 }, empty: h('p', 'l2-mut', 'All counters are zero. Tick Show zero counters to list them.') });
}
function renderArp(box) {
  if (loadFail(box, 'arp', 'ARP data')) return;
  const d = L2.data.arp, cf = d.conflicts || [];
  const cs = sec('Conflicts', cf.length ? cf.length + ' found' : '');
  if (!cf.length) cs.append(empty('No conflicts', 'Every ARP entry has a matching lease or reservation, and no IP is claimed by two MACs.'));
  else cs.append(table([
    { k: 'kind', label: 'Kind', get: c => c.kind, render: c => h('span', 'l2-badge bad', '⚠ ' + String(c.kind).replace(/_/g, ' ')) },
    { k: 'ip', label: 'IP', get: c => c.ip || '', render: c => copyBtn(c.ip) }, { k: 'mac', label: 'MAC', get: c => c.mac || '', render: c => copyBtn(c.mac) },
    { k: 'detail', label: 'Detail', wrap: true, get: c => c.detail || '' }
  ], cf, { id: 'conflicts', label: 'Conflicts', def: { k: 'kind', dir: 1 } }));
  box.append(cs);
  const u = d.unanswered || {}, reasons = Object.keys(u.reasons || {});
  const us = sec('Unanswered local frames', num(u.total) + ' total');
  if (!u.total) us.append(h('p', 'l2-mut', 'None. Every local DHCP and DNS request was answered.'));
  else { const p = h('p'); for (const r of reasons) p.append(h('span', 'l2-badge warn', '⚠ ' + r + ' · ' + num(u.reasons[r]))); us.append(p, h('p', 'l2-mut', 'Recent ones are listed under Events.')); }
  box.append(us);
  const q = L2.q.trim().toLowerCase();
  const rows = (d.entries || []).filter(e => !q || [e.ip, e.mac, e.nic, e.state, e.source].join(' ').toLowerCase().includes(q));
  const es = sec('Neighbor cache', rows.length + ' entries');
  es.append(table([
    { k: 'ip', label: 'IP', get: e => (e.ip || '').split('.').map(x => x.padStart(3, '0')).join('.'), render: e => copyBtn(e.ip) },
    { k: 'mac', label: 'MAC', get: e => e.mac, render: e => copyBtn(e.mac) },
    { k: 'nic', label: 'NIC', opt: true, get: e => e.nic },
    { k: 'state', label: 'State (NUD)', get: e => e.state, render: e => h('span', /fail|incomplete|unreach/i.test(e.state || '') ? 'l2-bad' : /stale|probe|delay/i.test(e.state || '') ? 'l2-warn' : null, e.state || '—') },
    { k: 'age', label: 'Age', num: true, get: e => e.age_seconds, render: e => age(e.age_seconds) },
    { k: 'source', label: 'Source', opt: true, get: e => e.source },
    { k: 'lease', label: 'Lease', get: e => (e.has_lease ? 1 : 0), render: e => (e.has_lease ? h('span', 'l2-ok', '✓ has lease') : h('span', 'l2-badge bad', '⚠ no lease')) }
  ], rows, { id: 'arp', label: 'Neighbor cache', def: { k: 'lease', dir: 1 }, empty: empty('No neighbor entries', (d.entries || []).length ? 'Nothing matches the search.' : 'The stack has not resolved any address yet.') }));
  box.append(es);
  if (d.truncated) box.append(h('p', 'l2-mut', 'The neighbor cache was truncated by the client.'));
}
function renderFlows(box) {
  if (loadFail(box, 'flows', 'flow table')) return;
  const d = L2.data.flows, q = L2.q.trim().toLowerCase();
  const tt = d.top_talkers || [], mx = Math.max(1, ...tt.map(t => t.bytes || 0));
  const ts = sec('Top talkers');
  if (!tt.length) ts.append(h('p', 'l2-mut', 'No traffic recorded yet.'));
  else ts.append(table([
    { k: 'mac', label: 'Device', get: t => t.mac, render: t => { const dev = ((L2.data.devices || {}).devices || []).find(x => x.mac === t.mac); const s = h('span'); s.append(copyBtn(t.mac)); if (dev && dev.name) s.append(h('span', 'l2-mut', ' ' + dev.name)); return s; } },
    { k: 'ip', label: 'IP', opt: true, get: t => t.ip || '', render: t => copyBtn(t.ip) },
    { k: 'bytes', label: 'Bytes', num: true, get: t => t.bytes || 0, render: t => { const w = h('span'), b = h('span', 'l2-tbar', null, { 'aria-hidden': 'true' }); b.append(h('i')); b.firstChild.style.width = (t.bytes || 0) / mx * 100 + '%'; w.append(b, h('span', null, nbytes(t.bytes))); return w; } }
  ], tt, { id: 'talkers', label: 'Top talkers', def: { k: 'bytes', dir: -1 } }));
  box.append(ts);
  const rows = (d.flows || []).filter(f => !q || [f.proto, f.src, f.dst, f.state, f.mac, f.nat_to].join(' ').toLowerCase().includes(q));
  const fs = sec('Live flows', rows.length + ' shown');
  fs.append(table([
    { k: 'proto', label: 'Proto', get: f => f.proto }, { k: 'src', label: 'Source', get: f => f.src, render: f => h('span', 'l2-mono', f.src) },
    { k: 'dst', label: 'Destination', get: f => f.dst, render: f => h('span', 'l2-mono', f.dst) }, { k: 'nat', label: 'NAT to', opt: true, get: f => f.nat_to || '', render: f => h('span', 'l2-mono', f.nat_to || '—') },
    { k: 'state', label: 'State', get: f => f.state }, { k: 'age', label: 'Age', num: true, get: f => f.age_seconds, render: f => age(f.age_seconds) },
    { k: 'up', label: '↑ Sent', opt: true, num: true, get: f => f.bytes_up || 0, render: f => nbytes(f.bytes_up) }, { k: 'down', label: '↓ Received', opt: true, num: true, get: f => f.bytes_down || 0, render: f => nbytes(f.bytes_down) },
    { k: 'mac', label: 'Device', opt: true, get: f => f.mac || '', render: f => copyBtn(f.mac) }
  ], rows, { id: 'flows', label: 'Live flows', def: { k: 'down', dir: -1 }, empty: empty('No flows', (d.flows || []).length ? 'Nothing matches the search.' : 'No connection is open through the stack right now.') }));
  box.append(fs);
  if (d.truncated) box.append(h('p', 'l2-mut', 'The flow table was truncated by the client.'));
}
// ---------- stack: severity, rates, routes, ethertypes ----------
// Severity is judged by protocol + counter name. error = something is broken, notable = worth a look, info = normal
// network noise (broadcasts, unknown ports, echo drops, ARP for other hosts). Unknown counters default to info.
const SEV_RANK = { error: 0, notable: 1, info: 2 };
const SEV_EXACT = {
  'bridge.up': ['info'], 'bridge.down': ['info'], 'bridge.local': ['info'], 'bridge.local_reply': ['info'],
  'bridge.down_drop_echo': ['info'],
  'forwarding_errors': ['error', 'The stack failed to forward packets it had a route for, so traffic was lost'],
  'outgoing_packet_errors': ['error', 'The stack could not send packets it built, so traffic was lost'],
  'forwarding_host_unreachable': ['notable', 'Packets for a host that did not answer ARP, usually a device that is off or asleep'],
  'no_route': ['notable', 'Packets with no matching route, so they were dropped'],
  'ttl_exceeded': ['notable', 'Packets whose hop limit ran out, which can mean a routing loop'],
  'resets_sent': ['notable', 'TCP connections the stack refused or aborted with a reset'],
  'unknown_l3_protocol': ['notable', 'Frames of a type the stack cannot handle (not IPv4 or ARP), see the panel below']
};
// Checked in order against the full dotted key when there is no exact entry.
const SEV_PATTERNS = [
  [/malformed/, 'error', 'Packets that were damaged or badly formed and were discarded'],
  [/checksum/, 'error', 'Packets that failed their checksum and were discarded, which points to corruption'],
  [/dropped/, 'error', 'Packets thrown away because a queue overflowed or a limit was hit'],
  [/destination_unreachable/, 'notable', 'The stack told senders a destination could not be reached'],
  [/no_?route/, 'notable', 'Packets with no matching route, so they were dropped'],
  [/ttl_exceeded|time_exceeded/, 'notable', 'Packets whose hop limit ran out, which can mean a routing loop'],
  [/retransmit/, 'notable', 'TCP had to resend data, which means packet loss or a slow peer']
];
function sevOf(proto, key) {
  const leaf = key.slice(key.lastIndexOf('.') + 1), hit = SEV_EXACT[proto + '.' + key] || SEV_EXACT[proto + '.' + leaf] || SEV_EXACT[key] || SEV_EXACT[leaf];
  if (hit) return { sev: hit[0], why: hit[1] || '' };
  const k = key.toLowerCase();
  for (const [re, sev, why] of SEV_PATTERNS) {
    if (!re.test(k)) continue;
    if (/destination_unreachable/.test(k) && /received/.test(k)) break; // an unreachable we received is not our fault
    return { sev, why };
  }
  return { sev: 'info', why: '' };
}
// NIC drop reasons: every reason is an error except those named as notable above.
const NIC_DROP_WHY = {
  no_buffer: 'The NIC had no free packet buffer, so the stack is overloaded',
  queue_full: 'A NIC queue overflowed and frames were lost',
  bad_checksum: 'Frames arrived with a bad checksum, which points to corruption'
};
function dropSev(reason) {
  const x = SEV_EXACT[reason] || SEV_EXACT['nic.' + reason];
  if (x) return { sev: x[0], why: x[1] || '' };
  return { sev: 'error', why: NIC_DROP_WHY[reason] || 'The NIC dropped frames for this reason' };
}
const SEV_ICON = { error: ['⚠', 'l2-bad', 'Error'], notable: ['●', 'l2-warn', 'Notable'] };
function sevMark(sev) {
  const m = SEV_ICON[sev];
  if (!m) return null;
  const s = h('span', 'l2-state ' + m[1]);
  s.append(h('span', null, m[0], { 'aria-hidden': 'true' }), h('span', 'l2-sr', m[2]));
  return s;
}

// ---------- client-side rates, from successive polls ----------
const RATE = new Map();
function rateSample(key, v) {
  if (typeof v !== 'number' || !isFinite(v)) return;
  const t = Date.now() / 1000, e = RATE.get(key);
  if (!e || t - e.t > 20 || v < e.v) { RATE.set(key, { v, t, first: t, move: 0, rate: null }); return; } // new, stale, or the counter was reset
  if (v > e.v) { e.rate = (v - e.v) / Math.max(0.5, t - e.t); e.v = v; e.t = t; e.move = t; return; }
  if (t - e.t >= 6) { e.rate = 0; e.t = t; } // the stack view is republished every 2 s, so a short repeat proves nothing
}
function rateInfo(key, v) {
  const e = RATE.get(key);
  if (!e || e.rate == null) return { rate: null, chip: '' };
  const t = Date.now() / 1000, live = e.move && t - e.move <= 10;
  return { rate: e.rate, chip: live ? 'live' : v > 0 && t - Math.max(e.move, e.first) >= 60 ? 'idle' : '' };
}
function fmtRate(r, bytes) {
  if (bytes) return nbytes(r) + '/s';
  if (r >= 1e6) return (r / 1e6).toFixed(1) + 'M/s';
  if (r >= 1e4) return Math.round(r / 1e3) + 'k/s';
  if (r >= 1e3) return (r / 1e3).toFixed(1) + 'k/s';
  if (r >= 10) return Math.round(r) + '/s';
  if (r >= 1) return r.toFixed(1) + '/s';
  const m = r * 60;
  return m < 1 ? '<1/min' : (m >= 10 ? Math.round(m) : m.toFixed(1)) + '/min';
}
function rateCell(ri, bytes) {
  const w = h('span');
  if (ri.rate == null) { w.append(h('span', 'l2-mut', '—', { title: 'Needs two samples' })); return w; }
  if (ri.rate > 0) w.append(h('span', null, fmtRate(ri.rate, bytes)));
  if (ri.chip) w.append(h('span', 'l2-badge ' + (ri.chip === 'live' ? 'ok' : ''), ri.chip, { title: ri.chip === 'live' ? 'Moved in the last 10 s' : 'Has not moved for 60 s or more (historical)' }));
  return w;
}
const STACK_PROTOS = ['ip', 'icmp', 'udp', 'tcp', 'arp', 'bridge'];
function ingestStack() {
  const st = L2.data.stats;
  if (st) {
    for (const p of STACK_PROTOS) if (st[p]) for (const [k, v] of flat(st[p])) rateSample('s:' + p + '.' + k, v);
    if (st.ethertypes && typeof st.ethertypes === 'object') for (const nic of Object.keys(st.ethertypes)) for (const e of Array.isArray(st.ethertypes[nic]) ? st.ethertypes[nic] : []) if (e && typeof e === 'object') rateSample('e:' + nic + ':' + e.ethertype, (Number(e.rx) || 0) + (Number(e.tx) || 0));
  }
  for (const n of ((L2.data.nics || {}).nics) || []) for (const [k, v] of Object.entries(n.drops || {})) rateSample('d:' + (n.name || n.id) + '.' + k, v);
  L2.rateGen++;
}

// ---------- stack counters table ----------
function statTable(proto, pairs, id) {
  const rows = pairs.filter(([k, v]) => L2.zeros || typeof v !== 'number' || v !== 0).map(([k, v]) => {
    const s = sevOf(proto, k), flagged = s.sev !== 'info' && Number(v) > 0;
    return { k, v, sev: flagged ? s.sev : 'info', why: flagged ? s.why || (s.sev === 'error' ? 'Something went wrong in the stack' : 'Worth a look') : '', ri: typeof v === 'number' ? rateInfo('s:' + proto + '.' + k, v) : { rate: null, chip: '' } };
  });
  const rateKey = r => (r.ri.rate == null ? -1 : r.ri.rate);
  return table([
    { k: 'sev', label: 'Level', get: r => SEV_RANK[r.sev], then: (a, b) => rateKey(b) - rateKey(a) || String(a.k).localeCompare(String(b.k)), render: r => sevMark(r.sev) || h('span', 'l2-mut', '', { 'aria-hidden': 'true' }) },
    { k: 'k', label: 'Counter', wrap: true, get: r => r.k, render: r => { const w = h('span', null, null, r.why ? { title: r.why } : null); w.append(r.k); if (r.why) w.append(h('br'), h('span', 'l2-mut', r.why)); return w; } },
    { k: 'v', label: 'Value', num: true, get: r => (typeof r.v === 'number' ? r.v : String(r.v)), render: r => (typeof r.v === 'number' ? num(r.v) : r.v == null ? '—' : String(r.v)) },
    { k: 'rate', label: 'Rate', num: true, get: rateKey, render: r => (typeof r.v === 'number' ? rateCell(r.ri, /bytes/.test(r.k)) : '—') }
  ], rows, { id, label: 'Counters', def: { k: 'sev', dir: 1 }, empty: h('p', 'l2-mut', 'All counters are zero. Tick Show zero counters to list them.') });
}

// ---------- routes ----------
function ip4(s) { const m = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(s || ''); return m ? ((+m[1] * 256 + +m[2]) * 256 + +m[3]) * 256 + +m[4] : null; }
// Hosts are /32 routes. Dynamic range blocks are CIDR blocks carved out of the DHCP range, or (when the range is not
// loaded) anything narrower than /24 and wider than /32. Everything else, such as the LAN prefix and the default route, is Other.
function routeGroup(r, rng) {
  const parts = String(r.destination || '').split('/'), a = ip4(parts[0]), plen = parts.length > 1 ? Number(parts[1]) : 32;
  if (a == null || !(plen >= 0 && plen <= 32)) return 'other';
  if (plen === 32) return 'hosts';
  if (rng && a >= rng[0] && a + Math.pow(2, 32 - plen) - 1 <= rng[1]) return 'blocks';
  return plen >= 25 ? 'blocks' : 'other';
}
function group(id, title, rows, defOpen, body) {
  const d = h('details', 'l2-grp'), s = h('summary', null, title + ' (' + rows.length + ')', { 'data-fk': 'grp:' + id });
  d.open = id in L2.grpOpen ? L2.grpOpen[id] : defOpen;
  d.addEventListener('toggle', () => { L2.grpOpen[id] = d.open; });
  d.append(s, body); return d;
}

// ---------- frames the stack cannot handle ----------
function unhandledPanel(st, nics) {
  const eth = st && st.ethertypes && typeof st.ethertypes === 'object' && !Array.isArray(st.ethertypes) ? st.ethertypes : {};
  const v6 = st && st.ipv6_icmp && typeof st.ipv6_icmp === 'object' && !Array.isArray(st.ipv6_icmp) ? st.ipv6_icmp : {};
  const rows = [];
  for (const nic of Object.keys(eth)) for (const e of Array.isArray(eth[nic]) ? eth[nic] : []) if (e && typeof e === 'object') rows.push(Object.assign({ nic }, e));
  const v6nics = Object.keys(v6).filter(n => v6[n] && typeof v6[n] === 'object' && Object.entries(v6[n]).some(([, c]) => typeof c === 'number'));
  if (!rows.length && !v6nics.length) return null;
  const drop = {};
  for (const n of nics) drop[n.name || n.id] = (n.drops || {}).unknown_l3_protocol || 0;
  const total = Object.values(drop).reduce((a, b) => a + b, 0);
  const s = sec('Frames the stack can’t handle', total ? num(total) + ' dropped as unknown_l3_protocol' : '');
  s.append(h('p', null, 'The stack understands IPv4 and ARP only. A frame with any other EtherType is dropped and counted as unknown_l3_protocol. On a normal home segment that is expected: IPv6 and LLDP chatter from phones, consoles and switches. It becomes interesting only if a device you need depends on one of these.'));
  if (rows.length) s.append(table([
    { k: 'nic', label: 'NIC', get: r => r.nic },
    { k: 'name', label: 'Frame type', get: r => String(r.name || r.ethertype || '').toLowerCase(), render: r => { const w = h('span'); w.append(h('b', null, r.name || 'Unknown'), h('span', 'l2-mut l2-mono', '  ' + (r.ethertype || ''))); return w; } },
    { k: 'rx', label: 'Received', num: true, get: r => Number(r.rx) || 0, render: r => num(r.rx) },
    { k: 'tx', label: 'Sent', num: true, opt: true, get: r => Number(r.tx) || 0, render: r => num(r.tx) },
    { k: 'rate', label: 'Rate', num: true, get: r => { const i = rateInfo('e:' + r.nic + ':' + r.ethertype, (Number(r.rx) || 0) + (Number(r.tx) || 0)); return i.rate == null ? -1 : i.rate; }, render: r => rateCell(rateInfo('e:' + r.nic + ':' + r.ethertype, (Number(r.rx) || 0) + (Number(r.tx) || 0)), false) },
    { k: 'mac', label: 'Last source MAC', opt: true, get: r => r.last_mac || '', render: r => copyBtn(r.last_mac) },
    { k: 'seen', label: 'Last seen', num: true, get: r => r.last_seen || 0, render: r => tspan(r.last_seen) }
  ], rows, { id: 'ethertypes', label: 'Unhandled EtherTypes', def: { k: 'rx', dir: -1 } }));
  for (const n of v6nics) {
    const p = h('p'), types = Object.entries(v6[n]).filter(([, c]) => typeof c === 'number').sort((a, b) => b[1] - a[1]);
    p.append(h('b', null, 'ICMPv6 on ' + n + ': '));
    for (const [t, c] of types) p.append(h('span', 'l2-badge', t.replace(/_/g, ' ') + ' · ' + num(c), { title: t }));
    s.append(p);
  }
  return s;
}

function renderStack(box) {
  const ne = L2.errs.nics;
  if (!L2.data.nics && !L2.data.stats) { loadFail(box, 'nics', 'stack data'); return; }
  if (ne && ne.status === 404) box.append(h('p', 'l2-warn', 'Some stack endpoints are not available on this build.'));
  const nics = ((L2.data.nics || {}).nics) || [];
  const grid = h('div', 'l2-grid');
  for (const n of nics) {
    const c = sec(n.name || 'NIC ' + n.id, 'id ' + n.id);
    const drops = Object.entries(n.drops || {}), bad = drops.filter(([, v]) => v > 0);
    c.append(kv([['Link', okWord(!!n.up, 'Up', 'Down')], ['MAC', copyBtn(n.mac)], ['MTU', n.mtu], ['Promiscuous', n.promiscuous ? 'yes' : 'no'], ['Spoofing', n.spoofing ? 'yes' : 'no'], ['Addresses', (n.addresses || []).join(', ') || '—'],
      ['Received', num(n.rx_packets) + ' pkts · ' + nbytes(n.rx_bytes)], ['Sent', num(n.tx_packets) + ' pkts · ' + nbytes(n.tx_bytes)]]));
    const dr = h('p', bad.length ? null : 'l2-mut');
    if (!bad.length) dr.textContent = 'No drops.';
    else for (const [k, v] of bad) {
      const s = dropSev(k), mark = sevMark(s.sev), b = h('span', 'l2-badge ' + (s.sev === 'error' ? 'bad' : s.sev === 'notable' ? 'warn' : ''), null, s.why ? { title: s.why } : null);
      if (mark) b.append(mark, ' ');
      b.append(k + ' · ' + num(v)); dr.append(b);
    }
    c.append(h('p', null, 'Drops by reason'), dr);
    for (const [k] of bad) { const s = dropSev(k); if (s.why) c.append(h('p', 'l2-mut', k + ': ' + s.why + '.')); }
    if (L2.zeros) for (const [k, v] of drops) if (!v) dr.append(h('span', 'l2-badge', k + ' · 0'));
    grid.append(c);
  }
  if (!nics.length) box.append(empty('No NICs reported', 'The stack lists its interfaces here once it is running.'));
  else box.append(grid);
  const st = L2.data.stats;
  const un = unhandledPanel(st, nics);
  if (un) box.append(un);
  if (st) {
    const g2 = h('div', 'l2-grid l2-wide');
    for (const k of STACK_PROTOS) {
      if (!st[k]) continue;
      const pairs = flat(st[k]), s = sec(k === 'ip' ? 'IP' : k.toUpperCase());
      let err = 0, note = 0;
      for (const [n, v] of pairs) { if (typeof v !== 'number' || v <= 0) continue; const sv = sevOf(k, n).sev; if (sv === 'error') err++; else if (sv === 'notable') note++; }
      if (err + note) { const b = h('span', 'l2-badge ' + (err ? 'bad' : 'warn')); b.append(sevMark(err ? 'error' : 'notable'), ' ' + (err + note) + ' need attention'); s.firstChild.append(b); }
      s.append(statTable(k, pairs, 'cnt-' + k)); g2.append(s);
    }
    box.append(h('h3', null, 'Protocol counters'), g2);
  }
  const rt = L2.data.routes;
  if (rt) {
    const rs = sec('Routes', 'forwarding ' + (rt.forwarding ? 'on' : 'off'));
    const dh = L2.data.dhcp, rng = dh && ip4(dh.range_start) != null && ip4(dh.range_end) != null ? [ip4(dh.range_start), ip4(dh.range_end)] : null;
    const all = rt.routes || [], by = { hosts: [], blocks: [], other: [] };
    for (const r of all) by[routeGroup(r, rng)].push(r);
    const cols = [
      { k: 'destination', label: 'Destination', get: r => r.destination, render: r => h('span', 'l2-mono', r.destination) }, { k: 'gateway', label: 'Gateway', get: r => r.gateway || '', render: r => h('span', 'l2-mono', r.gateway || 'on-link') },
      { k: 'nic', label: 'NIC', get: r => r.nic }, { k: 'metric', label: 'Order', num: true, tip: 'gVisor has no metric; this is the lookup order', get: r => r.metric }
    ];
    if (!all.length) rs.append(h('p', 'l2-mut', 'No routes.'));
    const many = all.length > 8;
    for (const [id, title, open] of [['other', 'Other', true], ['blocks', 'Dynamic range blocks', !many], ['hosts', 'Hosts', !many]]) {
      if (by[id].length) rs.append(group('routes-' + id, title, by[id], open, table(cols, by[id], { id: 'routes-' + id, sortId: 'routes', label: 'Routes: ' + title, def: { k: 'metric', dir: 1 } })));
    }
    if ((rt.addresses || []).length) rs.append(h('p', 'l2-mut', 'Addresses: ' + rt.addresses.map(a => a.nic + ' ' + a.address).join(' · ')));
    box.append(rs);
  }
  const nt = L2.data.nat;
  if (nt) {
    const ns = sec('NAT and filter rules', nt.conntrack_available ? 'conntrack available' : 'conntrack not available');
    ns.append(table([
      { k: 'table', label: 'Table', get: r => r.table }, { k: 'chain', label: 'Chain', get: r => r.chain }, { k: 'target', label: 'Target', get: r => r.target },
      { k: 'match', label: 'Match', wrap: true, get: r => r.match || '', render: r => h('span', 'l2-mono', r.match || '—') }, { k: 'hits', label: 'Hits', num: true, get: r => r.hits || 0, render: r => num(r.hits) }
    ], nt.rules || [], { id: 'nat', label: 'NAT rules', def: { k: 'hits', dir: -1 }, empty: h('p', 'l2-mut', 'No NAT rules installed.') }));
    box.append(ns);
  }
}
function renderCapture(box) {
  const s = sec('Packet capture', 'coming next');
  s.append(h('p', null, 'Per-NIC capture with a filter, decoded headers and pcap download is planned. Nothing is captured today and no endpoint exists yet. The controls below are a preview.'));
  const row = h('div', 'l2-strip');
  const nic = h('select', null, null, { disabled: '', 'aria-label': 'NIC to capture (not available yet)', title: 'available in a later phase' }); nic.append(h('option', null, 'NIC: app / bond / lan'));
  const f = h('input', null, null, { type: 'text', disabled: '', placeholder: 'Filter, for example host 10.78.0.12 and tcp port 443', 'aria-label': 'Capture filter (not available yet)', title: 'available in a later phase', size: '38' });
  const lim = h('input', null, null, { type: 'number', disabled: '', placeholder: 'Packet limit', 'aria-label': 'Packet limit (not available yet)', title: 'available in a later phase' });
  row.append(nic, f, lim, disabledBtn('Start'), disabledBtn('Stop'), disabledBtn('Download pcap'));
  s.append(row); box.append(s);
}
function renderEvents(box) {
  const arp = L2.data.arp, devs = ((L2.data.devices || {}).devices) || [];
  const es = sec('Device events', 'pick a device');
  const sel = h('select', null, null, { 'aria-label': 'Device to show events for', 'data-fk': 'evdev' });
  sel.append(h('option', null, 'Choose a device…', { value: '' }));
  for (const d of devs) { const o = h('option', null, deviceName(d) + ' · ' + d.mac, { value: d.mac }); if (d.mac === L2.evDev) o.selected = true; sel.append(o); }
  sel.onchange = () => { L2.evDev = sel.value; L2.sig = ''; kick(); };
  es.append(sel);
  if (!L2.evDev) es.append(h('p', 'l2-mut', devs.length ? 'Select a device to list its recorded events.' : 'No devices yet.'));
  else if (L2.detail && L2.detail.mac === L2.evDev) es.append(genericTable(L2.detail.d.events, 'ev-dev', 'Device events', ['at', 'type', 'kind', 'detail'], h('p', 'l2-mut', 'No events recorded for this device yet.')));
  else es.append(h('p', 'l2-mut', L2.errs['detail:' + L2.evDev] ? 'Could not load this device: ' + L2.errs['detail:' + L2.evDev].message : 'Loading…'));
  box.append(es);
  const rc = arp && arp.unanswered && arp.unanswered.recent || [];
  const us = sec('Recent unanswered frames', rc.length ? rc.length + ' recent' : '');
  us.append(rc.length ? table([
    { k: 'at', label: 'When', num: true, get: r => r.at || 0, render: r => tspan(r.at) }, { k: 'mac', label: 'MAC', get: r => r.mac, render: r => copyBtn(r.mac) },
    { k: 'reason', label: 'Reason', get: r => r.reason, render: r => h('span', 'l2-badge warn', '⚠ ' + r.reason) }
  ], rc, { id: 'unans', label: 'Recent unanswered frames', def: { k: 'at', dir: -1 } }) : h('p', 'l2-mut', 'Nothing unanswered recently.'));
  box.append(us);
  box.append(empty('Stack event stream: coming next', 'Neighbor changes, lease events, flow open and close and drops will stream here, filterable by MAC. Until then this view shows the per-device events and the unanswered frames above.'));
}
function renderSegment(box) {
  const s = L2.data.segment;
  if (!s) { loadFail(box, 'segment', 'segment state'); return; }
  const a = sec('Segment', s.segment_id || '');
  a.append(kv([['Revision', s.revision], ['Updated', tspan(s.updated_at)], ['Gateway', copyBtn(s.gateway)], ['MTU', s.mtu], ['DNS upstreams', ((s.dns || {}).upstreams || []).join(', ') || '—']]));
  box.append(a);
  const d = sec('DHCP settings'); const pairs = flat(s.dhcp); d.append(pairs.length ? kv(pairs.map(([k, v]) => [k.replace(/_/g, ' '), Array.isArray(v) ? v.join(', ') : v])) : h('p', 'l2-mut', 'No DHCP settings reported.')); box.append(d);
  const p = s.push || {}, ex = p.exits || [];
  const ps = sec('Sync to exits', p.configured ? ex.filter(e => e.in_sync).length + ' of ' + ex.length + ' in sync' : 'not configured');
  ps.append(kv([['Push configured', okWord(!!p.configured, 'Yes', 'No')], ['Last successful push', p.last_ok ? tspan(p.last_ok) : '—'], ['Last error', p.last_error ? h('span', 'l2-bad', '⚠ ' + p.last_error) : 'none']]));
  ps.append(table([
    { k: 'id', label: 'Exit', get: e => e.id }, { k: 'rev', label: 'Revision', num: true, get: e => e.revision },
    { k: 'sync', label: 'Sync', get: e => (e.in_sync ? 1 : 0), render: e => okWord(!!e.in_sync, 'In sync', 'Drifted') }
  ], ex, { id: 'exits', label: 'Exits', def: { k: 'sync', dir: 1 }, empty: h('p', 'l2-mut', p.configured ? 'No exits reported.' : 'No exits are configured, so nothing is pushed.') }));
  box.append(ps);
}
const RENDER = { devices: renderDevices, dhcp: renderDhcp, arp: renderArp, flows: renderFlows, stack: renderStack, capture: renderCapture, events: renderEvents, segment: renderSegment };

// ---------- render ----------
function render() {
  if (!visible()) return;
  const dv = L2.data.devices, c = (dv && dv.counts) || {}, seg = L2.data.segment;
  chipOn.textContent = '● ' + num(c.online) + ' online'; chipOff.textContent = '◌ ' + num(c.offline) + ' offline'; chipAttn.textContent = '⚠ ' + num(c.attention) + ' needs attention';
  chipOn.setAttribute('aria-pressed', L2.filter === 'online'); chipOff.setAttribute('aria-pressed', L2.filter === 'offline'); chipAttn.setAttribute('aria-pressed', L2.filter === 'attention');
  chipAttn.className = 'l2-chip' + (c.attention ? ' l2-warn' : '');
  filterSel.value = L2.filter; protoSel.value = L2.proto;
  filterSel.hidden = L2.view !== 'devices'; protoSel.hidden = L2.view !== 'flows'; expLabel.hidden = L2.view !== 'dhcp'; zeroLabel.hidden = L2.view !== 'stack' && L2.view !== 'dhcp'; reserveTip.hidden = L2.view !== 'devices';
  const exits = seg && seg.push && seg.push.exits || [];
  metaEl.textContent = seg ? 'rev ' + seg.revision + (seg.push && seg.push.configured ? ' · in sync ' + exits.filter(e => e.in_sync).length + '/' + exits.length + ' exits' : '') : '';
  for (const id in viewBtns) viewBtns[id].setAttribute('aria-selected', id === L2.view ? 'true' : 'false');
  // error banner: keep the data, say what failed
  const failed = Object.keys(L2.errs).filter(k => L2.errs[k] && !k.startsWith('detail:') && (!(k in PATHS) || k === 'devices' || k === 'segment' || NEEDS[L2.view].includes(k) || (k === 'flows' && L2.view === 'flows')));
  const netDown = failed.some(k => !L2.errs[k].status || L2.errs[k].status >= 500);
  if (failed.length) {
    banner.hidden = false;
    banner.textContent = netDown || failed.length >= 2 ? 'Backend unreachable, retrying… ' + (L2.okAt ? 'Showing data from ' + Math.max(0, Math.round((Date.now() - L2.okAt) / 1000)) + ' s ago.' : 'No data yet.') + ' (' + failed.map(k => k + ': ' + L2.errs[k].message).slice(0, 2).join('; ') + ')'
      : 'Could not refresh ' + failed.join(', ') + ' (' + L2.errs[failed[0]].message + '). Retrying.';
  } else { banner.hidden = true; banner.textContent = ''; }
  const sig = L2.view + '|' + L2.q + '|' + L2.filter + '|' + L2.expired + L2.zeros + L2.proto + '|' + L2.sel + '|' + L2.evDev + '|' + JSON.stringify(L2.sort) + '|' + JSON.stringify(L2.data) + (L2.view === 'stack' ? '|r' + L2.rateGen + '|' + Math.floor(Date.now() / 5000) : '') + (L2.view === 'events' && L2.detail ? JSON.stringify(L2.detail) : '') + (L2.view === 'events' ? JSON.stringify(L2.errs['detail:' + L2.evDev] && 1) : '');
  if (sig !== L2.sig) {
    L2.sig = sig;
    const fk = root.contains(document.activeElement) && content.contains(document.activeElement) ? document.activeElement.getAttribute('data-fk') : null;
    const top = scanPanel.scrollTop, box = h('div');
    try { RENDER[L2.view](box); } catch (e) { box.replaceChildren(empty('This view could not be drawn', String(e && e.message || e))); }
    content.replaceChildren(...box.childNodes);
    scanPanel.scrollTop = top;
    if (fk) { const n = content.querySelector('[data-fk="' + CSS.escape(fk) + '"]'); if (n) n.focus({ preventScroll: true }); }
  }
  drawerRender();
}
function setView(v) { if (L2.view === v) return; L2.view = v; L2.sig = ''; L2.fetched = null; render(); kick(); }
const rerender = () => { L2.sig = ''; render(); };
search.oninput = () => { L2.q = search.value; rerender(); };
filterSel.onchange = () => { L2.filter = filterSel.value; rerender(); };
protoSel.onchange = () => { L2.proto = protoSel.value; L2.sig = ''; kick(); };
expBox.onchange = () => { L2.expired = expBox.checked; rerender(); };
zeroBox.onchange = () => { L2.zeros = zeroBox.checked; rerender(); };
for (const [b, f] of [[chipOn, 'online'], [chipOff, 'offline'], [chipAttn, 'attention']]) b.onclick = () => { if (L2.view !== 'devices') setView('devices'); L2.filter = L2.filter === f ? 'all' : f; rerender(); };

// live relative times and lease countdowns, once a second, without redrawing the tables
setInterval(() => {
  if (!visible()) return;
  for (const list of [root.querySelectorAll('[data-ts]'), drawer.querySelectorAll('[data-ts]')]) for (const el of list) { const ts = Number(el.dataset.ts); if (ts) el.textContent = el.dataset.mode === 'cd' ? cd(ts) : rel(ts); }
}, 1000);

// ---------- keyboard ----------
document.addEventListener('keydown', e => {
  if (!visible() || e.ctrlKey || e.metaKey || e.altKey) return;
  const t = e.target, typing = t && (t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.tagName === 'SELECT' || t.isContentEditable);
  if (e.key === 'Escape') { if (L2.drawer) { closeDrawer(); e.preventDefault(); } else if (typing && t === search && search.value) { search.value = ''; L2.q = ''; rerender(); } return; }
  if (typing || L2.drawer) return;
  if (e.key === '/') { e.preventDefault(); search.focus(); search.select(); return; }
  if (L2.view !== 'devices') return;
  if (e.key === 'j' || e.key === 'k') {
    const rows = L2.rows; if (!rows.length) return;
    const i = rows.indexOf(L2.sel), n = Math.max(0, Math.min(rows.length - 1, i < 0 ? 0 : i + (e.key === 'j' ? 1 : -1)));
    L2.sel = rows[n]; rerender();
    const r = content.querySelector('[data-fk="' + CSS.escape('row:' + L2.sel) + '"]'); if (r) { r.focus(); r.scrollIntoView({ block: 'nearest' }); }
    e.preventDefault();
  } else if (e.key === 'Enter' && t && t.tagName === 'TR' && t.dataset.key) { openDrawer(t.dataset.key); e.preventDefault(); }
  else if (e.key === 'Enter' && (t === document.body || t === content) && L2.sel) { openDrawer(L2.sel); e.preventDefault(); }
});
})();
