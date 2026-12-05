// Connection quality panel (Network tab, under the Internet strip), modelled on the Cloudflare speed test result page:
// stat tiles, a Network Quality Score (streaming / gaming / video calls), box plots of the measured latencies,
// connection details, and a timestamped speed test with a re-run button. Everything shown comes from the status
// document the client already publishes; the box plots are built from samples this page collects once a second.
const qualityStyle = document.createElement('style');
qualityStyle.textContent = '.cq{border:1px solid #e1e5eb;border-radius:10px;padding:12px 14px;margin:10px 0}.cq h3{margin:0;font-size:12px;text-transform:uppercase;color:#7b8089}'
  + '.cq-head{display:flex;gap:12px;align-items:center;flex-wrap:wrap;margin-bottom:8px}.cq-head .cq-when{margin-left:auto;color:#7b8089;font-size:12px}'
  + '.cq-tiles{display:grid;grid-template-columns:repeat(auto-fit,minmax(150px,1fr));gap:10px;margin:6px 0 10px}.cq-tile{border-radius:10px;padding:10px 12px;background:#f4f6f9}'
  + '.cq-tile small{display:block;color:#7b8089;font-weight:600}.cq-tile b{display:block;font-size:28px;line-height:1.15;letter-spacing:-.02em;font-weight:600}.cq-tile b i{font-style:normal;font-size:13px;font-weight:400;color:#7b8089;margin-left:4px}'
  + '.cq-tile em{display:block;font-style:normal;font-size:12px;color:#7b8089;margin-top:2px}.cq-tile.down b{color:#f6821f}.cq-tile.up b{color:#8e6fd6}.cq-tile.good b{color:#2e9a1f}.cq-tile.fair b{color:#c98a00}.cq-tile.poor b{color:#c9302c}'
  + '.cq details{border:1px solid #e1e5eb;border-radius:10px;margin:8px 0;padding:0}.cq summary{cursor:pointer;padding:9px 12px;font-weight:600;list-style:none;display:flex;gap:8px;align-items:baseline}.cq summary::-webkit-details-marker{display:none}'
  + '.cq summary::after{content:"\\25BE";margin-left:auto;color:#7b8089}.cq details[open] summary::after{content:"\\25B4"}.cq summary small{font-weight:400;color:#7b8089}.cq-body{padding:2px 12px 12px}'
  + '.cq-score{display:grid;grid-template-columns:minmax(120px,1.2fr) repeat(3,1fr);gap:6px 12px;align-items:center}.cq-score .hd{color:#7b8089;font-size:12px;font-weight:600}.cq-score .st{color:#f6821f;letter-spacing:2px;font-size:16px;white-space:nowrap}.cq-score .st.off{color:#a3abb5;font-size:12px;letter-spacing:0}'
  + '.cq-kv{display:grid;grid-template-columns:max-content 1fr;gap:4px 14px}.cq-kv span:nth-child(odd){color:#7b8089}.cq-note{color:#7b8089;font-size:12px;margin-top:6px}.cq svg{max-width:100%}.cq svg text{fill:#6b7a82;font-size:10px}.cq svg .gl{stroke:rgba(20,50,60,.1)}'
  + '.cq-hist{width:100%;border-collapse:collapse;font-size:13px}.cq-hist td,.cq-hist th{text-align:left;padding:3px 8px 3px 0;color:inherit}.cq-hist th{color:#7b8089;font-weight:600}'
  + 'html[data-theme=dark] .cq,html[data-theme=dark] .cq details{border-color:#3a404b}html[data-theme=dark] .cq-tile{background:#262b33}html[data-theme=dark] .cq svg text{fill:#9fb0b8}html[data-theme=dark] .cq svg .gl{stroke:rgba(255,255,255,.08)}';
document.head.append(qualityStyle);

const qualityPanel = element('div', null, { class: 'cq', role: 'group', 'aria-label': 'Connection quality' });
internetStrip.after(qualityPanel);

// ---- samples for the box plots (kept in memory, newest 300 at one per second) ----
const QSAMPLES = new Map(), QMAX = 300;
let qPingAt = 0;
function qPush(key, label, value) {
  if (typeof value !== 'number' || !isFinite(value)) return;
  let s = QSAMPLES.get(key); if (!s) QSAMPLES.set(key, s = { label, v: [] });
  s.label = label; s.v.push(value); if (s.v.length > QMAX) s.v.shift();
}
function qCollect() {
  const d = current || {}; if (d.state !== 'running') return;
  for (const p of d.transport?.paths || []) if (p.healthy) qPush('path:' + p.slot, p.name || 'Link ' + p.slot, p.rtt_ms);
  const ex = (d.exit?.servers || []).find(s => s.active); if (ex) qPush('exit', 'Exit ' + exitHostname(ex.address), ex.rtt_ms);
  const ping = d.internet_ping; if (ping?.at && ping.at !== qPingAt) { qPingAt = ping.at; for (const r of ping.results || []) if (r.ok) qPush('ping:' + r.name, r.name, r.ms); }
}

// ---- statistics ----
function quantile(sorted, q) { if (!sorted.length) return null; const i = (sorted.length - 1) * q, lo = Math.floor(i), hi = Math.ceil(i); return sorted[lo] + (sorted[hi] - sorted[lo]) * (i - lo); }
function boxStats(values) {
  const a = [...values].sort((x, y) => x - y); if (a.length < 3) return null;
  const q1 = quantile(a, .25), med = quantile(a, .5), q3 = quantile(a, .75), iqr = q3 - q1, lo = q1 - 1.5 * iqr, hi = q3 + 1.5 * iqr;
  const inside = a.filter(v => v >= lo && v <= hi);
  return { n: a.length, q1, med, q3, min: inside[0], max: inside.at(-1), out: a.filter(v => v < lo || v > hi) };
}

// ---- Network Quality Score: 1 to 5 stars, thresholds stated in the tooltip ----
const clampStars = n => Math.max(1, Math.min(5, n));
function scoreGaming(rtt, jit, loss) {
  if (rtt == null) return null;
  let s = rtt < 25 ? 5 : rtt < 45 ? 4 : rtt < 70 ? 3 : rtt < 110 ? 2 : 1;
  if (jit != null) s -= jit > 20 ? 2 : jit > 8 ? 1 : 0;
  if (loss != null) s -= loss > 2 ? 2 : loss > 0.5 ? 1 : 0;
  return clampStars(s);
}
function scoreVideo(rtt, jit, loss, up) {
  if (rtt == null) return null;
  let s = rtt < 100 ? 5 : rtt < 150 ? 4 : rtt < 250 ? 3 : rtt < 400 ? 2 : 1;
  if (jit != null) s -= jit > 30 ? 2 : jit > 15 ? 1 : 0;
  if (loss != null) s -= loss > 3 ? 2 : loss > 1 ? 1 : 0;
  if (up != null) s = Math.min(s, up < 1 ? 1 : up < 2.5 ? 3 : up < 5 ? 4 : 5);
  return clampStars(s);
}
function scoreStreaming(down, loss) {
  if (down == null) return null;
  let s = down >= 25 ? 5 : down >= 15 ? 4 : down >= 8 ? 3 : down >= 3 ? 2 : 1;
  if (loss != null && loss > 2) s -= 1;
  return clampStars(s);
}
function starCell(n, hint) {
  const c = element('span', null, { class: 'st' + (n == null ? ' off' : '') });
  c.textContent = n == null ? hint || 'no data' : '★'.repeat(n) + '☆'.repeat(5 - n); return c;
}

// ---- speed test history (this browser profile only) ----
const QHIST_KEY = 'gamebond.speedtest.history';
function qHistory() { try { return JSON.parse(localStorage.getItem(QHIST_KEY) || '[]'); } catch (e) { return []; } }
function qRecord(last) {
  if (!last?.at) return;
  try { const h = qHistory(); if (h.some(x => x.at === last.at)) return; h.unshift({ at: last.at, down: last.down_mbps, up: last.up_mbps, ms: last.latency_ms }); localStorage.setItem(QHIST_KEY, JSON.stringify(h.slice(0, 10))); } catch (e) { /* history is a convenience only */ }
}

function qDetails(title, sub, open) {
  const d = element('details'); if (open) d.open = true;
  const s = element('summary'); s.append(title, element('small', sub || '')); d.append(s);
  const body = element('div', null, { class: 'cq-body' }); d.append(body); return [d, body];
}
function qTile(label, value, unit, note, cls) {
  const t = element('div', null, { class: 'cq-tile' + (cls ? ' ' + cls : '') });
  const b = element('b'); b.append(String(value)); if (unit) b.append(element('i', unit));
  t.append(element('small', label), b); if (note) t.append(element('em', note)); return t;
}
const qAvg = a => a.length ? a.reduce((x, y) => x + y, 0) / a.length : null;

function qBoxPlot(rows) {
  const W = 560, left = 130, right = 14, rowH = 34, H = rows.length * rowH + 24, plotW = W - left - right;
  const all = rows.flatMap(r => [r.box.max, ...r.box.out]), max = Math.max(50, ...all) * 1.08, x = v => left + Math.min(v, max) / max * plotW;
  const s = svg('svg', { viewBox: '0 0 ' + W + ' ' + H, role: 'img', 'aria-label': 'Latency distribution per measurement' });
  s.style.maxWidth = '720px';
  for (let i = 0; i <= 4; i++) { const gx = left + plotW * i / 4; s.append(svg('line', { class: 'gl', x1: gx, y1: 0, x2: gx, y2: H - 16 }), svg('text', { x: gx, y: H - 4, 'text-anchor': i === 0 ? 'start' : i === 4 ? 'end' : 'middle' }, Math.round(max * i / 4) + ' ms')); }
  rows.forEach((r, i) => {
    const cy = i * rowH + rowH / 2, b = r.box, col = r.color;
    s.append(svg('text', { x: 0, y: cy + 3 }, r.label + ' (' + b.n + ')'));
    s.append(svg('line', { x1: x(b.min), y1: cy, x2: x(b.max), y2: cy, stroke: col, 'stroke-width': 1 }), svg('line', { x1: x(b.min), y1: cy - 5, x2: x(b.min), y2: cy + 5, stroke: col }), svg('line', { x1: x(b.max), y1: cy - 5, x2: x(b.max), y2: cy + 5, stroke: col }));
    const box = svg('rect', { x: x(b.q1), y: cy - 8, width: Math.max(2, x(b.q3) - x(b.q1)), height: 16, rx: 2, fill: col, 'fill-opacity': .35, stroke: col }); box.append(svg('title', {}, r.label + '\nmedian ' + b.med.toFixed(1) + ' ms\nmiddle half ' + b.q1.toFixed(1) + '–' + b.q3.toFixed(1) + ' ms\nrange ' + b.min.toFixed(1) + '–' + b.max.toFixed(1) + ' ms\noutliers ' + b.out.length));
    s.append(box, svg('line', { x1: x(b.med), y1: cy - 8, x2: x(b.med), y2: cy + 8, stroke: col, 'stroke-width': 2 }));
    for (const o of b.out.slice(-40)) s.append(svg('circle', { cx: x(o), cy, r: 2, fill: col, 'fill-opacity': .8 }));
  });
  return s;
}

let qSig = '';
function renderQuality() {
  const d = current || {}, running = d.state === 'running', paths = (d.transport?.paths || []).filter(p => p.healthy), st = d.speedtest, last = st?.last, ping = d.internet_ping;
  qRecord(last);
  const sig = JSON.stringify([running, paths.map(p => [p.slot, Math.round(p.rtt_ms || 0), Math.round(p.rtt_jitter_ms || 0), p.quality?.Loss]), last, st?.running, ping?.at, internetBusy, Math.floor(Date.now() / 10000), [...QSAMPLES.values()].map(s => s.v.length)]);
  if (sig === qSig) return; qSig = sig;
  const openState = Array.from(qualityPanel.querySelectorAll('details'), x => x.open);
  qualityPanel.replaceChildren();

  // best link = lowest RTT; with duplication on, the faster copy is the one the game sees
  const rtts = paths.map(p => p.rtt_ms).filter(v => v != null), best = paths.slice().sort((a, b) => (a.rtt_ms ?? 1e9) - (b.rtt_ms ?? 1e9))[0];
  const lossPct = p => p?.quality?.Loss != null ? p.quality.Loss * 100 : null;
  const bondRtt = rtts.length ? Math.min(...rtts) : null, bondJit = best?.rtt_jitter_ms ?? null, bondLoss = paths.length ? Math.min(...paths.map(lossPct).filter(v => v != null), 100) : null;
  const ex = (d.exit?.servers || []).find(s => s.active), when = last?.at ? new Date(last.at * 1000) : null;

  const head = element('div', null, { class: 'cq-head' }); head.append(element('h3', 'Connection quality'));
  const run = action(st?.running ? 'Test running…' : 'Run speed test again', () => speedCall('start')); run.disabled = !running || internetBusy || !!st?.running; run.title = 'Re-runs the speed test across all links together';
  const shareText = () => {
    const stars = n => n == null ? 'n/a' : '★'.repeat(n) + '☆'.repeat(5 - n), f = v => v == null ? 'n/a' : v.toFixed(1);
    return ['GameBond connection quality' + (when ? ' (measured ' + when.toLocaleString() + ')' : ''),
      'Download ' + (last ? fmtMbps(last.down_mbps) : 'n/a') + ' · Upload ' + (last ? fmtMbps(last.up_mbps) : 'n/a'),
      'Latency ' + f(bondRtt) + ' ms · Jitter ' + f(bondJit) + ' ms · Loss ' + f(bondLoss) + ' %',
      'Streaming ' + stars(scoreStreaming(last?.down_mbps ?? null, bondLoss)) + ' · Gaming ' + stars(scoreGaming(bondRtt, bondJit, bondLoss)) + ' · Video calls ' + stars(scoreVideo(bondRtt, bondJit, bondLoss, last?.up_mbps ?? null)),
      'Exit ' + (ex ? exitHostname(ex.address) + ' (' + ex.address + ')' : 'none'),
      'Links ' + (d.transport?.paths || []).map(p => (p.name || p.slot) + ' ' + (p.healthy ? Math.round(p.rtt_ms) + ' ms' : 'down')).join(' · ')].join('\n');
  };
  const share = copyButton(shareText); share.title = 'Copy this result as text to share'; share.setAttribute('aria-label', 'Copy result');
  head.append(run, share, element('span', when ? 'Measured at ' + when.toLocaleTimeString() + ' · ' + ago(last.at) : 'No speed test yet', { class: 'cq-when' })); qualityPanel.append(head);

  // 1+2: tiles
  const tiles = element('div', null, { class: 'cq-tiles' });
  tiles.append(
    qTile('Download', last ? fmtMbps(last.down_mbps).split(' ')[0] : '—', last ? fmtMbps(last.down_mbps).split(' ')[1] : '', last ? 'all links together' : 'run a speed test', 'down'),
    qTile('Upload', last ? fmtMbps(last.up_mbps).split(' ')[0] : '—', last ? fmtMbps(last.up_mbps).split(' ')[1] : '', '', 'up'),
    qTile('Latency', bondRtt == null ? '—' : bondRtt.toFixed(1), 'ms', paths.map(p => (p.name || p.slot) + ' ' + Math.round(p.rtt_ms) + ' ms').join(' · ') || (running ? 'measuring…' : 'not connected'), bondRtt == null ? '' : bondRtt < 45 ? 'good' : bondRtt < 100 ? 'fair' : 'poor'),
    qTile('Jitter', bondJit == null ? '—' : bondJit.toFixed(1), 'ms', last?.jitter_ms ? 'under load ' + Math.round(last.jitter_ms) + ' ms' : 'best link', bondJit == null ? '' : bondJit < 8 ? 'good' : bondJit < 20 ? 'fair' : 'poor'),
    qTile('Packet loss', bondLoss == null ? '—' : bondLoss.toFixed(bondLoss < 10 ? 1 : 0), '%', 'on the best link', bondLoss == null ? '' : bondLoss < .5 ? 'good' : bondLoss < 2 ? 'fair' : 'poor'));
  qualityPanel.append(tiles);

  // 3: Network Quality Score (collapsible)
  const [scoreCard, scoreBody] = qDetails('Network Quality Score', 'streaming · gaming · video calls', true);
  const grid = element('div', null, { class: 'cq-score' }); for (const h of ['', 'Streaming', 'Gaming', 'Video calls']) grid.append(element('span', h, { class: 'hd' }));
  const row = (label, st1, st2, st3) => grid.append(element('span', label), starCell(st1, 'run speed test'), starCell(st2), starCell(st3));
  row('Bond (best link)', scoreStreaming(last?.down_mbps ?? null, bondLoss), scoreGaming(bondRtt, bondJit, bondLoss), scoreVideo(bondRtt, bondJit, bondLoss, last?.up_mbps ?? null));
  for (const p of paths) row(p.name || 'Link ' + p.slot, null, scoreGaming(p.rtt_ms ?? null, p.rtt_jitter_ms ?? null, lossPct(p)), scoreVideo(p.rtt_ms ?? null, p.rtt_jitter_ms ?? null, lossPct(p), null));
  scoreBody.append(grid, element('div', 'Streaming uses the last speed test (≥25 Mbps = 5 stars, ≥15 = 4, ≥8 = 3, ≥3 = 2). Gaming uses latency (<25 ms = 5, <45 = 4, <70 = 3, <110 = 2), minus a star for jitter above 8 ms or loss above 0.5%. Video calls tolerate more latency (<100 ms = 5) and need upload of 5 Mbps or more for 5 stars. Per-link rows leave streaming blank because the speed test measures all links together.', { class: 'cq-note' }));
  qualityPanel.append(scoreCard);

  // 4: box plots (collapsible)
  const palette = ['#0f7ae5', '#8e6fd6', '#f6821f', '#2e9a1f', '#c9302c', '#009aa8', '#b8860b'];
  const rows = [...QSAMPLES.entries()].map(([k, s], i) => ({ key: k, label: s.label, box: boxStats(s.v), color: palette[i % palette.length] })).filter(r => r.box);
  const [boxCard, boxBody] = qDetails('Latency measurements', rows.length ? rows.reduce((n, r) => n + r.box.n, 0) + ' samples this session' : 'collecting…', true);
  if (rows.length) boxBody.append(qBoxPlot(rows), element('div', 'Box = middle half of samples, bar = median, whiskers = normal range, dots = outliers. Links and the exit are sampled every second; Google, Microsoft and Cloudflare come from the internet ping.', { class: 'cq-note' }));
  else boxBody.append(element('div', running ? 'Collecting samples…' : 'Connect to collect samples.', { class: 'cq-note' }));
  qualityPanel.append(boxCard);

  // 5: connection details (collapsible)
  const standby = (d.exit?.servers || []).filter(s => !s.active);
  const [connCard, connBody] = qDetails('Connection details', ex ? 'via ' + exitHostname(ex.address) : '', false);
  const kv = element('div', null, { class: 'cq-kv' }), kvRow = (k, v) => kv.append(element('span', k), element('span', v));
  if (ex) {
    kvRow('Connected via', (String(ex.address).includes(':') ? 'IPv6' : 'IPv4') + ' to ' + exitHostname(ex.address) + ' (' + ex.address + ':' + ex.port + ')');
    kvRow('Exit state', ex.state + (ex.rtt_ms != null ? ' · ' + ex.rtt_ms.toFixed(1) + ' ms' : '') + (ex.hop_count ? ' · ' + ex.hop_count + ' hops' : ''));
    kvRow('Exit capacity', fmtMbps(ex.effective_mbps || 0) + ' effective of ' + fmtMbps(ex.capacity_mbps || 0));
    if (standby.length) kvRow('Standby', standby.map(s => exitHostname(s.address) + ' (' + s.state + ')').join(', '));
  } else kvRow('Exit', running ? 'none active' : 'not connected');
  for (const p of d.transport?.paths || []) kvRow('Link ' + (p.name || p.slot), (p.public_ip ? 'public IP ' + p.public_ip : 'public IP unknown') + (p.healthy ? '' : ' · down') + (p.local_addr ? ' · local ' + p.local_addr : ''));
  connBody.append(kv); qualityPanel.append(connCard);

  // 6: speed test history (collapsible)
  const hist = qHistory(), [histCard, histBody] = qDetails('Speed test history', hist.length ? hist.length + ' saved' : 'none yet', false);
  if (hist.length) {
    const t = element('table', null, { class: 'cq-hist' }), hr = element('tr'); for (const h of ['When', 'Down', 'Up', 'Latency', 'vs previous']) hr.append(element('th', h)); t.append(hr);
    hist.forEach((h, i) => { const tr = element('tr'), prev = hist[i + 1]; for (const v of [new Date(h.at * 1000).toLocaleString(), fmtMbps(h.down), fmtMbps(h.up), h.ms ? Math.round(h.ms) + ' ms' : '—', prev ? (h.down >= prev.down ? '▲ ' : '▼ ') + Math.abs(h.down - prev.down).toFixed(1) + ' Mbps' : '—']) tr.append(element('td', v)); t.append(tr); });
    histBody.append(t, element('div', 'Saved in this window only; use it to compare before and after a change.', { class: 'cq-note' }));
  } else histBody.append(element('div', 'Run a speed test to start a history.', { class: 'cq-note' }));
  qualityPanel.append(histCard);

  qualityPanel.querySelectorAll('details').forEach((x, i) => { if (openState[i] != null) x.open = openState[i]; });
}
qCollect(); renderQuality();
setInterval(() => { qCollect(); renderQuality(); }, 1000);
