// Network Scanner > Gateway: editor for gateway-config (docs/gateway-config.md section 6). Everything is a local draft until the
// user reviews the diff and applies it; an applied change stays pending until Confirm (or the daemon reverts it on its own timer).
// It polls /api/gw/state every 2 s while visible; the pending countdown ticks locally in between. Every string shown comes from the
// network or from files and is only ever written with textContent.
(function () {
'use strict';
const POLL_MS = 2000, TIMEOUT_MS = 20000;
const css = document.createElement('style');
css.textContent = [
  '.gw{--gw-line:#e1e5eb;--gw-soft:#f6f8fb;--gw-mut:#6b7480;--gw-ok:#00875a;--gw-warn:#a8651b;--gw-bad:#c0392b;--gw-acc:#2f6fdf;--gw-surf:#fff;--gw-bar:#dfe4ea;font-size:12px;line-height:1.45}',
  'html[data-theme=dark] .gw,html[data-theme=dark] .gw-dlg{--gw-line:#2f343d;--gw-soft:#1b1e24;--gw-mut:#98a1ad;--gw-ok:#3ecf8e;--gw-warn:#f0b34a;--gw-bad:#ff7a6e;--gw-acc:#8fb0ff;--gw-surf:#1a1d23;--gw-bar:#2f343d}',
  '.gw-dlg{--gw-line:#e1e5eb;--gw-soft:#f6f8fb;--gw-mut:#6b7480;--gw-ok:#00875a;--gw-warn:#a8651b;--gw-bad:#c0392b;--gw-acc:#2f6fdf;--gw-surf:#fff;--gw-bar:#dfe4ea}',
  '.gw [hidden],.gw[hidden],.gw-dlg [hidden]{display:none!important}.gw *,.gw-dlg *{box-sizing:border-box}',
  '.gw-tabs{display:flex;gap:2px;flex-wrap:wrap;border-bottom:1px solid var(--gw-line);margin:0 0 8px;align-items:center}.gw-tabs button[role=tab]{border:0;border-bottom:2px solid transparent;border-radius:0;background:transparent;padding:7px 10px;font-size:12px}.gw-tabs button[aria-selected=true]{border-bottom-color:var(--gw-acc);color:var(--gw-acc);font-weight:600}',
  '.gw-tabs .gw-dot{display:inline-block;min-width:16px;padding:0 4px;margin-left:5px;border-radius:8px;background:var(--gw-bad);color:#fff;font-size:10px;text-align:center}',
  '.gw-draft{margin-left:auto;display:flex;gap:8px;align-items:center;flex-wrap:wrap;padding:2px 0}.gw-dirty{color:var(--gw-warn);font-weight:600}.gw-clean{color:var(--gw-mut)}',
  '.gw button.gw-primary,.gw-dlg button.gw-primary{background:var(--gw-acc);border-color:var(--gw-acc);color:#fff}html[data-theme=dark] .gw button.gw-primary,html[data-theme=dark] .gw-dlg button.gw-primary{color:#10131a;background:var(--gw-acc)}.gw button.gw-danger,.gw-dlg button.gw-danger{border-color:var(--gw-bad);color:var(--gw-bad)}',
  '.gw button.gw-big{font-size:15px;font-weight:700;padding:11px 26px;border-radius:22px}.gw button.gw-big.gw-primary{background:var(--gw-ok);border-color:var(--gw-ok);color:#fff}html[data-theme=dark] .gw button.gw-big.gw-primary{background:var(--gw-ok);border-color:var(--gw-ok);color:#07140d}',
  '.gw button:focus-visible,.gw input:focus-visible,.gw select:focus-visible,.gw-dlg button:focus-visible,.gw-dlg input:focus-visible,.gw-dlg select:focus-visible{outline:2px solid var(--gw-acc);outline-offset:1px}',
  '.gw-pend{border:2px solid var(--gw-warn);border-radius:10px;padding:12px 14px;margin:0 0 10px;background:var(--gw-soft)}.gw-pend h3{margin:0 0 4px;font-size:15px;color:var(--gw-warn)}.gw-pend .gw-clock{font-size:26px;font-weight:700;font-variant-numeric:tabular-nums;color:var(--gw-warn)}.gw-pend .gw-clock.low{color:var(--gw-bad)}',
  '.gw-pend .gw-warnline{margin:4px 0 8px;font-weight:600}.gw-meter{height:6px;border-radius:3px;background:var(--gw-bar);overflow:hidden;margin:6px 0 10px}.gw-meter i{display:block;height:100%;background:var(--gw-warn)}.gw-pend .gw-row{display:flex;gap:12px;flex-wrap:wrap;align-items:center}',
  '.gw-note{border:1px solid var(--gw-warn);color:var(--gw-warn);border-radius:8px;padding:6px 10px;margin:0 0 8px}.gw-note.bad{border-color:var(--gw-bad);color:var(--gw-bad)}.gw-note.info{border-color:var(--gw-line);color:var(--gw-mut)}.gw-note .gw-inl{margin-left:8px}',
  '.gw-sec{border:1px solid var(--gw-line);border-radius:8px;padding:10px 12px;margin:0 0 12px;background:var(--gw-surf)}.gw-sec h3{margin:0 0 6px;font-size:13px;display:flex;gap:8px;align-items:center;flex-wrap:wrap}.gw-sec h3 small,.gw small{font-weight:400;color:var(--gw-mut)}.gw p{margin:4px 0}',
  '.gw-grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(220px,1fr));gap:12px}.gw-kv{display:grid;grid-template-columns:minmax(110px,max-content) 1fr;gap:2px 12px;margin:0}.gw-kv dt{color:var(--gw-mut)}.gw-kv dd{margin:0;overflow-wrap:anywhere}',
  '.gw-scroll{overflow-x:auto;border:1px solid var(--gw-line);border-radius:8px;margin:0 0 8px}.gw table{width:100%;border-collapse:collapse;min-width:560px}.gw th{padding:6px 8px;border-bottom:1px solid var(--gw-line);background:var(--gw-soft);font-weight:400;color:var(--gw-mut);white-space:nowrap;text-align:left;font-size:11px}.gw td{padding:5px 8px;border-bottom:1px solid var(--gw-line);vertical-align:middle;text-align:left}.gw tbody tr:last-child td{border-bottom:0}.gw td.num{text-align:right;font-variant-numeric:tabular-nums}',
  '.gw tr.gw-off td.gw-main{opacity:.55}.gw tr.gw-rowbad>td{background:color-mix(in srgb,var(--gw-bad) 8%,transparent)}.gw tr.gw-edit>td{background:var(--gw-soft)}.gw td.gw-act{white-space:nowrap;text-align:right}.gw td.gw-act button{padding:3px 9px;margin-left:3px}',
  '.gw-mono{font-family:Consolas,"Cascadia Mono",monospace;font-size:11.5px}.gw-mut{color:var(--gw-mut)}.gw-ok{color:var(--gw-ok)}.gw-warn{color:var(--gw-warn)}.gw-bad{color:var(--gw-bad)}',
  '.gw-badge,.gw-dlg .gw-badge{display:inline-block;border:1px solid var(--gw-line);border-radius:10px;padding:0 7px;font-size:11px;margin-right:4px}.gw-badge.ok{border-color:var(--gw-ok);color:var(--gw-ok)}.gw-badge.bad{border-color:var(--gw-bad);color:var(--gw-bad)}.gw-badge.warn{border-color:var(--gw-warn);color:var(--gw-warn)}.gw-badge.add{border-color:var(--gw-ok);color:var(--gw-ok)}.gw-badge.remove{border-color:var(--gw-bad);color:var(--gw-bad)}',
  '.gw-form{display:grid;grid-template-columns:repeat(auto-fill,minmax(170px,1fr));gap:8px 12px;align-items:start}.gw-f{display:flex;flex-direction:column;gap:2px;min-width:0}.gw-f>label,.gw-f>legend{color:var(--gw-mut);font-size:11px}.gw-f input[type=text],.gw-f input[type=number],.gw-f select{width:100%;padding:6px 8px}.gw-f input[type=checkbox]{width:16px;height:16px;margin:4px 0}.gw-f fieldset{border:0;margin:0;padding:0;display:flex;gap:10px;flex-wrap:wrap}.gw-f fieldset label{display:flex;gap:4px;align-items:center}',
  '.gw [aria-invalid=true]{border-color:var(--gw-bad)!important;outline:1px solid var(--gw-bad)}.gw-err{color:var(--gw-bad);font-size:11px}.gw-f small.gw-hint{color:var(--gw-mut);font-size:11px}',
  '.gw-problems{border:1px solid var(--gw-bad);border-radius:8px;padding:6px 10px;margin:0 0 10px;color:var(--gw-bad)}.gw-problems ul{margin:4px 0 0;padding-left:18px}.gw-problems button{border:0;background:transparent;padding:0;border-radius:0;color:inherit;text-align:left;text-decoration:underline;cursor:pointer}',
  '.gw-empty{border:1px dashed var(--gw-line);border-radius:8px;padding:16px;color:var(--gw-mut);text-align:center;margin:0 0 12px}.gw-empty b{display:block;color:inherit;margin-bottom:4px}.gw-tools{display:flex;gap:8px;flex-wrap:wrap;align-items:center;margin:0 0 8px}.gw-toast{color:var(--gw-ok);min-height:1.4em}',
  '.gw-ups{display:flex;flex-direction:column;gap:6px;max-width:420px}.gw-ups>button{align-self:flex-start}.gw h3.gw-h{margin:12px 0 6px;font-size:13px}.gw-up{display:flex;gap:6px;align-items:center}.gw-up .gw-f{flex:1}.gw .gw-sr{position:absolute;width:1px;height:1px;overflow:hidden;clip:rect(0 0 0 0);white-space:nowrap}',
  '.gw-dlg{border:1px solid var(--gw-line);border-radius:12px;padding:0;width:min(760px,96vw);max-height:92vh;color:inherit;background:var(--gw-surf);font:12px/1.45 Roboto,"Segoe UI",sans-serif}.gw-dlg::backdrop{background:#0007}.gw-dlg form{margin:0}.gw-dlg .gw-dh{padding:12px 16px;border-bottom:1px solid var(--gw-line)}.gw-dlg h2{margin:0;font-size:16px}.gw-dlg .gw-db{padding:12px 16px;overflow:auto;max-height:62vh}.gw-dlg .gw-df{padding:10px 16px;border-top:1px solid var(--gw-line);display:flex;gap:8px;justify-content:flex-end;flex-wrap:wrap}',
  '.gw-dlg table{width:100%;border-collapse:collapse}.gw-dlg td,.gw-dlg th{padding:4px 6px;border-bottom:1px solid var(--gw-line);text-align:left;vertical-align:top}.gw-dlg th{color:var(--gw-mut);font-weight:400;font-size:11px}.gw-dlg code{font-family:Consolas,"Cascadia Mono",monospace;font-size:11.5px;overflow-wrap:anywhere;white-space:pre-wrap}',
  '.gw-dlg .gw-f{display:flex;flex-direction:column;gap:2px;margin:8px 0}.gw-dlg .gw-f>label{color:var(--gw-mut);font-size:11px}.gw-dlg input,.gw-dlg select{padding:6px 8px;width:100%}.gw-dlg .gw-warnline{font-weight:600;color:var(--gw-warn);margin:8px 0}.gw-dlg .gw-bad{color:var(--gw-bad)}.gw-dlg .gw-mut{color:var(--gw-mut)}',
  '@media(max-width:600px){.gw-draft{margin-left:0;width:100%}.gw-pend .gw-clock{font-size:22px}}'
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
const btn = (label, cls, onClick, attrs) => { const b = h('button', cls, label, Object.assign({ type: 'button' }, attrs)); if (onClick) b.onclick = onClick; return b; };
const clone = o => JSON.parse(JSON.stringify(o));
let uidN = 0;
const fid = () => 'gw-f' + (++uidN);
function newId() {
  let s = '';
  try { s = Array.from(crypto.getRandomValues(new Uint8Array(4)), b => b.toString(16).padStart(2, '0')).join(''); } catch (e) { s = Math.floor(Math.random() * 0xffffffff).toString(16).padStart(8, '0'); }
  return 'r' + s;
}
let skew = 0;
const nowS = () => Date.now() / 1000 + skew;
function when(ts) {
  if (ts == null || ts === '' || ts === 0) return '—';
  const d = typeof ts === 'number' ? new Date((ts < 1e12 ? ts * 1000 : ts)) : new Date(ts);
  return isNaN(d) ? String(ts) : d.toLocaleString();
}
function clock(sec) { sec = Math.max(0, Math.ceil(sec)); return Math.floor(sec / 60) + ':' + String(sec % 60).padStart(2, '0'); }
function short(v) { let s; try { s = typeof v === 'string' ? JSON.stringify(v) : JSON.stringify(v); } catch (e) { s = String(v); } if (s === undefined) return '—'; return s.length > 220 ? s.slice(0, 217) + '…' : s; }
// the document without values the UI cannot tell apart from absent (omitempty), for the dirty check
function canon(v) {
  if (Array.isArray(v)) return v.map(canon);
  if (v && typeof v === 'object') { const o = {}; for (const k of Object.keys(v).sort()) { if (['revision', 'updated_at', 'note'].includes(k) && v.version != null) continue; const c = canon(v[k]); if (c === '' || c === false || c == null) continue; o[k] = c; } return o; }
  return v;
}
const canonStr = d => JSON.stringify(canon(d));
const ZONE_PICK = (any, gw) => () => { const o = []; if (any) o.push(['', 'any']); for (const z of ((G.draft && G.draft.firewall && G.draft.firewall.zones) || [])) if (z.name) o.push([z.name, z.name]); if (gw) o.push(['gateway', 'gateway (this device)']); return o; };
const VERDICT = [['accept', 'accept'], ['drop', 'drop'], ['reject', 'reject']];
const SECTIONS = [['overview', 'Overview'], ['firewall', 'Firewall'], ['portfw', 'Port forwards'], ['nat', 'NAT'], ['dns', 'DNS'], ['dhcp', 'DHCP'], ['history', 'History'], ['audit', 'Audit'], ['io', 'Import / Export']];
function sectionOf(path) {
  if (path.startsWith('firewall.port_forwards')) return 'portfw';
  if (path.startsWith('firewall.nat')) return 'nat';
  if (path.startsWith('firewall')) return 'firewall';
  if (path.startsWith('dns')) return 'dns';
  if (path.startsWith('dhcp')) return 'dhcp';
  return 'overview';
}

// ---------- state ----------
const G = { sec: 'overview', state: null, down: false, netErr: '', confirmed: null, source: '', draft: null, baseStr: '', errs: [], counters: {}, open: new Set(), history: null, audit: null, auditLimit: 100,
  key: '', busy: false, timer: null, stale: false, devices: null, histBusy: false, focusKey: '' };
const EMPTY_DOC = () => ({ version: 1, firewall: { defaults: { input: 'accept', forward: 'accept', output: 'accept' }, zones: [], forwardings: [], rules: [], port_forwards: [], nat: [] }, dns: { local_domain: '', upstreams: [], records: [] }, dhcp: { range_start: '', range_end: '', lease_seconds: 86400, leases: [] } });
const isDirty = () => !!G.draft && canonStr(G.draft) !== G.baseStr;
function ensureSec(name) { const d = G.draft, e = EMPTY_DOC(); if (!d[name]) d[name] = e[name]; return d[name]; }
function setAt(path, v) {
  const parts = path.split('.'); let o = ensureSec(parts[0]);
  for (let i = 1; i < parts.length - 1; i++) o = o[parts[i]] = o[parts[i]] || {};
  const last = parts[parts.length - 1];
  o[last] = v;
}
function getAt(path) { let o = G.draft; for (const p of path.split('.')) { if (o == null) return undefined; o = o[p]; } return o; }
function arrAt(path, create) { let a = getAt(path); if (!a && create) { const parts = path.split('.'); ensureSec(parts[0]); a = getAt(path); if (!a) { let o = G.draft; for (let i = 0; i < parts.length - 1; i++) o = o[parts[i]]; a = o[parts[parts.length - 1]] = []; } } return a || []; }

// ---------- api ----------
async function api(path, method, body) {
  const c = new AbortController(), t = setTimeout(() => c.abort(), TIMEOUT_MS);
  try {
    const r = await fetch('/api/gw/' + path, { method: method || 'GET', headers: H, cache: 'no-store', signal: c.signal, body: body === undefined ? undefined : JSON.stringify(body) });
    let d = null; try { d = await r.json(); } catch (e) { /* not JSON */ }
    if (!r.ok) { const er = new Error((d && d.error) || 'HTTP ' + r.status); er.status = r.status; er.data = d || {}; throw er; }
    return d || {};
  } catch (e) { if (e.name === 'AbortError') { const er = new Error('request timed out'); er.status = 0; er.data = {}; throw er; } throw e; } finally { clearTimeout(t); }
}

// ---------- skeleton ----------
const root = h('div', 'gw', null, { hidden: '' });
const downBanner = h('div', 'gw-note bad', null, { role: 'alert', hidden: '' });
const pend = h('section', 'gw-pend', null, { role: 'region', 'aria-label': 'Pending gateway change', hidden: '' });
const pendTitle = h('h3', null, 'Gateway change applied: waiting for your confirmation');
const pendClock = h('span', 'gw-clock', '', { role: 'timer', 'aria-live': 'off' });
const pendMeta = h('div', 'gw-mut');
const pendMeter = h('div', 'gw-meter', null, { 'aria-hidden': 'true' }), pendFill = h('i'); pendMeter.append(pendFill);
const pendWarn = h('p', 'gw-warnline', 'If you do not click Confirm in time, or if this window is closed, the gateway reverts to the previous configuration automatically.');
const pendConfirm = btn('Confirm change', 'gw-big gw-primary', () => doConfirm()), pendRevert = btn('Revert now', 'gw-big gw-danger', () => doRevert());
const pendRow = h('div', 'gw-row'); pendRow.append(pendClock, pendConfirm, pendRevert);
pend.append(pendTitle, pendMeta, pendMeter, pendWarn, pendRow);
const notice = h('div', 'gw-note', null, { role: 'status', hidden: '' });
const tabs = h('div', 'gw-tabs', null, { role: 'tablist', 'aria-label': 'Gateway sections' });
const tabBtns = {};
for (const [id, label] of SECTIONS) {
  const b = h('button', null, label, { type: 'button', role: 'tab', id: 'gw-tab-' + id, 'aria-controls': 'gw-panel', 'aria-selected': id === G.sec ? 'true' : 'false', tabindex: id === G.sec ? '0' : '-1' });
  b.onclick = () => setSection(id); tabBtns[id] = b; tabs.append(b);
}
tabs.addEventListener('keydown', e => {
  if (!e.target.matches('[role=tab]') || !['ArrowRight', 'ArrowLeft', 'Home', 'End'].includes(e.key)) return;
  const i = SECTIONS.findIndex(s => s[0] === G.sec); let n = i;
  if (e.key === 'ArrowRight') n = (i + 1) % SECTIONS.length; else if (e.key === 'ArrowLeft') n = (i + SECTIONS.length - 1) % SECTIONS.length; else n = e.key === 'Home' ? 0 : SECTIONS.length - 1;
  setSection(SECTIONS[n][0]); tabBtns[SECTIONS[n][0]].focus(); e.preventDefault();
});
const draftBar = h('div', 'gw-draft');
const dirtyEl = h('span', 'gw-clean', 'No draft changes', { role: 'status' });
const reviewBtn = btn('Review changes…', 'gw-primary', e => review(e.currentTarget)), discardBtn = btn('Discard draft', null, e => discard(e.currentTarget));
draftBar.append(dirtyEl, reviewBtn, discardBtn); tabs.append(draftBar);
const content = h('div', 'gw-content', null, { role: 'tabpanel', id: 'gw-panel', tabindex: '-1', 'aria-labelledby': 'gw-tab-overview' });
const live = h('div', 'gw-sr', null, { role: 'status', 'aria-live': 'polite' });
const toastEl = h('div', 'gw-toast', null, { role: 'status', 'aria-live': 'polite' });
root.append(downBanner, pend, notice, tabs, toastEl, content, live);
scanPanel.append(root);
const dlg = h('dialog', 'gw-dlg', null, { 'aria-labelledby': 'gw-dlg-title' });
document.body.append(dlg);
let toastTimer = 0;
function toast(msg) { toastEl.textContent = msg; clearTimeout(toastTimer); toastTimer = setTimeout(() => { toastEl.textContent = ''; }, 4000); }
function say(msg) { live.textContent = ''; setTimeout(() => { live.textContent = msg; }, 30); }

// ---------- sub-tab wiring (same pattern as widget_network.js) ----------
const gwSub = h('button', 'seg', 'Gateway', { role: 'tab', 'aria-selected': 'false' });
subTabs.append(gwSub);
gwSub.onclick = () => showScannerSub('gateway');
const showBefore = showScannerSub;
showScannerSub = function (which) {
  showBefore(which);
  const on = which === 'gateway';
  root.hidden = !on; gwSub.classList.toggle('active', on); gwSub.setAttribute('aria-selected', on ? 'true' : 'false');
  if (on) kick();
};
const selectBefore = selectTab;
selectTab = function (id) { selectBefore(id); if (id === 'scanner' && scannerSub === 'gateway') kick(); };
const visible = () => scannerSub === 'gateway' && !document.hidden && !!$('scanner') && $('scanner').classList.contains('active') && !root.hidden;
document.addEventListener('visibilitychange', () => { if (!document.hidden) kick(); });

// ---------- sections ----------
function setSection(id) {
  G.sec = id;
  for (const [k, b] of Object.entries(tabBtns)) { b.setAttribute('aria-selected', k === id ? 'true' : 'false'); b.tabIndex = k === id ? 0 : -1; }
  content.setAttribute('aria-labelledby', 'gw-tab-' + id);
  if (id === 'history') loadHistory(); if (id === 'audit') loadAudit();
  if (id === 'firewall' || id === 'portfw' || id === 'nat' || id === 'overview') pollCounters();
  render();
}
function render() {
  const keep = document.activeElement && content.contains(document.activeElement) ? document.activeElement.getAttribute('data-fk') : '';
  content.textContent = '';
  if (!G.draft) {
    if (G.down) content.append(emptyBox('Waiting for the client daemon', 'The daemon publishes its state every second. Your draft is kept in this page once it answers; nothing is lost while it is down.'));
    else if (G.confirmed === null && G.key) {
      const b = emptyBox('No configuration yet', 'The daemon has not published today’s effective defaults, so there is nothing to edit. Start from an empty document or import a file.');
      const row = h('div', 'gw-tools'); row.append(btn('Start from an empty document', 'gw-primary', () => { G.draft = EMPTY_DOC(); G.baseStr = ''; touch(true); }), btn('Import a file…', null, () => setSection('io')));
      content.append(b, row);
    } else content.append(emptyBox('Loading…', ''));
    if (G.sec === 'io' || G.sec === 'history' || G.sec === 'audit' || G.sec === 'overview') content.textContent = '', content.append(SEC[G.sec]());
  } else content.append(SEC[G.sec]());
  paintErrors();
  if (keep) { const el = content.querySelector('[data-fk="' + keep + '"]'); if (el) el.focus(); }
  updateBar();
}
function emptyBox(title, body) { const d = h('div', 'gw-empty'); d.append(h('b', null, title), h('span', null, body)); return d; }
function sec(title, sub) { const s = h('section', 'gw-sec'); const hd = h('h3', null, title); if (sub) hd.append(h('small', null, sub)); s.append(hd); return s; }
function kv(pairs) { const dl = h('dl', 'gw-kv'); for (const [k, v] of pairs) { const dd = h('dd'); if (v instanceof Node) dd.append(v); else dd.textContent = v == null || v === '' ? '—' : String(v); dl.append(h('dt', null, k), dd); } return dl; }
function chip(text, cls) { return h('span', 'gw-badge ' + (cls || ''), text); }

function problems(secId) {
  const list = G.errs.filter(e => sectionOf(e.path) === secId);
  if (!list.length) return document.createComment('');
  const box = h('div', 'gw-problems', null, { role: 'group', 'aria-label': 'Problems in this section' });
  box.append(h('b', null, list.length + (list.length === 1 ? ' problem to fix before applying' : ' problems to fix before applying')));
  const ul = h('ul');
  for (const e of list) {
    const li = h('li'), b = btn(e.path + ': ' + e.message, null, () => jumpTo(e.path));
    li.append(b); ul.append(li);
  }
  box.append(ul); return box;
}
function jumpTo(path) {
  let el = null, p = path;
  while (!el && p) { el = content.querySelector('[data-path="' + p.replace(/"/g, '') + '"]'); if (!el) { const m = p.match(/^(.*)(\.[^.\[\]]+|\[\d+\])$/); p = m ? m[1] : ''; } }
  if (!el) { const row = content.querySelector('[data-rowpath="' + (path.match(/^.*?\[\d+\]/) || [''])[0] + '"]'); if (row) row.querySelector('button')?.focus(); return; }
  el.scrollIntoView({ block: 'center' }); el.focus();
}
function paintErrors() {
  const by = {};
  for (const e of G.errs) (by[e.path] || (by[e.path] = [])).push(e.message);
  content.querySelectorAll('[data-path]').forEach(el => {
    const msgs = by[el.getAttribute('data-path')], box = el.closest('.gw-f'), m = box && box.querySelector('.gw-err');
    if (msgs) el.setAttribute('aria-invalid', 'true'); else el.removeAttribute('aria-invalid');
    if (m) { m.textContent = msgs ? msgs.join('; ') : ''; m.hidden = !msgs; }
  });
  content.querySelectorAll('tr[data-rowpath]').forEach(tr => {
    const p = tr.getAttribute('data-rowpath'), mine = G.errs.filter(e => e.path === p || e.path.startsWith(p + '.') || e.path.startsWith(p + '['));
    tr.classList.toggle('gw-rowbad', mine.length > 0);
    const s = tr.querySelector('.gw-rowerr'); if (s) { s.textContent = mine.length ? mine[0].message + (mine.length > 1 ? ' (+' + (mine.length - 1) + ' more)' : '') : ''; s.hidden = !mine.length; }
  });
  const counts = {}; for (const e of G.errs) { const s = sectionOf(e.path); counts[s] = (counts[s] || 0) + 1; }
  for (const [id, b] of Object.entries(tabBtns)) { let d = b.querySelector('.gw-dot'); if (counts[id]) { if (!d) { d = h('span', 'gw-dot'); b.append(d); } d.textContent = counts[id]; d.setAttribute('aria-label', counts[id] + ' problems'); } else if (d) d.remove(); }
  const hold = content.querySelector('.gw-problems'); // refresh the list when errors arrive without a re-render
  if (hold !== null || G.errs.some(e => sectionOf(e.path) === G.sec)) { const fresh = problems(G.sec); if (hold) hold.replaceWith(fresh); else if (fresh.nodeType === 1) content.prepend(fresh); else fresh.remove(); }
}

// field: {label, type:text|num|sel|chk|nics, get, set, options, hint, opt, path}
function field(o) {
  const id = fid(), box = h('div', 'gw-f');
  const errId = id + '-e';
  let input;
  if (o.type === 'sel') {
    input = h('select', null, null, { id });
    const opts = typeof o.options === 'function' ? o.options() : o.options, cur = o.get();
    let found = false;
    for (const [v, t] of opts.map(x => Array.isArray(x) ? x : [x, x])) { const op = h('option', null, t, { value: v }); if (v === cur) { op.selected = true; found = true; } input.append(op); }
    if (!found && cur != null) { const op = h('option', null, cur === '' ? '(none)' : String(cur) + ' (unknown)', { value: cur }); op.selected = true; input.append(op); }
    input.onchange = () => { o.set(input.value); touch(!!o.rerender); };
  } else if (o.type === 'chk') {
    input = h('input', null, null, { id, type: 'checkbox' }); input.checked = !!o.get();
    input.onchange = () => { o.set(input.checked); touch(!!o.rerender); };
  } else if (o.type === 'nics') {
    input = h('fieldset', null, null, { id, 'data-path': o.path });
    const lg = h('legend', null, o.label, { class: 'gw-sr' }); input.append(lg);
    for (const n of ['app', 'bond', 'lan']) { const l = h('label'), c = h('input', null, null, { type: 'checkbox' }); c.checked = (o.get() || []).includes(n); c.onchange = () => { const cur = new Set(o.get() || []); c.checked ? cur.add(n) : cur.delete(n); o.set(['app', 'bond', 'lan'].filter(x => cur.has(x))); touch(false); }; l.append(c, h('span', null, n)); input.append(l); }
  } else {
    input = h('input', null, null, { id, type: o.type === 'num' ? 'number' : 'text', autocomplete: 'off', spellcheck: 'false' });
    if (o.type === 'num') { input.min = '0'; input.step = '1'; }
    input.value = o.get() == null ? '' : o.get();
    input.oninput = () => { o.set(o.type === 'num' ? (input.value === '' ? 0 : parseInt(input.value, 10) || 0) : input.value); touch(false); };
  }
  if (o.path) input.setAttribute('data-path', o.path);
  if (o.fk) input.setAttribute('data-fk', o.fk);
  input.setAttribute('aria-describedby', errId + (o.hint ? ' ' + id + '-h' : ''));
  if (o.type !== 'nics') box.append(h('label', null, o.label, { for: id }), input); else box.append(h('span', null, o.label, { class: 'gw-mut', 'aria-hidden': 'true' }), input);
  if (o.hint) box.append(h('small', 'gw-hint', o.hint, { id: id + '-h' }));
  box.append(h('small', 'gw-err', null, { id: errId, hidden: '' }));
  return box;
}

// Generic table + inline row editor. o: {path,title,sub,cols:[[label,fn(item)->Node|string]],fields:[f(item,i,P)],make(),enabled,counters,reorder,name(item),empty}
function listEditor(o) {
  const s = sec(o.title, o.sub);
  const items = arrAt(o.path, false);
  if (!items.length) s.append(emptyBox(o.empty || 'Nothing here yet', ''));
  else {
    const wrap = h('div', 'gw-scroll'), t = h('table', null, null, { 'aria-label': o.title }), hd = h('thead'), tr = h('tr');
    const heads = [].concat(o.enabled ? ['On'] : [], o.cols.map(c => c[0]), o.counters ? ['Hits'] : [], ['']);
    for (const x of heads) tr.append(h('th', null, x, x === '' ? { 'aria-label': 'Actions' } : { scope: 'col' }));
    hd.append(tr); t.append(hd);
    const tb = h('tbody');
    items.forEach((it, i) => {
      const P = o.path + '[' + i + ']', isOpen = G.open.has(it) || G.errs.some(e => e.path.startsWith(P + '.') || e.path.startsWith(P + '['));
      const row = h('tr', it.enabled === false && o.enabled ? 'gw-off' : '', null, { 'data-rowpath': P });
      if (o.enabled) { const td = h('td'), c = h('input', null, null, { type: 'checkbox', 'aria-label': 'Enabled: ' + o.name(it), 'data-fk': 'on:' + P }); c.checked = it.enabled !== false; c.onchange = () => { it.enabled = c.checked; row.classList.toggle('gw-off', !c.checked); touch(false); }; td.append(c); row.append(td); }
      o.cols.forEach((c, ci) => { const td = h('td', ci === 0 ? 'gw-main' : ''), v = c[1](it); if (v instanceof Node) td.append(v); else td.textContent = v == null || v === '' ? '—' : String(v); if (ci === 0) td.append(h('small', 'gw-bad gw-rowerr', null, { hidden: '', style: 'display:block' })); row.append(td); });
      if (o.counters) { const td = h('td', 'num gw-mono', hitText(o.counters, it.id), { 'data-hit': o.counters + ':' + (it.id || '') }); row.append(td); }
      const act = h('td', 'gw-act');
      if (o.reorder) {
        const up = btn('▲', null, () => move(o, i, -1), { 'aria-label': 'Move ' + o.name(it) + ' up', title: 'Move up (Alt+Up)', 'data-fk': 'up:' + P }), dn = btn('▼', null, () => move(o, i, 1), { 'aria-label': 'Move ' + o.name(it) + ' down', title: 'Move down (Alt+Down)', 'data-fk': 'dn:' + P });
        if (i === 0) up.disabled = true; if (i === items.length - 1) dn.disabled = true;
        act.append(up, dn);
      }
      const ed = btn(isOpen ? 'Done' : 'Edit', null, () => { G.open.has(it) ? G.open.delete(it) : G.open.add(it); render(); }, { 'aria-expanded': isOpen ? 'true' : 'false', 'aria-label': (isOpen ? 'Close editor for ' : 'Edit ') + o.name(it), 'data-fk': 'ed:' + P });
      const del = btn('Delete', 'gw-danger', () => { items.splice(i, 1); G.open.delete(it); touch(true); say('Deleted ' + o.name(it)); }, { 'aria-label': 'Delete ' + o.name(it), 'data-fk': 'del:' + P });
      act.append(ed, del); row.append(act); tb.append(row);
      if (isOpen) {
        const er = h('tr', 'gw-edit'), td = h('td', null, null, { colspan: heads.length }), form = h('div', 'gw-form', null, { role: 'group', 'aria-label': 'Edit ' + o.name(it) });
        for (const f of o.fields) { const fo = f(it, i, P); if (fo) form.append(field(fo)); }
        td.append(form); er.append(td); tb.append(er);
      }
    });
    t.append(tb);
    if (o.reorder) t.addEventListener('keydown', e => { if (!e.altKey || (e.key !== 'ArrowUp' && e.key !== 'ArrowDown')) return; const tr = e.target.closest('tr[data-rowpath]'); if (!tr) return; const i = Number(tr.getAttribute('data-rowpath').match(/\[(\d+)\]$/)[1]); move(o, i, e.key === 'ArrowUp' ? -1 : 1); e.preventDefault(); });
    wrap.append(t); s.append(wrap);
  }
  const add = btn('+ Add ' + (o.noun || 'item'), null, () => { const it = o.make(); arrAt(o.path, true).push(it); G.open.add(it); touch(true); const f = content.querySelector('[data-path^="' + o.path + '[' + (arrAt(o.path).length - 1) + '"]'); if (f) f.focus(); }, { 'data-fk': 'add:' + o.path });
  s.append(add);
  return s;
}
function move(o, i, d) {
  const a = arrAt(o.path), j = i + d; if (j < 0 || j >= a.length) return;
  const it = a[i]; a.splice(i, 1); a.splice(j, 0, it); touch(true);
  const fk = (d < 0 ? 'up:' : 'dn:') + o.path + '[' + j + ']'; const el = content.querySelector('[data-fk="' + fk + '"]:not(:disabled)') || content.querySelector('[data-fk="' + (d < 0 ? 'dn:' : 'up:') + o.path + '[' + j + ']"]'); if (el) el.focus();
  say('Moved ' + o.name(it) + ' to position ' + (j + 1) + ' of ' + a.length);
}
function hitText(kind, id) { const c = G.counters && G.counters[kind] && id ? G.counters[kind][id] : null; return c ? Number(c.packets || 0).toLocaleString() : '—'; }
function updateHits() { content.querySelectorAll('[data-hit]').forEach(td => { const [k, id] = td.getAttribute('data-hit').split(':'); const c = G.counters && G.counters[k] && G.counters[k][id]; td.textContent = c ? Number(c.packets || 0).toLocaleString() : '—'; td.title = c ? Number(c.bytes || 0).toLocaleString() + ' bytes' : ''; }); }

function fd(label, k, extra, opt) { return (it, i, P) => Object.assign({ label, path: P + '.' + k, get: () => it[k], set: v => { if (opt && v === '') delete it[k]; else it[k] = v; } }, extra); }
const ZONES = ZONE_PICK(true, false);

const SEC = {};
SEC.overview = function () {
  const st = G.state || {}, s = sec('Gateway status');
  const defaults = st.defaults_in_effect;
  const pending = st.pending;
  s.append(kv([
    ['Mode', defaults ? 'Built-in defaults (no gateway configuration applied yet)' : G.state ? 'Managed by gateway-config' : '—'],
    ['Active revision', st.active_revision || '—'], ['Confirmed revision', st.confirmed_revision || '—'],
    ['Pending change', !G.state ? '—' : pending ? 'Revision ' + pending.revision + ' (see the banner above)' : 'None'],
    ['Last action', st.last_result && st.last_result.action ? st.last_result.action + (st.last_result.ok ? ' succeeded' : ' failed: ' + (st.last_result.error || 'unknown error')) + ' at ' + when(st.last_result.at) : '—'],
    ['Draft', !G.draft ? '—' : isDirty() ? 'Unsaved changes (use Review changes to apply)' : 'Matches the confirmed configuration']]));
  const ap = sec('Appliers', 'what the stack is actually enforcing'), grid = h('div', 'gw-grid');
  const names = Object.keys(st.appliers || {});
  if (!names.length) ap.append(h('p', 'gw-mut', 'No applier status published yet.'));
  for (const n of names) { const a = st.appliers[n] || {}, c = h('div', 'gw-sec'); c.append(h('h3', null, n), kv([['Health', h('span', a.ok === false ? 'gw-bad' : 'gw-ok', a.ok === false ? '○ Failing' : a.ok ? '● OK' : '—')], ['Rules', a.rules == null ? '—' : a.rules], ['Last error', a.error]])); grid.append(c); }
  if (names.length) ap.append(grid);
  const wrap = h('div'); wrap.append(problems('overview'), s, ap);
  if (!G.draft && !G.down && G.key) wrap.prepend(emptyBox('No configuration to edit yet', 'The daemon has not published today’s effective defaults. Open any editing tab to start from an empty document, or import a file.'));
  return wrap;
};
SEC.firewall = function () {
  const wrap = h('div'); wrap.append(problems('firewall'));
  const d = sec('Default policy', 'applies when no zone or rule matches'), form = h('div', 'gw-form');
  for (const k of ['input', 'forward', 'output']) form.append(field({ label: k[0].toUpperCase() + k.slice(1), type: 'sel', options: VERDICT, path: 'firewall.defaults.' + k, get: () => (getAt('firewall.defaults') || {})[k] || 'accept', set: v => setAt('firewall.defaults.' + k, v) }));
  d.append(form);
  const zones = listEditor({ path: 'firewall.zones', title: 'Zones', sub: 'groups of stack NICs (app, bond, lan)', noun: 'zone', name: z => 'zone ' + (z.name || '(unnamed)'), empty: 'No zones defined.',
    cols: [['Name', z => z.name], ['NICs', z => (z.nics || []).join(', ')], ['Input', z => z.input], ['Forward', z => z.forward], ['Masq', z => z.masq ? 'yes' : 'no']],
    make: () => ({ name: '', nics: [], input: 'accept', forward: 'accept', masq: false, mss_clamp: false }),
    fields: [fd('Name', 'name', { type: 'text' }), fd('NICs', 'nics', { type: 'nics' }), fd('Input', 'input', { type: 'sel', options: VERDICT }), fd('Forward', 'forward', { type: 'sel', options: VERDICT }), fd('Masquerade', 'masq', { type: 'chk' }), fd('MSS clamping', 'mss_clamp', { type: 'chk' })] });
  const fw = listEditor({ path: 'firewall.forwardings', title: 'Forwardings', sub: 'allowed zone to zone traffic', noun: 'forwarding', name: f => 'forwarding ' + (f.src || '?') + ' to ' + (f.dest || '?'), empty: 'No forwardings: zones cannot reach each other.',
    cols: [['From', f => f.src], ['To', f => f.dest]], make: () => ({ src: '', dest: '' }),
    fields: [fd('From zone', 'src', { type: 'sel', options: ZONE_PICK(false, false) }), fd('To zone', 'dest', { type: 'sel', options: ZONE_PICK(false, false) })] });
  const rules = listEditor({ path: 'firewall.rules', title: 'Traffic rules', sub: 'first match wins; order matters (Alt+Up / Alt+Down moves a row)', noun: 'rule', enabled: true, counters: 'rules', reorder: true, name: r => 'rule ' + (r.name || '(unnamed)'), empty: 'No traffic rules.',
    cols: [['Name', r => r.name], ['From → to', r => (r.src || 'any') + ' → ' + (r.dest || 'any')], ['Proto', r => r.proto], ['Match', r => [r.src_ip, r.src_mac, r.dest_ip ? '→ ' + r.dest_ip : '', r.src_port ? 'sport ' + r.src_port : '', r.dest_port ? 'dport ' + r.dest_port : ''].filter(Boolean).join(' ') || 'all'], ['Action', r => { const c = h('span', 'gw-badge ' + (r.target === 'accept' ? 'ok' : 'bad'), r.target || '?'); return c; }]],
    make: () => ({ id: newId(), name: '', enabled: true, src: '', dest: '', proto: 'any', target: 'drop' }),
    fields: [fd('Name', 'name', { type: 'text' }), fd('From zone', 'src', { type: 'sel', options: ZONES }), fd('To zone', 'dest', { type: 'sel', options: ZONE_PICK(true, true) }), fd('Protocol', 'proto', { type: 'sel', options: ['any', 'tcp', 'udp', 'icmp'] }),
      fd('Source IP / CIDR', 'src_ip', { type: 'text' }, true), fd('Source MAC', 'src_mac', { type: 'text', hint: 'aa:bb:cc:dd:ee:ff' }, true), fd('Destination IP / CIDR', 'dest_ip', { type: 'text' }, true),
      fd('Source ports', 'src_port', { type: 'text', hint: '80, 443, 8000-8100' }, true), fd('Destination ports', 'dest_port', { type: 'text', hint: '80, 443, 8000-8100' }, true), fd('Action', 'target', { type: 'sel', options: VERDICT }), fd('Log matches', 'log', { type: 'chk' })] });
  wrap.append(d, zones, fw, rules);
  return wrap;
};
SEC.portfw = function () {
  const wrap = h('div'); wrap.append(problems('portfw'));
  wrap.append(listEditor({ path: 'firewall.port_forwards', title: 'Port forwards', sub: 'inbound connections sent to a device on the LAN', noun: 'port forward', enabled: true, counters: 'port_forwards', name: p => 'port forward ' + (p.name || '(unnamed)'), empty: 'No port forwards.',
    cols: [['Name', p => p.name], ['From zone', p => p.src_zone], ['Proto', p => p.proto], ['Port', p => p.src_dport], ['To', p => (p.dest_ip || '?') + ':' + (p.dest_port || '?')]],
    make: () => ({ id: newId(), name: '', enabled: true, src_zone: '', proto: 'tcp', src_dport: '', dest_ip: '', dest_port: '' }),
    fields: [fd('Name', 'name', { type: 'text' }), fd('Source zone', 'src_zone', { type: 'sel', options: ZONE_PICK(false, false) }), fd('Protocol', 'proto', { type: 'sel', options: ['tcp', 'udp', 'tcpudp'] }), fd('External port', 'src_dport', { type: 'text', hint: 'N, N-M or a list' }), fd('Internal IP', 'dest_ip', { type: 'text' }), fd('Internal port', 'dest_port', { type: 'text' })] }));
  return wrap;
};
SEC.nat = function () {
  const wrap = h('div'); wrap.append(problems('nat'));
  wrap.append(listEditor({ path: 'firewall.nat', title: 'NAT rules', sub: 'masquerade or source NAT', noun: 'NAT rule', enabled: true, counters: 'nat', name: n => 'NAT rule ' + (n.name || '(unnamed)'), empty: 'No NAT rules.',
    cols: [['Name', n => n.name], ['Type', n => n.type], ['From', n => n.src_zone || 'any'], ['To', n => n.dest_zone || 'any'], ['Source / SNAT', n => [n.src_ip, n.snat_ip ? '→ ' + n.snat_ip : ''].filter(Boolean).join(' ')]],
    make: () => ({ id: newId(), name: '', enabled: true, type: 'masquerade' }),
    fields: [fd('Name', 'name', { type: 'text' }), fd('Type', 'type', { type: 'sel', options: ['masquerade', 'snat'] }), fd('Source zone', 'src_zone', { type: 'sel', options: ZONES }, true), fd('Destination zone', 'dest_zone', { type: 'sel', options: ZONES }, true), fd('Source IP / CIDR', 'src_ip', { type: 'text' }, true), fd('SNAT address', 'snat_ip', { type: 'text', hint: 'for type snat' }, true)] }));
  return wrap;
};
SEC.dns = function () {
  const wrap = h('div'); wrap.append(problems('dns'));
  const d = sec('Resolver'), form = h('div', 'gw-form');
  form.append(field({ label: 'Local domain', path: 'dns.local_domain', type: 'text', hint: 'for example lan', get: () => (getAt('dns') || {}).local_domain || '', set: v => setAt('dns.local_domain', v) }));
  d.append(form, h('h3', 'gw-h', 'Upstream servers'));
  const ups = h('div', 'gw-ups'), list = arrAt('dns.upstreams', false);
  if (!list.length) ups.append(h('p', 'gw-mut', 'No upstream servers: the current behaviour is kept.'));
  list.forEach((u, i) => { const r = h('div', 'gw-up'); r.append(field({ label: 'Upstream ' + (i + 1), path: 'dns.upstreams[' + i + ']', type: 'text', get: () => list[i], set: v => { list[i] = v; } }), btn('Remove', 'gw-danger', () => { list.splice(i, 1); touch(true); }, { 'aria-label': 'Remove upstream ' + (u || i + 1) })); ups.append(r); });
  ups.append(btn('+ Add upstream', null, () => { arrAt('dns.upstreams', true).push(''); touch(true); const f = content.querySelector('[data-path="dns.upstreams[' + (arrAt('dns.upstreams').length - 1) + ']"]'); if (f) f.focus(); }));
  d.append(ups);
  const recs = listEditor({ path: 'dns.records', title: 'Local records', sub: 'A and CNAME answers served on the LAN', noun: 'record', name: r => 'record ' + (r.name || '(unnamed)'), empty: 'No local DNS records.',
    cols: [['Name', r => r.name], ['Type', r => r.type], ['Value', r => r.value], ['TTL', r => r.ttl]],
    make: () => ({ id: newId(), name: '', type: 'A', value: '', ttl: 300 }),
    fields: [fd('Name', 'name', { type: 'text', hint: 'ps5.lan' }), fd('Type', 'type', { type: 'sel', options: ['A', 'CNAME'] }), fd('Value', 'value', { type: 'text', hint: 'IPv4 address or target name' }), fd('TTL (seconds)', 'ttl', { type: 'num' })] });
  wrap.append(d, recs);
  return wrap;
};
SEC.dhcp = function () {
  const wrap = h('div'); wrap.append(problems('dhcp'));
  const d = sec('Address pool'), form = h('div', 'gw-form');
  for (const [k, label, t, hint] of [['range_start', 'Range start', 'text', ''], ['range_end', 'Range end', 'text', ''], ['lease_seconds', 'Lease time (seconds)', 'num', '86400 is one day']])
    form.append(field({ label, path: 'dhcp.' + k, type: t, hint, get: () => (getAt('dhcp') || {})[k], set: v => setAt('dhcp.' + k, v) }));
  d.append(form);
  const tools = h('div', 'gw-tools'); tools.append(btn('Reserve from device…', null, e => pickDevice(e.currentTarget), { 'data-fk': 'pick' }));
  const leases = listEditor({ path: 'dhcp.leases', title: 'Static leases', sub: 'a device always gets the same address', noun: 'lease', name: l => 'lease ' + (l.name || l.mac || '(new)'), empty: 'No static leases.',
    cols: [['Name', l => l.name], ['MAC', l => h('span', 'gw-mono', l.mac || '')], ['IP', l => h('span', 'gw-mono', l.ip || '')]],
    make: () => ({ mac: '', ip: '', name: '' }),
    fields: [fd('Name', 'name', { type: 'text' }), fd('MAC address', 'mac', { type: 'text', hint: 'aa:bb:cc:dd:ee:ff, lower case' }), fd('IP address', 'ip', { type: 'text' })] });
  leases.insertBefore(tools, leases.lastChild);
  wrap.append(d, leases);
  return wrap;
};
SEC.history = function () {
  const s = sec('Revision history', 'last confirmed, reverted or failed documents'), wrap = h('div');
  const tools = h('div', 'gw-tools'); tools.append(btn('Refresh', null, () => loadHistory(true)));
  s.append(tools);
  if (G.history == null) s.append(emptyBox(G.down ? 'Daemon not reachable' : 'Loading…', ''));
  else if (!G.history.length) s.append(emptyBox('No history yet', 'Revisions appear here after the first apply.'));
  else {
    const wrapT = h('div', 'gw-scroll'), t = h('table', null, null, { 'aria-label': 'Revision history' }), tr = h('tr');
    for (const x of ['Revision', 'When', 'Who', 'State', 'Note', '']) tr.append(h('th', null, x, x ? { scope: 'col' } : { 'aria-label': 'Actions' }));
    t.append(h('thead')); t.firstChild.append(tr);
    const tb = h('tbody');
    for (const e of G.history.slice().sort((a, b) => b.revision - a.revision)) {
      const row = h('tr'), act = h('td', 'gw-act');
      const cur = e.revision === (G.state && G.state.active_revision);
      row.append(h('td', 'gw-mono', e.revision), h('td', null, when(e.at)), h('td', null, e.actor), h('td'), h('td', null, e.note));
      row.children[3].append(chip(e.state || '?', e.state === 'confirmed' ? 'ok' : e.state === 'failed' ? 'bad' : 'warn'), cur ? chip('active', 'ok') : document.createComment(''));
      act.append(btn('Diff vs current', null, ev => historyDiff(e, ev.currentTarget), { 'aria-label': 'Show differences between revision ' + e.revision + ' and the current configuration' }),
        btn('Restore…', null, ev => historyDiff(e, ev.currentTarget, true), { 'aria-label': 'Restore revision ' + e.revision, disabled: cur || e.state === 'failed' ? '' : null }));
      row.append(act); tb.append(row);
    }
    t.append(tb); wrapT.append(t); s.append(wrapT);
  }
  wrap.append(s); return wrap;
};
SEC.audit = function () {
  const s = sec('Audit log', 'newest first'), tools = h('div', 'gw-tools'), sel = h('select', null, null, { 'aria-label': 'Entries to show' });
  for (const n of [50, 100, 500]) { const o = h('option', null, 'Last ' + n, { value: n }); if (n === G.auditLimit) o.selected = true; sel.append(o); }
  sel.onchange = () => { G.auditLimit = Number(sel.value); loadAudit(); };
  tools.append(sel, btn('Refresh', null, () => loadAudit())); s.append(tools);
  if (G.audit == null) s.append(emptyBox(G.down ? 'Daemon not reachable' : 'Loading…', ''));
  else if (!G.audit.length) s.append(emptyBox('No audit entries yet', ''));
  else {
    const w = h('div', 'gw-scroll'), t = h('table', null, null, { 'aria-label': 'Audit log' }), tr = h('tr');
    for (const x of ['When', 'Who', 'Action', 'Revision', 'Result', 'Summary']) tr.append(h('th', null, x, { scope: 'col' }));
    t.append(h('thead')); t.firstChild.append(tr);
    const tb = h('tbody');
    for (const e of G.audit) { const r = h('tr'); r.append(h('td', null, when(e.at)), h('td', null, e.actor), h('td', null, e.action), h('td', 'gw-mono', e.revision || ''), h('td', e.ok === false ? 'gw-bad' : 'gw-ok', e.ok === false ? 'failed' + (e.error ? ': ' + e.error : '') : 'ok'), h('td', null, typeof e.diff_summary === 'string' ? e.diff_summary : e.diff_summary == null ? '' : short(e.diff_summary))); tb.append(r); }
    t.append(tb); w.append(t); s.append(w);
  }
  return s;
};
SEC.io = function () {
  const wrap = h('div'), ex = sec('Export'), im = sec('Import', 'loads a file into the draft; nothing is applied until you review it');
  const row = h('div', 'gw-tools');
  row.append(btn('Download active configuration', 'gw-primary', e => exportActive(e.currentTarget)), btn('Download draft', null, () => { if (!G.draft) return toast('No draft to download'); download('gateway-draft.json', JSON.stringify(G.draft, null, 2)); }));
  ex.append(row);
  const id = fid(), f = h('div', 'gw-f'), inp = h('input', null, null, { type: 'file', id, accept: '.json,application/json' });
  inp.onchange = () => { const file = inp.files[0]; inp.value = ''; if (file) importFile(file); };
  f.append(h('label', null, 'Configuration file (JSON, up to 1 MiB)', { for: id }), inp); im.append(f);
  wrap.append(ex, im); return wrap;
};

// ---------- draft ----------
let vTimer = 0, vSeq = 0;
function touch(structural) {
  if (structural) { G.errs = []; }
  clearTimeout(vTimer); vTimer = setTimeout(validate, 700);
  if (structural) render(); else updateBar();
}
function updateNotice() {
  notice.textContent = '';
  if (G.netErr) { notice.className = 'gw-note bad'; notice.append(h('span', null, 'Cannot reach the dashboard server: ' + G.netErr)); notice.hidden = false; return; }
  if (G.stale) { notice.className = 'gw-note'; notice.append(h('span', null, 'The device configuration changed after you started this draft. Review your changes carefully, or '), btn('reload and discard the draft', 'gw-inl', () => discard()), h('span', null, '.')); notice.hidden = false; return; }
  notice.hidden = true;
}
function updateBar() {
  updateNotice();
  const d = isDirty();
  dirtyEl.textContent = d ? '● Unsaved draft changes' : 'No draft changes';
  dirtyEl.className = d ? 'gw-dirty' : 'gw-clean';
  reviewBtn.disabled = !d; discardBtn.disabled = !d;
}
async function validate() {
  if (!G.draft || G.down) return;
  if (!isDirty()) { if (G.errs.length) { G.errs = []; paintErrors(); } return; }
  const seq = ++vSeq;
  let errs = null;
  try { const r = await api('validate', 'POST', { config: G.draft }); errs = r.errors || []; } catch (e) { if (e.status === 400 && e.data && e.data.errors) errs = e.data.errors; else return; }
  if (seq !== vSeq) return;
  G.errs = errs;
  const needOpen = errs.some(e => { const m = e.path.match(/^(.*)\[(\d+)\]/); if (!m) return false; const it = arrAt(m[1])[Number(m[2])]; return it && !G.open.has(it); });
  if (needOpen && !(document.activeElement && content.contains(document.activeElement) && /^(INPUT|SELECT)$/.test(document.activeElement.tagName))) render(); else paintErrors();
}
function resetDraft(cfg) { G.draft = cfg ? clone(cfg) : null; G.baseStr = cfg ? canonStr(cfg) : ''; G.errs = []; G.open = new Set(); G.stale = false; }
async function discard(opener) {
  if (isDirty() && !(await ask('Discard draft?', 'All unsaved edits in this draft are lost. The running configuration is not touched.', 'Discard draft', opener, true))) return;
  resetDraft(G.confirmed); render();
}

// ---------- dialogs ----------
let dlgOpener = null;
function openDlg(title, body, foot, opener) {
  dlg.textContent = '';
  const hd = h('div', 'gw-dh'); hd.append(h('h2', null, title, { id: 'gw-dlg-title' }));
  const bd = h('div', 'gw-db'); bd.append(body);
  const ft = h('div', 'gw-df'); for (const b of foot) ft.append(b);
  dlg.append(hd, bd, ft);
  dlgOpener = opener || document.activeElement;
  if (!dlg.open) dlg.showModal();
  return { head: hd, body: bd, foot: ft };
}
dlg.addEventListener('close', () => { const o = dlgOpener; dlgOpener = null; if (o && o.isConnected) o.focus(); if (dlg._done) { const f = dlg._done; dlg._done = null; f(false); } });
function closeDlg() { dlg._done = null; if (dlg.open) dlg.close(); }
function ask(title, text, okLabel, opener, danger) {
  return new Promise(res => {
    const ok = btn(okLabel, danger ? 'gw-danger' : 'gw-primary', () => { dlg._done = null; dlg.close(); res(true); }), cancel = btn('Cancel', null, () => dlg.close());
    openDlg(title, h('p', null, text), [cancel, ok], opener); dlg._done = res; cancel.focus();
  });
}
function errList(errs) {
  const ul = h('ul', 'gw-bad');
  for (const e of errs) ul.append(h('li', null, (e.path ? e.path + ': ' : '') + e.message));
  return ul;
}
function changeTable(changes) {
  if (!changes.length) return h('p', 'gw-mut', 'No differences.');
  const t = h('table', null, null, { 'aria-label': 'Changes' }), tr = h('tr');
  for (const x of ['Change', 'Path', 'Before', 'After']) tr.append(h('th', null, x, { scope: 'col' }));
  t.append(h('thead')); t.firstChild.append(tr);
  const tb = h('tbody');
  for (const c of changes) { const r = h('tr'), b = h('td'), a = h('td'); b.append(h('code', null, c.op === 'add' ? '' : short(c.before))); a.append(h('code', null, c.op === 'remove' ? '' : short(c.after))); const op = h('td'); op.append(chip(c.op, c.op === 'add' ? 'add' : c.op === 'remove' ? 'remove' : 'warn')); r.append(op, h('td', 'gw-mono', c.path), b, a); tb.append(r); }
  t.append(tb); return t;
}
function confirmSelect(id) { const s = h('select', null, null, { id }); for (const n of [30, 60, 90, 180, 300]) { const o = h('option', null, n + ' seconds', { value: n }); if (n === 90) o.selected = true; s.append(o); } return s; }

async function review(opener) {
  if (!G.draft) return;
  const body = h('div'); body.append(h('p', 'gw-mut', 'Checking the draft…'));
  const apply = btn('Apply', 'gw-primary', null, { disabled: '' }), cancel = btn('Cancel', null, () => closeDlg());
  openDlg('Review changes', body, [cancel, apply], opener); cancel.focus();
  let errs = [], changes = [];
  try {
    try { const v = await api('validate', 'POST', { config: G.draft }); errs = v.errors || []; } catch (e) { if (e.status === 400 && e.data && e.data.errors) errs = e.data.errors; else throw e; }
    G.errs = errs; paintErrors();
    if (!errs.length) changes = (await api('diff', 'POST', { config: G.draft })).changes || [];
  } catch (e) { body.textContent = ''; body.append(h('p', 'gw-bad', e.status === 503 ? 'The client daemon is not running or too old; nothing can be checked or applied right now.' : 'Could not check the draft: ' + e.message)); return; }
  body.textContent = '';
  if (errs.length) { body.append(h('p', 'gw-bad', errs.length + ' problem' + (errs.length === 1 ? '' : 's') + ' must be fixed first. Close this dialog to see them next to the fields.'), errList(errs)); return; }
  const pending = G.state && G.state.pending;
  body.append(h('p', null, changes.length + (changes.length === 1 ? ' change' : ' changes') + ' compared with the running configuration.'), changeTable(changes));
  const nf = h('div', 'gw-f'), nid = fid(), note = h('input', null, null, { id: nid, type: 'text', maxlength: '500', autocomplete: 'off' });
  nf.append(h('label', null, 'Note (kept in the history and audit log)', { for: nid }), note);
  const cf = h('div', 'gw-f'), cid = fid(), sel = confirmSelect(cid);
  cf.append(h('label', null, 'Confirm within', { for: cid }), sel);
  body.append(nf, cf, h('p', 'gw-warnline', 'This takes effect immediately. If you do not press Confirm before the time is up, the gateway reverts to the previous configuration automatically.'));
  const msg = h('p', 'gw-bad', null, { role: 'alert' }); body.append(msg);
  if (pending) { msg.textContent = 'A change is already pending. Confirm or revert it first.'; return; }
  if (!changes.length) { msg.textContent = 'Nothing to apply: the draft matches the running configuration.'; msg.className = 'gw-mut'; return; }
  apply.disabled = false; note.focus();
  apply.onclick = async () => {
    apply.disabled = true; apply.textContent = 'Applying…'; msg.textContent = '';
    try {
      await api('apply', 'POST', { config: G.draft, note: note.value, confirm_seconds: Number(sel.value) });
      G.baseStr = canonStr(G.draft); G.errs = [];
      closeDlg(); toast('Applied. Confirm within ' + sel.value + ' seconds or it reverts.'); say('Change applied. Confirm it before the countdown ends.');
      render(); pollNow();
    } catch (e) {
      apply.disabled = false; apply.textContent = 'Apply';
      if (e.status === 400 && e.data.errors) { G.errs = e.data.errors; paintErrors(); msg.textContent = (e.data.error || 'Validation failed') + ':'; msg.append(errList(e.data.errors)); }
      else if (e.status === 504) msg.textContent = 'The daemon did not answer. The change may not have been applied; check the Overview.';
      else msg.textContent = e.message;
    }
  };
}

async function doConfirm() {
  const p = G.state && G.state.pending; if (!p) return;
  pendConfirm.disabled = true;
  try { await api('confirm', 'POST', { revision: p.revision }); toast('Change confirmed.'); say('Change confirmed'); }
  catch (e) { toast(e.status === 409 ? 'That change is no longer pending.' : 'Confirm failed: ' + e.message); }
  pendConfirm.disabled = false; pollNow();
}
async function doRevert() {
  pendRevert.disabled = true;
  try { await api('revert', 'POST', {}); toast('Reverted to the previous configuration.'); say('Change reverted'); }
  catch (e) { toast('Revert failed: ' + e.message); }
  pendRevert.disabled = false; pollNow();
}

async function historyDiff(e, opener, restore) {
  const body = h('div'); body.append(h('p', 'gw-mut', 'Loading revision ' + e.revision + '…'));
  const close = btn('Close', null, () => closeDlg()), rest = btn('Restore…', 'gw-primary', () => restoreDlg(e, opener), { disabled: '' });
  openDlg('Revision ' + e.revision + ' compared with the current configuration', body, [close, rest], opener); close.focus();
  try {
    const doc = await api('history/' + encodeURIComponent(e.revision)), cfg = doc.config && typeof doc.config === 'object' && doc.version == null ? doc.config : doc;
    const d = await api('diff', 'POST', { config: cfg });
    body.textContent = ''; body.append(h('p', null, 'Restoring this revision would make these changes:'), changeTable(d.changes || [])); rest.disabled = !(d.changes || []).length;
    if (restore) rest.focus();
  } catch (er) { body.textContent = ''; body.append(h('p', 'gw-bad', er.message)); }
}
function restoreDlg(e, opener) {
  const body = h('div'), cf = h('div', 'gw-f'), cid = fid(), sel = confirmSelect(cid), msg = h('p', 'gw-bad', null, { role: 'alert' });
  cf.append(h('label', null, 'Confirm within', { for: cid }), sel);
  body.append(h('p', null, 'Restore revision ' + e.revision + (e.note ? ' (' + e.note + ')' : '') + ' as the running configuration?'), cf);
  if (isDirty()) body.append(h('p', 'gw-warn', 'You have unsaved draft changes. They are kept, but compare them against the restored configuration afterwards.'));
  body.append(h('p', 'gw-warnline', 'It applies immediately and reverts by itself unless you press Confirm in time.'), msg);
  const cancel = btn('Cancel', null, () => closeDlg()), go = btn('Restore', 'gw-primary', async () => {
    go.disabled = true;
    try { await api('restore', 'POST', { revision: e.revision, confirm_seconds: Number(sel.value) }); closeDlg(); toast('Restored. Confirm within ' + sel.value + ' seconds.'); say('Revision restored. Confirm it before the countdown ends.'); pollNow(); }
    catch (er) { go.disabled = false; msg.textContent = er.message; }
  });
  openDlg('Restore revision ' + e.revision, body, [cancel, go], opener); sel.focus();
}

async function pickDevice(opener) {
  const body = h('div'), q = h('input', null, null, { type: 'search', 'aria-label': 'Filter devices', placeholder: 'Filter by name, MAC or IP', autocomplete: 'off' }), list = h('div');
  body.append(q, list);
  const close = btn('Close', null, () => closeDlg());
  openDlg('Reserve an address for a device', body, [close], opener); q.focus();
  list.append(h('p', 'gw-mut', 'Loading devices…'));
  let devs = [];
  try { const r = await fetch('/api/l2/devices', { headers: H, cache: 'no-store' }); if (!r.ok) throw new Error('HTTP ' + r.status); devs = (await r.json()).devices || []; } catch (e) { list.textContent = ''; list.append(h('p', 'gw-bad', 'Could not load devices: ' + e.message)); return; }
  const draw = () => {
    const needle = q.value.trim().toLowerCase(); list.textContent = '';
    const rows = devs.filter(d => !needle || [d.name, d.mac, d.ip, d.vendor].some(v => String(v || '').toLowerCase().includes(needle)));
    if (!rows.length) { list.append(h('p', 'gw-mut', devs.length ? 'No device matches.' : 'No devices seen on the LAN yet.')); return; }
    const t = h('table', null, null, { 'aria-label': 'Devices' }), tr = h('tr');
    for (const x of ['Name', 'MAC', 'IP', 'Vendor', '']) tr.append(h('th', null, x, x ? { scope: 'col' } : { 'aria-label': 'Action' }));
    t.append(h('thead')); t.firstChild.append(tr);
    const tb = h('tbody'), have = new Set(arrAt('dhcp.leases').map(l => (l.mac || '').toLowerCase()));
    for (const d of rows) {
      const r = h('tr'), taken = have.has(String(d.mac).toLowerCase()), td = h('td');
      td.append(btn(taken ? 'Reserved' : 'Reserve', null, () => { arrAt('dhcp.leases', true).push({ mac: String(d.mac || '').toLowerCase(), ip: d.ip || '', name: d.name || d.vendor || '' }); G.open.add(arrAt('dhcp.leases').slice(-1)[0]); closeDlg(); touch(true); toast('Added a lease for ' + (d.name || d.mac) + '. Review the address, then apply.'); const nf = content.querySelector('[data-path="dhcp.leases[' + (arrAt('dhcp.leases').length - 1) + '].ip"]'); if (nf) nf.focus(); }, { disabled: taken ? '' : null, 'aria-label': (taken ? 'Already reserved: ' : 'Reserve ') + (d.name || d.mac) }));
      r.append(h('td', null, d.name), h('td', 'gw-mono', d.mac), h('td', 'gw-mono', d.ip), h('td', null, d.vendor), td); tb.append(r);
    }
    t.append(tb); list.append(t);
  };
  q.oninput = draw; draw();
}

// ---------- import / export ----------
function download(name, text, type) {
  const url = URL.createObjectURL(new Blob([text], { type: type || 'application/json' })), a = h('a', null, null, { href: url, download: name });
  document.body.append(a); a.click(); a.remove(); setTimeout(() => URL.revokeObjectURL(url), 2000);
}
async function exportActive() {
  try {
    const r = await fetch('/api/gw/export', { headers: H, cache: 'no-store' });
    if (!r.ok) { let d = null; try { d = await r.json(); } catch (e) { /* none */ } throw new Error((d && d.error) || 'HTTP ' + r.status); }
    const m = /filename="([^"]+)"/.exec(r.headers.get('Content-Disposition') || '');
    download(m ? m[1] : 'gateway-config.json', await r.text()); toast('Downloaded.');
  } catch (e) { toast('Export failed: ' + e.message); }
}
async function importFile(file) {
  if (file.size > 1 << 20) { toast('That file is larger than 1 MiB.'); return; }
  let doc;
  try { doc = JSON.parse(await file.text()); } catch (e) { toast('Not valid JSON: ' + e.message); return; }
  if (!doc || typeof doc !== 'object' || Array.isArray(doc) || doc.version !== 1) { toast('Not a gateway configuration (version 1 object expected).'); return; }
  if (isDirty() && !(await ask('Replace the draft?', 'Importing replaces your current unsaved draft with the contents of ' + file.name + '.', 'Replace draft', null, true))) return;
  G.draft = doc; if (!G.baseStr) G.baseStr = ''; G.errs = []; G.open = new Set();
  toast('Imported ' + file.name + ' into the draft. Review it, then apply.'); setSection('overview'); touch(true);
}

// ---------- pending banner ----------
let tickTimer = 0, lastSay = 0;
function showPending(p) {
  pend.hidden = !p;
  if (!p) { clearInterval(tickTimer); tickTimer = 0; return; }
  pendMeta.textContent = 'Revision ' + p.revision + ' applied ' + when(p.applied_at) + (p.note ? ' • ' + p.note : '');
  if (!tickTimer) { tickTimer = setInterval(tick, 250); }
  tick();
}
function tick() {
  const p = G.state && G.state.pending; if (!p) return;
  const left = (p.confirm_deadline || 0) - nowS(), total = p.timeout_seconds || 90;
  pendClock.textContent = left > 0 ? clock(left) : 'Reverting…';
  pendClock.classList.toggle('low', left < 15);
  pendFill.style.width = Math.max(0, Math.min(100, left / total * 100)) + '%';
  const secs = Math.ceil(left); if ([30, 10].includes(secs) && lastSay !== secs) { lastSay = secs; say(secs + ' seconds left to confirm the change'); }
  if (left <= -2 && Date.now() - tickPoll > 1500) { tickPoll = Date.now(); pollNow(); }
}
let tickPoll = 0;

// ---------- polling ----------
async function loadHistory(force) {
  if (G.histBusy && !force) return; G.histBusy = true;
  try { G.history = (await api('history')).history || []; } catch (e) { if (e.status === 503) G.history = G.history || null; } finally { G.histBusy = false; }
  if (G.sec === 'history') render();
}
async function loadAudit() { try { G.audit = (await api('audit?limit=' + G.auditLimit)).entries || []; } catch (e) { /* shown as loading */ } if (G.sec === 'audit') render(); }
async function pollCounters() { if (G.down || !G.state) return; try { G.counters = await api('counters'); updateHits(); } catch (e) { /* keep the last values */ } }
async function refreshConfig() {
  const r = await api('config');
  G.source = r.source || ''; G.confirmed = r.config || null;
  if (r.state) G.state = r.state;
  const pending = G.state && G.state.pending;
  if (pending) { if (!G.draft && G.confirmed) resetDraft(G.confirmed); return; }
  if (!G.draft || !isDirty()) resetDraft(G.confirmed);
  else if (G.afterPending) G.baseStr = canonStr(G.confirmed);
  else if (G.confirmed && G.confirmed.revision && G.seenRev && G.confirmed.revision !== G.seenRev) G.stale = true;
  G.afterPending = false; G.seenRev = G.confirmed && G.confirmed.revision;
}
function setDown(on, msg) {
  G.down = on;
  downBanner.hidden = !on;
  if (on) downBanner.textContent = 'Client daemon not running or too old. ' + (G.draft ? 'Your draft is kept in this page, but nothing can be checked or applied until the daemon answers.' : 'Nothing can be loaded until it answers.');
}
async function pollState() {
  let st;
  try { st = await api('state'); } catch (e) {
    if (e.status === 503) { if (!G.down) { setDown(true); showPending(null); render(); } } else { G.netErr = e.message; updateNotice(); }
    return;
  }
  G.netErr = ''; updateNotice();
  const wasDown = G.down; if (G.down) setDown(false);
  if (st.generated) skew = st.generated - Date.now() / 1000;
  const prevPending = G.state && G.state.pending ? G.state.pending.revision : 0;
  G.state = st;
  const p = st.pending || null;
  if (prevPending && !p) G.afterPending = true;
  showPending(p);
  const key = [st.confirmed_revision, st.active_revision, p ? p.revision : 0].join('/');
  const keyChanged = key !== G.key;
  if (keyChanged || wasDown || !G.draft) {
    G.key = key;
    try { await refreshConfig(); } catch (e) { /* retried next poll */ G.key = ''; }
    if (G.sec === 'history') loadHistory(true);
    render();
  } else if (G.sec === 'overview') { const sig = JSON.stringify([st.appliers, st.last_result, st.defaults_in_effect, isDirty(), G.errs.length, G.stale]); if (sig !== G.ovSig) { G.ovSig = sig; render(); } }
  if (G.sec === 'audit' && st.last_result && st.last_result.at !== G.auditAt) { G.auditAt = st.last_result.at; loadAudit(); }
  if (['firewall', 'portfw', 'nat', 'overview'].includes(G.sec)) pollCounters();
}
async function pollNow() { if (G.busy) { G.again = true; return; } clearTimeout(G.timer); await run(); }
async function run() {
  G.timer = null; if (!visible()) return;
  G.busy = true;
  try { await pollState(); } catch (e) { /* surfaced per request */ } finally { G.busy = false; }
  if (G.again) { G.again = false; G.timer = setTimeout(run, 0); return; }
  if (visible()) G.timer = setTimeout(run, POLL_MS);
}
function kick() { if (G.busy) return; clearTimeout(G.timer); G.timer = null; if (visible()) { run(); render(); } }
})();
