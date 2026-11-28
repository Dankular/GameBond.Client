// Desktop settings use the same config validators as the daemon. No setting
// is applied to the running tunnel until the user reconnects.
const settingsStyle = document.createElement('style');
settingsStyle.textContent = '.fields{display:grid;grid-template-columns:minmax(150px,1fr) minmax(170px,2fr);gap:10px 14px;align-items:center}.fields input,.fields select{width:100%}.fields input[type=checkbox]{width:auto;justify-self:start}.fields label{color:#737d89}fieldset{border:1px solid #e1e5eb;border-radius:8px;padding:16px;margin:12px 0}legend{font-weight:600;padding:0 6px}.help{color:#8f9099;font-size:11px;line-height:1.5}.inline{display:flex;align-items:center;gap:8px}.inline input{flex:1;min-width:0}dialog .wide{width:100%}#dnsrecords td:nth-child(2){width:100px}#dnsrecords td:last-child{width:70px}.settings-menu{display:grid;gap:8px}.settings-menu button{text-align:left}';
document.head.append(settingsStyle);
function element(tag, text, attributes = {}) {
  const el = document.createElement(tag);
  if (text != null) el.textContent = text;
  for (const [key, value] of Object.entries(attributes)) el.setAttribute(key, value);
  return el;
}
// Line identity comes from status data: the configured adapter name, else "Line N" (slot + 1).
function lineLabel(p, i) {
  const name = String(p?.name || '').trim();
  return name || 'Line ' + ((Number.isInteger(p?.slot) ? p.slot : i) + 1);
}
// Badges for a line: role when not primary, always-copy, and its groups.
function lineBadges(p) {
  const out = [];
  if (p?.role && p.role !== 'primary') out.push(p.role);
  if (p?.always_copy) out.push('copy');
  for (const g of p?.groups || []) out.push('G' + g);
  return out;
}
function lineTitle(p, i) { const badges = lineBadges(p).filter(x => !/^G\d+$/.test(x)); return lineLabel(p, i) + (badges.length ? ' · ' + badges.join(' · ') : ''); }
function groupList(text, label) {
  const parts = String(text).split(/[\s,]+/).filter(Boolean), out = [];
  for (const part of parts) {
    const n = Number(part);
    if (!Number.isInteger(n) || n < 0 || n > 31) throw new Error(label + ': groups are whole numbers from 0 to 31');
    if (out.includes(n)) throw new Error(label + ': group ' + n + ' is listed twice');
    out.push(n);
  }
  return out;
}
function field(label, control, container) {
  const name = element('label', label);
  if (control.id) name.htmlFor = control.id;
  container.append(name, control);
  return control;
}
function input(type, value, label, attributes = {}) {
  const el = element('input', null, { type, 'aria-label': label, ...attributes });
  el.value = value ?? '';
  return el;
}
function action(text, handler) {
  const el = element('button', text, { type: 'button' });
  el.onclick = async (...args) => { if (el.disabled) return; el.disabled = true; try { await handler(...args); } finally { el.disabled = false; } };
  return el;
}
function modal(id, title) {
  const dialog = element('dialog', null, { id });
  const close = action('Close', () => dialog.close()); close.className = 'close';
  dialog.append(close, element('h2', title)); document.body.append(dialog);
  return dialog;
}
function numberValue(el, label, integer = false) {
  if (el.value.trim() === '') throw new Error('Enter ' + label.toLowerCase());
  const n = Number(el.value);
  if (!Number.isFinite(n) || (integer && !Number.isInteger(n))) throw new Error('Invalid ' + label.toLowerCase());
  return n;
}


// Per-link form: display caps in decimal GB, save validated integer byte caps.
$('linkconfig').hidden = true;
const linkForms = element('div'); $('linkconfig').before(linkForms);
let storedPolicies = {}, linkEditors = [], classEditors = {};
$('linklimits').onclick = async () => {
  try {
    const d = await api('links'); storedPolicies = d.link_policies || {}; linkEditors = []; linkForms.replaceChildren();
    const lineCount = Math.min(8, Math.max((d.interface_indices || []).length, (d.bind || []).length, (d.interface_names || []).length));
    for (let slot = 0; slot < lineCount; slot++) {
      const key = String(d.interface_indices?.[slot] || slot), p = { role: 'primary', upload_mbps: 0, download_mbps: 0, daily_bytes: 0, monthly_bytes: 0, reset_day: 1, overlimit: 'stop', overlimit_mbps: .2, ...storedPolicies[key] };
      const group = element('fieldset'), legend = element('legend', (d.interface_names?.[slot] || 'Line ' + (slot + 1)) + ' (policy ' + key + ')'), fields = element('div'); fields.className = 'fields'; group.append(legend, fields);
      const usage = current.link_usage?.[key];
      if (usage) group.append(element('p', 'Today ' + bytes(usage.daily_bytes) + ' · Billing cycle ' + bytes(usage.monthly_bytes), { class: 'help' }));
      const editors = {};
      for (const [name, label] of [['role', 'Role'], ['upload_mbps', 'Upload limit (Mbps)'], ['download_mbps', 'Download limit (Mbps)'], ['note', 'Note'], ['groups', 'Groups (numbers 0-31, e.g. 0, 1)'], ['always_copy', 'Always carry a copy'], ['daily_bytes', 'Daily cap (GB)'], ['monthly_bytes', 'Monthly cap (GB)'], ['reset_day', 'Billing reset day'], ['overlimit', 'At cap'], ['overlimit_mbps', 'Overlimit speed (Mbps)']]) {
        let editor;
        if (name === 'role') editor = select(['primary', 'secondary', 'backup', 'never'], p[name], label);
        else if (name === 'overlimit') editor = select(['stop', 'throttle'], p[name], label);
        else if (name === 'note') editor = input('text', p.note || '', label, { maxlength: 200 });
        else if (name === 'groups') editor = input('text', (p.groups || []).join(', '), label);
        else if (name === 'always_copy') { editor = input('checkbox', '', label); editor.checked = !!p.always_copy; }
        else editor = input('number', name.endsWith('_bytes') ? p[name] / 1e9 : p[name], label, { min: name === 'reset_day' ? 1 : 0, max: name.endsWith('_bytes') ? 1e7 : name === 'reset_day' ? 31 : 10000, step: name === 'reset_day' ? 1 : .001 });
        editors[name] = field(label, editor, fields);
      }
      linkEditors.push({ key, editors }); linkForms.append(group);
    }
    classEditors = {};
    if (linkEditors.length) {
      const classGroup = element('fieldset'), classFields = element('div'); classFields.className = 'fields'; classGroup.append(element('legend', 'Traffic classes by group'), classFields);
      for (const [name, label] of [['gameplay_groups', 'Gameplay rides groups'], ['bulk_groups', 'Bulk stripes over groups'], ['parity_groups', 'Parity rides groups (empty = bulk)']]) classEditors[name] = field(label, input('text', (d[name] || []).join(', '), label), classFields);
      classGroup.append(element('p', 'Empty lists keep role-based behaviour. A class can only use a group some line belongs to.', { class: 'help' }));
      linkForms.append(classGroup);
    }
    if (!linkEditors.length) linkForms.append(element('p', 'Choose a network before setting link limits.'));
    linkForms.append(element('p', '0 means no configured limit. GB = 1,000,000,000 bytes. Usage includes copies and repairs. Save and reconnect to apply.', { class: 'help' }));
    showDialog('linkdialog');
  } catch (e) { $('actionmsg').textContent = e.message; }
};
$('savelinks').onclick = async () => {
  try {
	$('linkmsg').textContent = 'Saving…';
    const policies = { ...storedPolicies };
    for (const { key, editors } of linkEditors) {
      const p = {};
      for (const [name, editor] of Object.entries(editors)) {
        if (name === 'note') p.note = editor.value.trim();
        else if (name === 'groups') p.groups = groupList(editor.value, 'Line ' + key);
        else if (name === 'always_copy') p.always_copy = editor.checked;
        else p[name] = editor.tagName === 'SELECT' ? editor.value : numberValue(editor, name, name === 'reset_day');
      }
      if (!p.note) delete p.note;
      if (!p.groups.length) delete p.groups;
      if (!p.always_copy) delete p.always_copy;
      p.daily_bytes = Math.round(p.daily_bytes * 1e9); p.monthly_bytes = Math.round(p.monthly_bytes * 1e9); policies[key] = p;
    }
    if (linkEditors.length && linkEditors.every(({ key }) => policies[key].role === 'never')) throw new Error('Keep at least one selected link enabled');
    const classes = {};
    for (const [name, editor] of Object.entries(classEditors)) classes[name] = groupList(editor.value, name);
    if (Object.keys(classEditors).length) await api('line-groups', 'PUT', { link_policies: policies, ...classes }); else await api('links', 'PUT', policies);
    $('linkmsg').textContent = 'Saved; reconnect to apply.';
  } catch (e) { $('linkmsg').textContent = e.message; }
};

// LAN gateway selection only offers adapters which are not VPN uplinks.
const deviceDialog = modal('devicedialog', 'Connected devices');
deviceDialog.append(element('p', 'Connect a device to a spare adapter to share the VPN. Select its adapter and give it a tunnel address. Saving takes effect after reconnecting.'));
const deviceRows = element('div'); deviceDialog.append(deviceRows);
const ps5Search = element('p', 'PS5 — waiting for a UGREEN USB Ethernet adapter.', { role: 'status' }); deviceRows.before(ps5Search);
const deviceMessage = element('p', '', { role: 'status' });
let lanData = {}, lanRows = [];
async function openDevices() {
  try {
    lanData = await api('lan-devices'); deviceRows.replaceChildren(); lanRows = [];
    const ps5Matches = lanData.ps5_adapters || [], confirmedPS5 = ps5Matches.filter(a => a.confirmed);
    ps5Search.textContent = lanData.ps5_adapter_error || (confirmedPS5.length ? 'PS5 — UGREEN USB Ethernet found: ' + confirmedPS5.map(a => a.name).join(', ') + '. Select the dedicated adapter below and save when ready.' : ps5Matches.length ? 'PS5 — USB Ethernet detected, but Windows does not identify it as UGREEN. Confirm the hardware before selecting it.' : 'PS5 — waiting for a UGREEN USB Ethernet adapter. Plug it in, then refresh adapters.');
    const selectedIDs = new Set((lanData.interface_ids || []).map(s => s.toLowerCase())), selectedIndices = new Set(lanData.interface_indices || []), saved = lanData.lan_devices || [];
    const candidates = (lanData.adapters || []).filter(a => !selectedIndices.has(a.index) && !selectedIDs.has(String(a.id).toLowerCase()));
    candidates.sort((a, b) => Number(confirmedPS5.some(d => d.id.toLowerCase() === String(b.id).toLowerCase())) - Number(confirmedPS5.some(d => d.id.toLowerCase() === String(a.id).toLowerCase())));
    for (const old of saved) if (!candidates.some(a => String(a.id).toLowerCase() === String(old.interface_id).toLowerCase())) candidates.push({ id: old.interface_id, index: old.interface_index || 0, name: old.name + ' (offline)', up: false });
    const takenAddresses = new Set([...saved.map(d => d.tunnel_ip), lanData.client_tunnel_ip || '10.77.0.2']);
    const prefix = (lanData.client_tunnel_ip || '10.77.0.2').split('.').slice(0, 3).join('.');
    function nextAddress() { for (let i = 3; i < 255; i++) { const ip = prefix + '.' + i; if (!takenAddresses.has(ip)) { takenAddresses.add(ip); return ip; } } return ''; }
    for (const adapter of candidates) {
      const stored = saved.find(d => String(d.interface_id).toLowerCase() === String(adapter.id).toLowerCase());
      const isPS5 = confirmedPS5.length === 1 && confirmedPS5.some(a => a.id.toLowerCase() === String(adapter.id).toLowerCase()) && !saved.some(d => d.name.toLowerCase() === 'ps5');
      const group = element('fieldset'), use = input('checkbox', '', 'Share through ' + adapter.name); use.checked = Boolean(stored);
      const title = element('label', ' ' + adapter.name); title.prepend(use); group.append(title);
      const fields = element('div'); fields.className = 'fields'; group.append(fields);
      const name = field('Device name', input('text', stored?.name || (isPS5 ? 'PS5' : ''), 'Device name', { maxlength: 32 }), fields);
      const ip = field('Tunnel address', input('text', stored?.tunnel_ip || nextAddress(), 'Device tunnel address'), fields);
      const mac = field('MAC filter (optional)', input('text', stored?.device_mac || '', 'Device MAC address'), fields);
      const dns = field('DNS servers', input('text', (stored?.dns || ['1.1.1.1', '8.8.8.8']).join(', '), 'Device DNS servers'), fields);
      const live = (current.lan_devices || []).find(d => d.name === stored?.name);
      if (live) group.append(element('p', live.error || (live.leased ? 'Device connected and addressed' : live.up ? 'Waiting for an address request' : 'Adapter unavailable'), { class: 'help' }));
      lanRows.push({ adapter, stored, use, name, ip, mac, dns }); deviceRows.append(group);
    }
    deviceMessage.textContent = lanData.adapter_error || (!candidates.length ? 'No spare adapters found.' : ''); showDialog('devicedialog');
  } catch (e) { $('actionmsg').textContent = e.message; }
}
deviceDialog.append(action('Refresh adapters', openDevices), action('Save devices', async () => {
  try {
	deviceMessage.textContent = 'Saving…';
    const devices = lanRows.filter(row => row.use.checked).map(row => ({ ...row.stored, name: row.name.value.trim(), tunnel_ip: row.ip.value.trim(), interface_id: row.adapter.id, interface_index: row.adapter.index, device_mac: row.mac.value.trim(), dns: row.dns.value.split(/[,;\s]+/).filter(Boolean) }));
    await api('lan-devices', 'PUT', devices); deviceMessage.textContent = 'Saved; reconnect to apply.';
  } catch (e) { deviceMessage.textContent = e.message; }
}), deviceMessage);
let ps5Polling = false;
setInterval(async () => {
  if (!deviceDialog.open || ps5Polling) return;
  ps5Polling = true;
  try {
    const latest = await api('lan-devices');
    const matches = latest.ps5_adapters || [], found = matches.filter(a => a.confirmed);
    ps5Search.textContent = latest.ps5_adapter_error || (found.length ? 'PS5 — UGREEN USB Ethernet found: ' + found.map(a => a.name).join(', ') + '. Refresh adapters to configure it.' : matches.length ? 'PS5 — USB Ethernet detected; UGREEN identity unconfirmed. Refresh adapters to review it.' : 'PS5 — waiting for a UGREEN USB Ethernet adapter. Checking every 15 seconds while this window is open.');
  } catch (e) { ps5Search.textContent = e.message; }
  finally { ps5Polling = false; }
}, 15000);

// Keep the original four network-strip actions; application routing lives in Settings.
$('capturedapps').hidden = true;
const appMode = select(['all', 'selected'], 'all', 'Application routing mode');
appMode.options[0].textContent = 'All apps'; appMode.options[1].textContent = 'Selected apps';
$('appconfig').before(appMode);
appMode.onchange = () => { $('appconfig').disabled = appMode.value === 'all'; };
$('capturedapps').onclick = async () => {
  try { const d = await api('apps'); appMode.value = d.capture_mode || 'all'; $('appconfig').value = (d.cod_executables || []).join('\n'); appMode.onchange(); showDialog('appdialog'); }
  catch (e) { $('actionmsg').textContent = e.message; }
};
$('saveapps').onclick = async () => {
  try { $('appmsg').textContent = 'Saving…'; await api('apps', 'PUT', { capture_mode: appMode.value, cod_executables: $('appconfig').value.split('\n').map(s => s.trim()).filter(Boolean) }); $('appmsg').textContent = 'Saved; reconnect to apply.'; }
  catch (e) { $('appmsg').textContent = e.message; }
};
document.querySelector('.network-actions').append(action('Connected devices', openDevices));
// Network access: devices that are not configured can be accepted, declined (blacklisted) or
// let in automatically. A new device raises a banner with Accept and Decline buttons.
const accessStyle = document.createElement('style');
accessStyle.textContent = '#accessbanner{position:fixed;left:50%;transform:translateX(-50%);top:54px;z-index:30;display:grid;gap:6px;max-width:92vw}.accesscard{display:flex;align-items:center;gap:10px;background:#fff7e0;border:1px solid #e0b84a;border-radius:8px;padding:8px 12px;box-shadow:0 4px 14px rgba(0,0,0,.18);font-size:13px}.accesscard b{font-weight:600}.accesslist{display:grid;gap:6px;margin:8px 0}.accessrow{display:flex;align-items:center;gap:8px;border:1px solid #e1e5eb;border-radius:6px;padding:6px 10px}.accessrow span.grow{flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis}';
document.head.append(accessStyle);
const accessBanner = element('div', null, { id: 'accessbanner', role: 'alert' }); document.body.append(accessBanner);
const accessDialog = modal('accessdialog', 'Network access');
accessDialog.append(element('p', 'Choose what happens when a device that is not in your list asks for an address. Blocked devices are always refused.', { class: 'help' }));
const accessMode = element('select', null, { 'aria-label': 'New device policy' });
for (const [v, t] of [['closed', 'Closed: only devices I have added'], ['ask', 'Ask me: notify me and let me accept or decline'], ['auto', 'Automatic: accept every new device (private network)']]) accessMode.append(element('option', t, { value: v }));
const accessBody = element('div'), accessMsg = element('p', '', { role: 'status' });
accessDialog.append(accessMode, accessBody, accessMsg);
let accessState = { mode: 'closed', accepted: [], blocked: [], pending: [] };
const accessLabel = e => (e.name || e.hostname || 'Unknown device') + ' · ' + e.mac;
async function accessCall(body) {
  try { accessState = await api('lan-access', 'POST', body); accessMsg.textContent = ''; } catch (e) { accessMsg.textContent = e.message; }
  renderAccess();
}
function accessRow(e, buttons) {
  const row = element('div'); row.className = 'accessrow';
  const label = element('span', accessLabel(e) + (e.ip ? ' · ' + e.ip : '') + (e.attempts ? ' · ' + e.attempts + ' request' + (e.attempts > 1 ? 's' : '') : '')); label.className = 'grow';
  row.append(label, ...buttons.map(([text, act]) => action(text, () => accessCall({ action: act, mac: e.mac, name: e.name || e.hostname || '' })))); return row;
}
function renderAccess() {
  if (document.activeElement !== accessMode) accessMode.value = accessState.mode;
  accessBanner.replaceChildren();
  if (accessState.mode === 'ask') for (const p of accessState.pending) {
    const card = element('div'); card.className = 'accesscard';
    const text = element('span'); text.append(element('b', 'New device wants to connect: '), document.createTextNode((p.hostname || 'unknown name') + ' (' + p.mac + ')'));
    card.append(text, action('Accept', () => accessCall({ action: 'accept', mac: p.mac, name: p.hostname || '' })), action('Decline', () => accessCall({ action: 'decline', mac: p.mac, name: p.hostname || '' })));
    accessBanner.append(card);
  }
  accessBody.replaceChildren();
  const section = (title, rows, empty) => { accessBody.append(element('h3', title)); const box = element('div'); box.className = 'accesslist'; if (rows.length) box.append(...rows); else box.append(element('p', empty, { class: 'help' })); accessBody.append(box); };
  section('Waiting for a decision', accessState.pending.map(p => accessRow(p, [['Accept', 'accept'], ['Decline', 'decline']])), accessState.mode === 'closed' ? 'Closed mode lists attempts here without notifying you.' : 'No devices waiting.');
  section('Allowed devices', accessState.accepted.map(e => accessRow(e, [['Remove', 'remove'], ['Block', 'block']])), 'None added yet.');
  section('Blocked devices (blacklist)', accessState.blocked.map(e => accessRow(e, [['Unblock', 'unblock']])), 'No blocked devices.');
}
accessMode.onchange = () => accessCall({ action: 'mode', mode: accessMode.value });
async function refreshAccess() { try { accessState = await api('lan-access'); renderAccess(); } catch (e) { /* the GUI keeps its last view */ } }
async function openAccess() { await refreshAccess(); showDialog('accessdialog'); }
refreshAccess(); setInterval(refreshAccess, 3000);
document.querySelector('.network-actions').append(action('Network access', openAccess));
const settingsDialog = modal('settingsdialog', 'Settings'), settingsMenu = element('div'); settingsMenu.className = 'settings-menu'; settingsDialog.append(settingsMenu);
for (const [label, handler] of [['Application routing', () => $('capturedapps').click()], ['Select networks', () => $('selectnetworks').click()], ['Local networks and routes', openLocalNetworks], ['Link roles and limits', () => $('linklimits').click()], ['Connected devices', openDevices], ['Network access', openAccess]]) settingsMenu.append(action(label, () => { settingsDialog.close(); handler(); }));
$('settings').onclick = () => showDialog('settingsdialog');

// Configure isolated local Layer 3 networks and static routes.
const localDialog = modal('localnetworkdialog', 'Local networks and routes');
localDialog.append(element('p', 'Configure dedicated IPv4 LAN adapters, DHCP pools or relays, inter-network forwarding, and static routes. Changes apply after reconnecting.'));
localDialog.append(element('p', 'VLAN trunk mode is unavailable until the packet driver confirms tagged-frame support.'));
const localAdapters = element('p'); localAdapters.className = 'help'; localDialog.append(localAdapters);
const localState = element('p', '', { role: 'status' }); localDialog.append(localState);
const localNetworkText = element('textarea', null, { id: 'localnetworkconfig', spellcheck: 'false', 'aria-label': 'Local networks JSON' });
const localRouteText = element('textarea', null, { id: 'localrouteconfig', spellcheck: 'false', 'aria-label': 'Static routes JSON' });
localDialog.append(element('h3', 'Local networks (JSON)'), localNetworkText, element('h3', 'Static routes (JSON)'), localRouteText);
const localRow = element('div'); localRow.className = 'row';
const localMessage = element('span', '', { id: 'localnetworkmsg', role: 'status' });
const localSave = action('Save local routing', async () => {
  try { await api('local-networks', 'PUT', { local_networks: JSON.parse(localNetworkText.value), static_routes: JSON.parse(localRouteText.value) }); localMessage.textContent = 'Saved; reconnect to apply.'; }
  catch (e) { localMessage.textContent = e.message; }
});
localRow.append(localSave, localMessage); localDialog.append(localRow);
async function openLocalNetworks() {
  try { const config = await api('local-networks'); localNetworkText.value = JSON.stringify(config.local_networks || [], null, 2); localRouteText.value = JSON.stringify(config.static_routes || [], null, 2); localAdapters.textContent = 'Adapters: ' + (config.adapters || []).map(a => `${a.name} (${a.id || a.index}; ${a.up ? 'up' : 'offline'})`).join(', '); const rows = config.status?.networks || []; localState.textContent = rows.length ? rows.map(n => `${n.name}: ${n.up ? 'up' : 'down'} - ${n.prefix}`).join(' | ') : 'No configured local networks are running.'; localMessage.textContent = ''; showDialog('localnetworkdialog'); }
  catch (e) { $('actionmsg').textContent = e.message; }
}


// Stable identities keep an unplugged selection distinct from an adapter that
// later reuses its interface index, and follow an adapter whose index changed.
$('selectnetworks').onclick = async () => {
  try {
    await loadNetworks(); $('networkchoices').replaceChildren();
    for (const adapter of networks.adapters || []) {
      const row = element('tr'), check = input('checkbox', '', 'Use ' + adapter.name);
      check.value = adapter.index; check.dataset.identity = adapter.id || '';
      check.checked = (networks.interface_indices || []).some((index, slot) => networks.interface_ids?.[slot] ? String(networks.interface_ids[slot]).toLowerCase() === String(adapter.id).toLowerCase() : index === adapter.index);
      const td = element('td'); td.append(check); row.append(td);
      for (const value of [adapter.name + (adapter.up ? '' : ' (offline)'), adapter.addresses?.join(', ') || '—', adapter.gateway || '—']) cell(row, value);
      $('networkchoices').append(row);
    }
    showDialog('networkdialog');
  } catch (e) { $('actionmsg').textContent = e.message; }
};
$('savenetworks').onclick = async () => {
  try {
    const selection = Array.from($('networkchoices').querySelectorAll('input:checked'), check => check.dataset.identity ? { index: Number(check.value), id: check.dataset.identity } : Number(check.value));
    await api('networks', 'PUT', selection); $('networkmsg').textContent = 'Saved; reconnect to apply.'; await loadNetworks();
  } catch (e) { $('networkmsg').textContent = e.message; }
};

// A Go supervisor keeps its PID across restarts; created identifies the tunnel
// session. Saved settings stay visibly pending until that session changes.
let settingsPending = false, settingsSession = null;
const settingsAPI = api, settingsUpdateState = updateState;
api = async function (path, method = 'GET', body) {
  const result = await settingsAPI(path, method, body);
  if (method === 'PUT' && path !== 'app-policy') settingsPending = true;
  return result;
};
updateState = function (doc) {
  const session = doc.state === 'running' && doc.created != null ? String(doc.pid) + ':' + String(doc.created) : null;
  if (session && settingsSession && session !== settingsSession) settingsPending = false;
  if (session) settingsSession = session;
  settingsUpdateState(doc);
  if (settingsPending) $('session').textContent += ' · Settings saved; reconnect to apply';
};
