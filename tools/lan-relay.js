// Loopback-only TCP relay for reaching LAN device web pages while GameBond app capture is on.
//
// Capture sends every app's LAN-bound TCP into the tunnel, where the exit cannot reach 192.168.x.x, so a browser
// opening http://192.168.1.207/ gets an empty reply. node.exe is on the capture exclude list, so a relay running
// in it reaches the LAN directly; the browser only ever talks to 127.0.0.1, which capture does not touch.
//
//   node tools/lan-relay.js 8081=192.168.1.207:80 8082=192.168.1.1:80
//
// Listens on 127.0.0.1 only. Relays bytes and nothing else: no login, no credentials, no rewriting.
const net = require('net');
const specs = process.argv.slice(2);
if (!specs.length) { console.error('usage: node lan-relay.js <localPort>=<host>:<port> ...'); process.exit(2); }
for (const spec of specs) {
  const m = /^(\d+)=([0-9.]+):(\d+)$/.exec(spec);
  if (!m) { console.error('bad spec', spec); process.exit(2); }
  const [, lp, host, rp] = m;
  if (!/^(192\.168|10|172\.(1[6-9]|2\d|3[01]))\./.test(host)) { console.error('only private addresses are relayed:', host); process.exit(2); }
  net.createServer(c => {
    const u = net.connect({ host, port: +rp, timeout: 15000 });
    u.on('connect', () => { u.setTimeout(0); c.pipe(u); u.pipe(c); });
    const end = () => { c.destroy(); u.destroy(); };
    u.on('error', end); c.on('error', end); u.on('timeout', end); c.on('close', end); u.on('close', end);
  }).listen(+lp, '127.0.0.1', () => console.log(`127.0.0.1:${lp} -> ${host}:${rp}`));
}
