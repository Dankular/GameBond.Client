// Network Scanner > Security: the server services added after the first security release. Port forwards and
// dynamic DNS, remote access (WireGuard), traffic history, backup and restore, and the threat feed and signature
// cards of intrusion detection. Same rules as widget_security.js: settings are edited in the shared draft and
// applied together; the server's own wording is shown; everything the server sends is set with textContent.
SEC_SECTIONS.splice(4, 0, ['forwards', 'Port forwards & DDNS']);
SEC_SECTIONS.splice(6, 0, ['remote', 'Remote access'], ['history', 'Traffic history'], ['backup', 'Backup']);
SEC_EXTRA.forwards = secForwards; SEC_EXTRA.remote = secRemote; SEC_EXTRA.history = secHistory; SEC_EXTRA.backup = secBackup;

const svcBytes = n => { n = Number(n || 0); const u = ['B', 'KB', 'MB', 'GB', 'TB']; let i = 0; while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; } return (i ? n.toFixed(n >= 100 ? 0 : 1) : n) + ' ' + u[i]; };
const svcId = p => p + '-' + Date.now().toString(36) + Math.floor(Math.random() * 1296).toString(36);
const svcWrap = c => { const s = secEl('span', null, 'sec-cell'); s.append(c); return s; };
const svcFile = (accept, onText) => {
  const i = element('input', null, { type: 'file', accept, 'aria-label': 'Choose a file' });
  i.onchange = async () => { const f = i.files[0]; if (f) onText(await f.text(), f.name); };
  return i;
};
function svcDownload(name, text) {
  const a = element('a', null, { download: name, href: URL.createObjectURL(new Blob([text], { type: 'application/json' })) });
  document.body.append(a); a.click(); a.remove(); setTimeout(() => URL.revokeObjectURL(a.href), 2000);
}

// ---- port forwards and dynamic DNS ----
function secForwards(body) {
  const f = secDraft.firewall; f.port_forwards = f.port_forwards || [];
  const card = secCard('Port forwards', 'Let something on the internet reach a device behind the exit: connections to a port on the server\'s public address are passed to a device at 10.77.0.x. Your firewall rules still apply, and a deny rule beats a forward. The server refuses ports it uses itself (DNS, the bond, the admin portal).');
  if (!secDraft.firewall.enabled) card.append(secEl('p', 'The firewall is off. Forwards only work with the firewall on (Firewall tab).', 'sec-warn'));
  const [t, tb] = secTable(['On', 'Protocol', 'Public port', 'Device', 'Device port', 'Only from', 'Note', '']);
  const draw = () => {
    tb.replaceChildren();
    f.port_forwards.forEach((p, idx) => {
      const on = element('input', null, { type: 'checkbox', 'aria-label': 'Enable forward' }); on.checked = p.enabled !== false; on.onchange = () => secChange(() => { p.enabled = on.checked; });
      const dev = secText(p.target, v => { p.target = v.trim(); }, 'Device address', { placeholder: '10.77.0.3', size: 12 });
      const src = secText((p.sources || []).join(', '), v => { const l = secLines(v); if (l.length) p.sources = l; else delete p.sources; }, 'Only from these addresses', { placeholder: 'anywhere' });
      const rm = action('Remove', () => { secChange(() => f.port_forwards.splice(idx, 1)); draw(); });
      secRow(tb, [on, svcWrap(secSelect([['tcp', 'TCP'], ['udp', 'UDP']], p.proto || 'tcp', v => { p.proto = v; }, 'Protocol')),
        svcWrap(secNumber(p.public_port || '', v => { p.public_port = v; }, 'Public port', 1, 65535)), svcWrap(dev),
        svcWrap(secNumber(p.target_port || '', v => { p.target_port = v; }, 'Device port (blank = same)', 0, 65535)), svcWrap(src),
        svcWrap(secText(p.comment || '', v => { p.comment = v; }, 'Note')), rm]);
    });
    if (!f.port_forwards.length) { const tr = element('tr'), td = element('td', 'No forwards.', { colspan: 8 }); tr.append(td); tb.append(tr); }
  };
  draw();
  card.append(t);
  const add = action('Add a forward', () => { secChange(() => f.port_forwards.push({ id: svcId('fwd'), enabled: true, proto: 'tcp', public_port: 0, target: '', target_port: 0, comment: '' })); draw(); });
  card.append(secEl('p', 'Blank device port means the same as the public port. Up to 64 forwards; the server checks every entry and refuses the whole change if one is wrong. A removed forward does not end connections that are already open (Firewall tab, End open connections).', 'sec-note'), add);
  body.append(card);
  secDDNS(body);
}

function secDDNS(body) {
  const d = secDraft.ddns = secDraft.ddns || {}; d.generic = d.generic || {}; d.cloudflare = d.cloudflare || {};
  if (!d.provider) d.provider = 'cloudflare';
  const st = (secOv && secOv.ddns) || {};
  const badge = secBadgeEl(st.enabled ? (st.last_error ? 'Error' : 'On') : 'Off', st.enabled ? (st.last_error ? 'bad' : 'on') : '');
  const card = secCard('Dynamic DNS', 'Keeps a host name pointed at the exit\'s public address, so forwards and remote access keep working if the address changes. It only calls your provider when the address changes.', badge);
  const top = secEl('div', null, 'sec-row');
  top.append(secCheck('Keep my host name updated', d.enabled, v => { d.enabled = v; }),
    element('span', 'Provider'), secSelect([['cloudflare', 'Cloudflare DNS'], ['generic', 'Other (update URL)']], d.provider, v => { d.provider = v; draw(); }, 'Provider'),
    element('span', 'Check every'), secNumber(d.interval_seconds || 300, v => { d.interval_seconds = v; }, 'Seconds between checks', 30, 86400), element('span', 'seconds'));
  card.append(top);
  const detail = secEl('div');
  card.append(detail);
  const draw = () => {
    detail.replaceChildren();
    const r = secEl('div', null, 'sec-row');
    if (d.provider === 'cloudflare') {
      const c = d.cloudflare;
      r.append(element('span', 'Zone ID'), secText(c.zone_id, v => { c.zone_id = v.trim(); }, 'Cloudflare zone ID', { size: 30 }),
        element('span', 'Host name'), secText(c.record_name, v => { c.record_name = v.trim(); }, 'Host name to keep updated', { placeholder: 'home.example.com', size: 24 }),
        element('span', 'TTL'), secNumber(c.ttl || 1, v => { c.ttl = v; }, 'TTL seconds (1 = automatic)', 1, 86400),
        secCheck('Proxied through Cloudflare', c.proxied, v => { c.proxied = v; }));
      detail.append(r, secEl('p', 'The token needs permission to edit DNS records in that zone only.', 'sec-help'));
    } else {
      const g = d.generic;
      r.append(element('span', 'Update URL (https)'), secText(g.url, v => { g.url = v.trim(); }, 'Update URL', { placeholder: 'https://example.com/update?ip={ip}', size: 38 }),
        element('span', 'Method'), secSelect([['GET', 'GET'], ['POST', 'POST'], ['PUT', 'PUT']], g.method || 'GET', v => { g.method = v; }, 'HTTP method'),
        element('span', 'Token sent as'), secSelect([['bearer', 'Bearer header'], ['basic', 'Basic (needs user name)'], ['url', 'In the URL as {token}'], ['none', 'Not sent']], g.token_mode || 'bearer', v => { g.token_mode = v; }, 'How the token is sent'),
        element('span', 'User name'), secText(g.username || '', v => { g.username = v; }, 'User name', { size: 14 }),
        element('span', 'Success text'), secText(g.success_contains || '', v => { g.success_contains = v; }, 'Reply must contain', { size: 14 }));
      detail.append(r);
    }
    const tr = secEl('div', null, 'sec-row'), tok = element('input', null, { type: 'password', 'aria-label': 'Provider token', placeholder: st.token_set ? 'A token is saved (type to replace it)' : 'Paste the provider token', size: 36, autocomplete: 'off' });
    const save = action('Save token', async () => { if (!tok.value) return; if (await secRun('ddns_set_token', { token: tok.value }, 'Token saved on the server.')) tok.value = ''; });
    tr.append(tok, save, action('Remove token', () => secRun('ddns_clear_token', {}, 'Token removed.')), action('Update now', () => secRun('ddns_update_now', {}, 'Update requested.')));
    detail.append(tr, secEl('p', 'The token is stored on the server only, in a file only the server can read. It is never shown again, and it is not part of the settings or backups.', 'sec-help'));
    const s = secEl('p', null, 'sec-note');
    const when = u => (u && !String(u).startsWith('0001')) ? new Date(u).toLocaleString() : 'never';
    s.textContent = 'Public address ' + (st.public_ip || '—') + ' · published ' + (st.published_ip || '—') + ' · last update ' + when(st.last_update) + (st.last_error ? ' · error: ' + st.last_error : '');
    if (st.last_error) s.className = 'sec-bad';
    detail.append(s);
  };
  draw();
  body.append(card);
}

// ---- remote access ----
let svcRemote = null, svcRemoteErr = '', svcPeerOut = null;
function secRemote(body) {
  const card = secCard('Remote access (WireGuard)', 'Lets a phone or laptop outside reach the devices behind your exit over an encrypted WireGuard connection. A peer reaches the tunnel LAN (or only the zones you allow it), never the exit itself and never the internet through it.');
  body.append(card);
  const draw = () => {
    card.querySelectorAll('.svc-dyn').forEach(n => n.remove());
    const wrap = secEl('div', null, 'svc-dyn'); card.append(wrap);
    if (svcRemoteErr) { wrap.append(secEl('p', svcRemoteErr, 'sec-bad')); return; }
    const o = svcRemote; if (!o) { wrap.append(secEl('p', 'Loading…', 'sec-note')); return; }
    if (!o.enabled) {
      wrap.append(secEl('p', 'Remote access is off on this server. It is switched on in the server configuration (a "remote_access" section with the public endpoint), because it needs a public UDP port. Peers cannot be added until then.', 'sec-warn'));
      return;
    }
    wrap.append(secEl('p', 'Interface ' + o.interface + ' · UDP port ' + o.listen_port + ' · endpoint ' + (o.endpoint || '—') + ' · peers get ' + o.subnet + (o.active ? '' : ' · NOT RUNNING'), o.active ? 'sec-note' : 'sec-bad'));
    if (o.server_public_key) wrap.append(secEl('p', 'Server public key: ' + o.server_public_key, 'sec-note sec-pre'));
    const [t, tb] = secTable(['Name', 'Address', 'Reaches', 'Public key', '']);
    for (const p of o.peers || []) {
      const rm = action('Remove', async () => { if (!confirm('Remove ' + p.name + '? That device loses access at once.')) return; try { await secCall('remote-access/peers/remove', 'POST', { name: p.name }); secSay('Removed ' + p.name + '.'); await load(); } catch (e) { secSay(e.message, true); } });
      secRow(tb, [p.name, p.address, (p.allowed_zones && p.allowed_zones.length) ? p.allowed_zones.join(', ') : 'the whole LAN', secEl('span', (p.public_key || '').slice(0, 16) + '…', 'sec-pre'), rm]);
    }
    if (!(o.peers || []).length) { const tr = element('tr'), td = element('td', 'No peers yet.', { colspan: 5 }); tr.append(td); tb.append(tr); }
    wrap.append(t);
    const add = secEl('div', null, 'sec-row');
    const name = element('input', null, { type: 'text', placeholder: 'Name, for example dans-phone', 'aria-label': 'Peer name', size: 26 });
    const key = element('input', null, { type: 'text', placeholder: 'Public key (leave blank to generate one)', 'aria-label': 'Peer public key', size: 44 });
    const zones = element('input', null, { type: 'text', placeholder: 'Only these zones (blank = whole LAN)', 'aria-label': 'Allowed zones', size: 30 });
    add.append(name, key, zones, action('Add peer', async () => {
      try {
        const out = await secCall('remote-access/peers', 'POST', { name: name.value.trim(), public_key: key.value.trim(), allowed_zones: secLines(zones.value) });
        svcPeerOut = out.result || null; secSay('Added ' + name.value.trim() + '.'); await load();
      } catch (e) { secSay(e.message, true); }
    }));
    wrap.append(add, secEl('p', 'With a blank public key the server makes a key pair and shows the finished config once. It does not keep the private key.', 'sec-help'));
    if (svcPeerOut) {
      const cfg = svcPeerOut.config || svcPeerOut.qr_text || svcPeerOut.peer_config || '';
      const box = secCard('Peer configuration', 'Copy it into the WireGuard app on that device now. The private key in it is not stored anywhere else.');
      const ta = secEl('textarea', null, 'sec-text sec-pre', { readonly: 'readonly', spellcheck: 'false', 'aria-label': 'Peer configuration' }); ta.value = cfg || JSON.stringify(svcPeerOut, null, 2); ta.style.minHeight = '170px';
      box.append(ta, action('Copy', async () => { try { await navigator.clipboard.writeText(ta.value); secSay('Copied.'); } catch { ta.select(); } }), action('Close', () => { svcPeerOut = null; draw(); }));
      wrap.append(box);
    }
  };
  const load = async () => { try { svcRemote = await secCall('remote-access'); svcRemoteErr = ''; } catch (e) { svcRemoteErr = e.message; } draw(); };
  draw(); load();
}

// ---- traffic history ----
let svcHistRange = 86400, svcHistDevice = '';
function secHistory(body) {
  const h = secDraft.traffic = secDraft.traffic || {}; h.history = h.history || {};
  const cfg = h.history;
  const card = secCard('Traffic history', 'Keeps how much each device sent and received, by minute, hour and day, so you can see who used the connection and when. It stores totals only: no websites, no remote addresses, nothing from inside connections. Off by default.');
  const r = secEl('div', null, 'sec-row');
  r.append(secCheck('Record traffic history', cfg.enabled, v => { cfg.enabled = v; }),
    element('span', 'Keep minutes for'), secNumber(cfg.minute_hours || 48, v => { cfg.minute_hours = v; }, 'Hours of minute detail', 1, 336), element('span', 'hours, hours for'),
    secNumber(cfg.hourly_days || 30, v => { cfg.hourly_days = v; }, 'Days of hourly detail', 1, 400), element('span', 'days, days for'),
    secNumber(cfg.daily_days || 396, v => { cfg.daily_days = v; }, 'Days of daily detail', 1, 1500), element('span', 'days. At most'),
    secNumber(cfg.max_megabytes || 64, v => { cfg.max_megabytes = v; }, 'Disk limit in MB', 4, 1024), element('span', 'MB on disk.'));
  card.append(r, secEl('p', 'Devices are told apart by their tunnel address. Apply the change with the bar at the top.', 'sec-help'));
  body.append(card);
  const view = secCard('Usage');
  const ctl = secEl('div', null, 'sec-row'), out = secEl('div');
  const range = secSelect([['3600', 'Last hour'], ['86400', 'Last 24 hours'], ['604800', 'Last 7 days'], ['2592000', 'Last 30 days'], ['31536000', 'Last year']], String(svcHistRange), v => { svcHistRange = Number(v); refresh(); }, 'Time range');
  const dev = element('input', null, { type: 'text', placeholder: 'One device, for example 10.77.0.3', 'aria-label': 'Device', size: 26 }); dev.value = svcHistDevice; dev.onchange = () => { svcHistDevice = dev.value.trim(); refresh(); };
  ctl.append(range, dev, action('Refresh', () => refresh()));
  view.append(ctl, out); body.append(view);
  const refresh = async () => {
    out.replaceChildren(secEl('p', 'Loading…', 'sec-note'));
    const to = Math.floor(Date.now() / 1000), q = 'from=' + (to - svcHistRange) + '&to=' + to + (svcHistDevice ? '&device=' + encodeURIComponent(svcHistDevice) : '');
    let res;
    try { res = await secCall('traffic/history?' + q); } catch (e) { out.replaceChildren(secEl('p', e.message, 'sec-bad')); return; }
    out.replaceChildren();
    if (res.available === false) { out.append(secEl('p', 'History is off, or has not recorded anything yet. Turn it on above and apply.', 'sec-note')); return; }
    const tot = res.total || {};
    const tiles = secEl('div', null, 'sec-tiles');
    tiles.append(secTile('Downloaded', svcBytes(tot.down_bytes)), secTile('Uploaded', svcBytes(tot.up_bytes)), secTile('Packets', secNum((tot.down_packets || 0) + (tot.up_packets || 0))));
    out.append(tiles);
    const pts = res.points || [];
    if (pts.length) {
      const max = Math.max(1, ...pts.map(p => (p.down_bytes || 0) + (p.up_bytes || 0)));
      const bars = secEl('div'); bars.style.cssText = 'display:flex;align-items:flex-end;gap:1px;height:90px;margin:8px 0;border-bottom:1px solid #cfd5dd';
      bars.setAttribute('role', 'img'); bars.setAttribute('aria-label', 'Traffic over time');
      for (const p of pts.slice(-240)) {
        const b = element('div'); const v = (p.down_bytes || 0) + (p.up_bytes || 0);
        b.style.cssText = 'flex:1;min-width:1px;background:#0f7ae5;height:' + Math.max(1, Math.round(v / max * 88)) + 'px'; b.title = new Date(p.t * 1000).toLocaleString() + ' · ' + svcBytes(v);
        bars.append(b);
      }
      out.append(bars);
    }
    const [lt, lb] = secTable(['Kind of traffic', 'Down', 'Up']);
    for (const s of res.by_label || []) secRow(lb, [s.label, svcBytes(s.down_bytes), svcBytes(s.up_bytes)], [1, 2]);
    out.append(lt);
    if ((res.by_device || []).length) {
      const [dt, db] = secTable(['Device', 'Down', 'Up']);
      for (const s of res.by_device) secRow(db, [s.device, svcBytes(s.down_bytes), svcBytes(s.up_bytes)], [1, 2]);
      out.append(dt);
    }
  };
  refresh();
}

// ---- backup and restore ----
let svcArchive = null, svcArchiveName = '', svcCheck = null;
function secBackup(body) {
  const dl = secCard('Back up this server', 'Saves the server\'s configuration, including every security setting, to one file. By default passwords, keys and tokens are blanked out, so the file is safe to keep around. Include them only for a full copy you will store somewhere private.');
  const row = secEl('div', null, 'sec-row'), withSecrets = secEl('input', null, { type: 'checkbox', 'aria-label': 'Include secrets' });
  const lab = secEl('label'); lab.append(withSecrets, element('span', 'Include passwords, keys and tokens'));
  const get = action('Download backup', async () => {
    try { const a = await secCall('backup' + (withSecrets.checked ? '?include_secrets=true' : '')); svcDownload('gamebond-backup-' + new Date().toISOString().replace(/[:.]/g, '-') + '.json', JSON.stringify(a)); secSay('Backup downloaded' + (withSecrets.checked ? ' WITH secrets: keep it private.' : '.')); }
    catch (e) { secSay(e.message, true); }
  });
  row.append(lab, get); dl.append(row); body.append(dl);

  const rs = secCard('Restore from a backup', 'Choose a backup file to see what would change. Nothing is touched until you confirm. A configuration the server refuses changes nothing. Administrator accounts and passwords are never replaced by a restore, and the server must be restarted afterwards for the restored settings to take effect.');
  const out = secEl('div');
  const draw = () => {
    out.replaceChildren();
    if (!svcArchive) return;
    out.append(secEl('p', 'File: ' + svcArchiveName, 'sec-note'));
    if (!svcCheck) return;
    if (!svcCheck.ok) { out.append(secEl('p', svcCheck.error || 'The server refused this file.', 'sec-bad')); return; }
    const s = svcCheck.summary || {};
    out.append(secEl('p', 'This file is valid. It would add ' + (s.added || []).length + ', remove ' + (s.removed || []).length + ' and change ' + (s.changed || []).length + ' settings (' + (s.unchanged || 0) + ' stay as they are).' + (s.admin_block ? ' Administrator accounts in the file differ and are kept as they are now.' : ''), 'sec-ok'));
    const list = secEl('div', null, 'sec-list sec-pre');
    for (const [k, v] of [['Added', s.added], ['Removed', s.removed], ['Changed', s.changed]]) for (const p of v || []) list.append(secEl('div', k + '  ' + p));
    if (list.childNodes.length) out.append(list);
    out.append(action('Restore now', async () => {
      if (!confirm('Replace this server\'s settings with the ones in the backup? The server needs a restart afterwards.')) return;
      try { const r = await secCall('backup/restore', 'POST', { archive: svcArchive }); svcCheck = null; svcArchive = null; secSay('Restored. ' + (r.summary && r.summary.restart_required ? 'Restart the server to apply it.' : '')); draw(); }
      catch (e) { secSay(e.message, true); }
    }));
  };
  rs.append(svcFile('.json,application/json', async (text, name) => {
    try { svcArchive = JSON.parse(text); } catch { svcArchive = null; svcCheck = { ok: false, error: 'That is not a backup file.' }; svcArchiveName = name; draw(); return; }
    svcArchiveName = name;
    try { svcCheck = await secCall('backup/validate', 'POST', { archive: svcArchive }); } catch (e) { svcCheck = { ok: false, error: e.message }; }
    draw();
  }), out);
  body.append(rs); draw();
}

// ---- intrusion detection: threat feeds and signatures (added under the existing detector list) ----
const svcBaseIDS = secIDS;
secIDS = function (body) {
  svcBaseIDS(body);
  const i = secDraft.ids;
  const feed = i.threat_feed = i.threat_feed || { enabled: false, sources: [], refresh_hours: 12 }; feed.sources = feed.sources || [];
  const sig = i.signatures = i.signatures || { enabled: false, rules: [] }; sig.rules = sig.rules || [];
  const st = (secOv && secOv.ids) || {};

  const fc = secCard('Threat feeds', 'Lists of addresses known for attacks or malware (IP and CIDR lists). Traffic to or from a listed address raises an alert, and is blocked only if you set both the mode and the "Threat feed match" detector to block. Feeds are downloaded over HTTPS when this is on. Shared hosting and CDN addresses can appear on lists, so add your DNS servers to the never-block list.');
  const top = secEl('div', null, 'sec-row');
  top.append(secCheck('Use threat feeds', feed.enabled, v => { feed.enabled = v; }), element('span', 'Refresh every'), secNumber(feed.refresh_hours || 12, v => { feed.refresh_hours = v; }, 'Hours between refreshes', 1, 168), element('span', 'hours'));
  const [ft, fb] = secTable(['Name', 'Web address (https)', 'Loaded', '']);
  const statusById = {}; for (const s of st.threat_feeds || []) statusById[s.id] = s;
  const drawFeeds = () => {
    fb.replaceChildren();
    feed.sources.forEach((s, idx) => {
      const rs = statusById[s.id];
      const loaded = rs ? (rs.error ? rs.error : secNum(rs.entries) + ' addresses') : '—';
      secRow(fb, [svcWrap(secText(s.id, v => { s.id = v.trim(); }, 'Feed name', { size: 14 })), svcWrap(secText(s.url || '', v => { s.url = v.trim(); }, 'Feed address', { placeholder: 'https://…', size: 46 })),
        secEl('span', loaded, rs && rs.error ? 'sec-bad' : ''), action('Remove', () => { secChange(() => feed.sources.splice(idx, 1)); drawFeeds(); })]);
    });
    if (!feed.sources.length) { const tr = element('tr'), td = element('td', 'No feeds added.', { colspan: 4 }); tr.append(td); fb.append(tr); }
  };
  drawFeeds();
  fc.append(top, ft, action('Add a feed', () => { secChange(() => feed.sources.push({ id: svcId('feed'), url: '' })); drawFeeds(); }));
  body.append(fc);

  const sc = secCard('Signatures', 'Rules that look for known bad names and requests that are visible in the clear: a server name in a TLS connection, a web request, or a DNS question. They alert by default. They cannot see inside a connection that is split across packets, or DNS that does not use your resolver (DNS over HTTPS).');
  const st2 = secEl('div', null, 'sec-row');
  st2.append(secCheck('Use signature rules', sig.enabled, v => { sig.enabled = v; }));
  if (st.signature_rules != null) st2.append(secEl('span', secNum(st.signature_rules) + ' rules loaded', 'sec-note'));
  if (st.signature_error) st2.append(secEl('span', st.signature_error, 'sec-bad'));
  const [rt, rb] = secTable(['On', 'Looks at', 'Matching', 'Pattern', 'Severity', 'Action', '']);
  const drawRules = () => {
    rb.replaceChildren();
    sig.rules.forEach((r, idx) => {
      const on = element('input', null, { type: 'checkbox', 'aria-label': 'Enable rule' }); on.checked = r.enabled !== false; on.onchange = () => secChange(() => { r.enabled = on.checked; });
      const act = secSelect(r.proto === 'dns' ? [['alert', 'Alert']] : [['alert', 'Alert'], ['block', 'Alert and block']], r.action || 'alert', v => { r.action = v; }, 'Action');
      secRow(rb, [on, svcWrap(secSelect([['dns', 'DNS name'], ['tls', 'TLS server name'], ['http', 'Web request']], r.proto || 'dns', v => { r.proto = v; if (v === 'dns') r.action = 'alert'; drawRules(); }, 'Looks at')),
        svcWrap(secSelect(r.proto === 'http' ? [['contains', 'contains'], ['prefix', 'starts with'], ['exact', 'is exactly']] : [['domain', 'domain'], ['exact', 'exactly'], ['contains', 'contains']], r.match || (r.proto === 'http' ? 'contains' : 'domain'), v => { r.match = v; }, 'Matching')),
        svcWrap(secText(r.pattern || '', v => { r.pattern = v; }, 'Pattern', { size: 28 })), svcWrap(secSelect([['low', 'low'], ['medium', 'medium'], ['high', 'high']], r.severity || 'medium', v => { r.severity = v; }, 'Severity')),
        svcWrap(act), action('Remove', () => { secChange(() => sig.rules.splice(idx, 1)); drawRules(); })]);
    });
    if (!sig.rules.length) { const tr = element('tr'), td = element('td', 'No rules added.', { colspan: 7 }); tr.append(td); rb.append(tr); }
  };
  drawRules();
  sc.append(st2, rt, action('Add a rule', () => { secChange(() => sig.rules.push({ id: svcId('rule'), enabled: true, proto: 'dns', pattern: '', severity: 'medium', action: 'alert' })); drawRules(); }));
  body.append(sc);
};
