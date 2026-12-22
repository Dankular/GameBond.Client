// Network panel. This is a report surface, not a chat: a verdict on top, the lines and sensors at a glance, investigations
// in progress as chips, and a feed of updates (newest first) that the client writes on its own as things happen. A single
// "Ask" box at the bottom puts its answer in the same report form above the feed. Everything the assistant says is untrusted
// text and is only ever set as text nodes.
(function(){
const COL={ok:'#1f9d55',warn:'#c98600',bad:'#d64545',info:'#0f7ae5',down:'#d64545',degraded:'#c98600',up:'#1f9d55',flapping:'#c98600',unknown:'#7b8089'};
const css=`
#asst-tab{position:fixed;right:0;top:42%;z-index:60;writing-mode:vertical-rl;transform:rotate(180deg);background:#0f7ae5;color:#fff;border:0;border-radius:0 10px 10px 0;padding:14px 8px;font:600 13px system-ui,sans-serif;cursor:pointer;box-shadow:0 2px 8px #0003}
#asst-tab .n{display:inline-block;transform:rotate(180deg);background:#e5361b;border-radius:9px;min-width:18px;padding:0 4px;margin-bottom:6px;font-size:11px;text-align:center}
#asst{--bd:#e1e5eb;--mut:#6b7380;--card:#f5f7fa;position:fixed;top:0;right:0;bottom:0;width:440px;max-width:100vw;z-index:61;display:none;flex-direction:column;background:#fff;color:#1c2128;border-left:1px solid #d7dce3;box-shadow:-4px 0 18px #0002;font:13px/1.45 system-ui,sans-serif}
#asst.open{display:flex}
#asst header{display:flex;align-items:center;gap:8px;padding:9px 12px;border-bottom:1px solid var(--bd)}#asst header b{font-size:14px}#asst header span{color:var(--mut);font-size:11px;flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
#asst button.mini{border:1px solid #cfd5dd;background:var(--card);border-radius:6px;padding:2px 8px;cursor:pointer;font-size:12px;color:inherit}#asst button.mini.on{background:#dff6d5;border-color:#9bd48a;color:#1f6b00}
#asst-body{flex:1;overflow:auto;padding:12px;display:flex;flex-direction:column;gap:12px}
.hero{border-left:5px solid var(--c,#7b8089);padding:2px 0 2px 10px}.hero b{display:block;font-size:17px;line-height:1.25}.hero small{color:var(--mut);font-size:11px}
.tiles{display:grid;grid-template-columns:repeat(auto-fit,minmax(88px,1fr));gap:6px}.tile{background:var(--card);border-radius:8px;padding:6px 9px;border-bottom:3px solid var(--c,transparent)}.tile small{display:block;color:var(--mut);font-size:10.5px;text-transform:uppercase;letter-spacing:.03em}.tile b{font-size:16px;font-weight:600}
.sec{display:flex;justify-content:space-between;align-items:baseline;font-size:11px;text-transform:uppercase;letter-spacing:.05em;color:var(--mut);margin-bottom:-6px}
.lrow{display:grid;grid-template-columns:10px 1fr 64px 120px;gap:8px;align-items:center;padding:5px 0;border-top:1px solid var(--bd)}.lrow i{width:9px;height:9px;border-radius:50%}.lrow .nm small{display:block;color:var(--mut);font-size:11px}.lrow b{font-size:15px;text-align:right}.lrow b small{font-size:10px;font-weight:400;color:var(--mut)}
.invs{display:flex;flex-direction:column;gap:5px}.inv{display:flex;align-items:center;gap:8px;border:1px solid #e6c36a;background:#fff7e0;color:#6b4a00;border-radius:16px;padding:4px 10px;font-size:12px;cursor:pointer}.inv i{width:8px;height:8px;border-radius:50%;background:#c98600;flex:none;animation:asp 1.4s ease-in-out infinite}.inv.run i{background:#0f7ae5}.inv span{flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}.inv small{color:#8a6a1f;font-size:11px;white-space:nowrap}@keyframes asp{50%{opacity:.25}}
.sens{display:flex;gap:5px;flex-wrap:wrap}.sen{border:1px solid var(--bd);border-radius:12px;padding:1px 9px;font-size:11.5px;cursor:pointer;display:flex;gap:5px;align-items:center;background:none;color:inherit}.sen i{width:7px;height:7px;border-radius:50%}
.rc{border:1px solid var(--bd);border-left:5px solid var(--c,#0f7ae5);border-radius:8px;padding:9px 11px;display:flex;flex-direction:column;gap:7px}
.rc .top{display:flex;gap:8px;font-size:10.5px;letter-spacing:.05em;text-transform:uppercase;color:var(--mut)}.rc .top b{color:var(--c,#0f7ae5)}.rc .top span{margin-left:auto;text-transform:none;letter-spacing:0}
.rc h3{margin:0;font-size:14.5px;line-height:1.3;font-weight:600}.rc .ask{font-size:11px;color:var(--mut)}
.rc details{font-size:12px;color:var(--mut)}.rc details summary{cursor:pointer}.rc details p{margin:4px 0 0;white-space:pre-wrap;color:inherit}
.rc .next{background:#fff3d6;border-radius:6px;padding:5px 8px;font-size:12.5px;color:#6b4a00}
.hd{display:flex;align-items:center;gap:8px;font-size:12px;padding:3px 2px;border-top:1px solid var(--bd);color:var(--mut)}.hd i{width:7px;height:7px;border-radius:50%;background:#1f9d55;flex:none}.hd span{flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}.hd small{white-space:nowrap}
.chart{margin:0}.chart small{display:flex;justify-content:space-between;color:var(--mut);font-size:10.5px}.chart svg{display:block;width:100%;height:78px;background:var(--card);border-radius:6px}
#asst-ask{border-top:1px solid var(--bd);padding:8px 12px 10px;display:flex;flex-direction:column;gap:6px}#asst-chips{display:flex;gap:6px;flex-wrap:wrap}#asst-chips button{border:1px solid #cfd5dd;background:none;border-radius:12px;padding:2px 9px;font-size:11.5px;cursor:pointer;color:inherit}
#asst form{display:flex;gap:6px}#asst input{flex:1;border:1px solid #cfd5dd;border-radius:8px;padding:7px 9px;font:inherit;background:inherit;color:inherit}#asst form button{border:0;background:#0f7ae5;color:#fff;border-radius:8px;padding:0 14px;font-weight:600;cursor:pointer}#asst form button:disabled{opacity:.5}
html[data-theme=dark] #asst{--bd:#3a404b;--mut:#9aa1ab;--card:#262b33;background:#1b1f26;color:#e3e7ed;border-color:#3a404b}html[data-theme=dark] #asst button.mini,html[data-theme=dark] #asst input,html[data-theme=dark] #asst-chips button{border-color:#3a404b}html[data-theme=dark] .inv{background:#3a2f12;color:#f0d79a;border-color:#6b5520}html[data-theme=dark] .rc .next{background:#3a2f12;color:#f0d79a}`;
const st=document.createElement('style');st.textContent=css;document.head.appendChild(st);
const NS='http://www.w3.org/2000/svg';
const el=(tag,cls,text)=>{const e=document.createElement(tag);if(cls)e.className=cls;if(text!==undefined)e.textContent=text;return e};
const fmt=(v,d)=>v==null||isNaN(v)?'\u2013':(Math.abs(v)>=100?v.toFixed(0):v.toFixed(d==null?1:d));
const svg=(tag,a)=>{const e=document.createElementNS(NS,tag);for(const k in a)e.setAttribute(k,a[k]);return e};
const lvl=l=>COL[l]||'';
function spark(pts,color,w,h){const s=svg('svg',{viewBox:'0 0 '+w+' '+h,preserveAspectRatio:'none',width:'100%',height:h});if(!pts||pts.length<2){s.appendChild(svg('line',{x1:0,x2:w,y1:h-1,y2:h-1,stroke:color,'stroke-opacity':.3}));return s}
const t0=pts[0][0],t1=pts[pts.length-1][0]||t0+1;let hi=0;for(const p of pts)hi=Math.max(hi,p[2],p[1]);hi=hi||1;const X=t=>(t-t0)/Math.max(1,t1-t0)*w,Y=v=>h-2-(v/hi)*(h-4);
s.appendChild(svg('polygon',{points:pts.map(p=>X(p[0])+','+Y(p[2])).join(' ')+' '+pts.slice().reverse().map(p=>X(p[0])+','+Y(p[1])).join(' '),fill:color,'fill-opacity':.15}));
s.appendChild(svg('polyline',{points:pts.map(p=>X(p[0])+','+Y(p[1])).join(' '),fill:'none',stroke:color,'stroke-width':1.6,'stroke-linejoin':'round','vector-effect':'non-scaling-stroke'}));return s}
const tab=el('button');tab.id='asst-tab';tab.title='Network';const badge=el('span','n');badge.hidden=true;tab.append(badge,el('span','','Network'));
const panel=el('aside');panel.id='asst';panel.setAttribute('aria-label','Network report');
const head=el('header'),sub=el('span'),pro=el('button','mini'),close=el('button','mini','\u00d7');close.setAttribute('aria-label','Close');pro.title='Let the client investigate and write updates on its own';head.append(el('b','','Network'),sub,pro,close);
const body=el('div');body.id='asst-body';
const heroBox=el('div'),tilesBox=el('div','tiles'),invBox=el('div','invs'),linesBox=el('div'),homeBox=el('div'),sensBox=el('div'),answerBox=el('div'),feedHead=el('div','sec'),feed=el('div');feed.style.cssText='display:flex;flex-direction:column;gap:8px';
feedHead.append(el('span','','Updates'));answerBox.style.cssText='display:flex;flex-direction:column;gap:8px';
body.append(heroBox,tilesBox,invBox,linesBox,homeBox,sensBox,answerBox,feedHead,feed);
const ask=el('div');ask.id='asst-ask';const chips=el('div');chips.id='asst-chips';const form=el('form'),box=el('input'),send=el('button','','Ask');box.placeholder='Ask about the network\u2026';box.setAttribute('aria-label','Question');send.type='submit';form.append(box,send);ask.append(chips,form);
panel.append(head,body,ask);document.body.append(tab,panel);
let unread=0,lastPost=0,busy=false,status={};
const bump=()=>{if(!panel.classList.contains('open')){unread++;badge.hidden=false;badge.textContent=unread}};
async function call(path,method,b){const r=await fetch('/api/assistant/'+path,{method:method||'GET',headers:H,body:b===undefined?undefined:JSON.stringify(b)});if(!r.ok)throw new Error((await r.text()).trim()||r.status);return r.json()}
const ago=t=>{const s=Math.max(0,(Date.now()-new Date(t))/1000);return s<60?'just now':s<3600?Math.round(s/60)+' min ago':new Date(t).toLocaleTimeString().slice(0,5)};
// ---- the live part, from data only
function tile(label,value,level,unv){const t=el('div','tile');if(level)t.style.setProperty('--c',lvl(level));if(unv){t.style.opacity='.6';t.title='This figure was not found in the data the assistant was shown. Treat it as unchecked.'}t.append(el('small','',label+(unv?' (unchecked)':'')),el('b','',value));return t}
function renderBrief(b){if(!b||!b.headline)return;
const lv=b.headline.level==='down'?'bad':b.headline.level==='degraded'?'warn':b.headline.level==='ok'?'ok':'unknown';
heroBox.replaceChildren();heroBox.className='hero';heroBox.style.setProperty('--c',lvl(lv));heroBox.append(el('b','',b.headline.text),el('small','','updated '+b.at.slice(11)));
const a=b.absorption||{};tilesBox.replaceChildren(tile('Failures 24 h',String(a.line_failures_24h??0)),tile('Lost for good',fmt(a.packets_lost_for_good_24h||0,0),(a.packets_lost_for_good_24h||0)>0?'warn':'ok'),tile('All lines out',String(a.all_lines_out_events_24h??0),(a.all_lines_out_events_24h||0)>0?'bad':'ok'),tile('Absorbed',a.verdict_24h==='absorbed'?'all':a.verdict_24h==='partly absorbed'?'partly':a.verdict_24h==='not absorbed'?'no':'\u2013',a.verdict_24h==='absorbed'?'ok':a.verdict_24h?'bad':''));
linesBox.replaceChildren(el('div','sec','Lines'));
for(const l of b.lines||[]){const r=el('div','lrow'),d=el('i');d.style.background=lvl(l.state)||COL.unknown;
const nm=el('div','nm',l.name);nm.appendChild(el('small','',l.state+(l.failures_1h?' \u00b7 '+l.failures_1h+' drops/h':'')+' \u00b7 jitter '+fmt(l.jitter_ms)+' ms'));
const big=el('b','',fmt(l.rtt_ms,0));big.appendChild(el('small','',' ms'));r.append(d,nm,big,spark(l.rtt_series,'#0f7ae5',120,26));linesBox.appendChild(r)}
sensBox.replaceChildren();if((b.sensors||[]).length){const sn=el('div','sens');for(const x of b.sensors){const c=el('button','sen'),d=el('i');d.style.background=x.concerning?COL.bad:x.notable?COL.warn:x.info?COL.ok:'#b8bec7';c.append(d,el('span','',x.name));c.type='button';c.title=x.role+(x.latest?' \u2014 '+x.latest:'');c.onclick=()=>doAsk('What does the '+x.name+' sensor show?');sn.appendChild(c)}sensBox.appendChild(sn)}}
async function loadBrief(){try{renderBrief(await call('brief'))}catch(e){}}
async function hn(p){const r=await fetch('/api/homenet/'+p,{headers:H});if(!r.ok)throw new Error((await r.text()).trim()||r.status);return r.json()}
const STATE={online:COL.ok,offline:COL.bad};
const noteEl=t=>{const n=el('div','',t);n.style.cssText='color:var(--mut);font-size:12px;padding:4px 0';return n};
function lanList(lan){const box=el('div');if(!lan||!(lan.rows||[]).length){box.append(noteEl('No devices to show yet.'));return box}
const rows=lan.rows,gap=rows.filter(r=>r.mismatch).length;
const head=el('div','',rows.filter(r=>r.state==='online').length+' of '+rows.length+' devices online'+(gap?' \u00b7 '+gap+' known to only one of GameBond and HomeNet':''));head.style.cssText='color:var(--mut);font-size:12px;padding:4px 0';box.append(head);
for(const r of rows){const row=el('div','lrow'),i=el('i');i.style.background=r.state==='online'?COL.ok:'#b8bec7';
const who=el('span','',r.name+(r.infra?' \u00b7 '+(r.role||'infrastructure'):''));
const ago=s=>{const m=Math.round((Date.now()/1000-s)/60);return m<2?'just now':m<120?m+' min ago':m<2880?Math.round(m/60)+' h ago':Math.round(m/1440)+' days ago'};
const bits=[r.ip,r.vendor,r.state!=='online'?(r.last_seen?'offline, last seen '+ago(r.last_seen):'offline, never seen live'):''].filter(Boolean).join(' \u00b7 ');row.append(i,who,el('small','',bits));
row.title=(r.mac?'MAC '+r.mac+'\n':'')+'GameBond: '+(r.in_gamebond?'sees it':'does not see it')+'\nHomeNet: '+(r.in_homenet?'knows it':'does not list it')+(r.name_from?'\nName from '+r.name_from:'');
box.append(row);
if(r.notes){const n=el('div','',r.notes);n.style.cssText='color:var(--mut);font-size:11px;padding:0 0 2px 18px';box.append(n)}
if(r.note){const n=el('div','',r.note);n.style.cssText='color:var(--mut);font-size:11px;padding:0 0 2px 18px';box.append(n)}
if(r.mismatch){const n=el('div','',r.mismatch);n.style.cssText='color:'+COL.warn+';font-size:11px;padding:0 0 2px 18px';box.append(n)}}
return box}
async function decide(id,verb){const r=await fetch('/api/homenet/proposals/'+id+'/'+verb,{method:'POST',headers:H});if(!r.ok)throw new Error((await r.text()).trim()||r.status);return r.json()}
function proposalsBox(props){const items=(props&&props.proposals)||[];const pend=items.filter(p=>p.status==='pending'),recent=items.filter(p=>p.status!=='pending').slice(0,3);
if(!pend.length&&!recent.length)return null;const box=el('div');box.append(el('div','sec','Changes waiting for you'));
for(const p of pend){const card=el('div','');card.style.cssText='border:1px solid '+COL.warn+';border-radius:8px;padding:8px;margin:4px 0;font-size:12px';
card.append(el('div','',p.summary||p.operation));if(p.reason){const w=el('div','','Why: '+p.reason);w.style.cssText='color:var(--mut);margin-top:3px';card.append(w)}
const row=el('div','');row.style.cssText='display:flex;gap:8px;margin-top:6px';const msg=el('small','');
const go=el('button','','Approve'),no=el('button','','Reject');
const done=t=>{go.disabled=no.disabled=true;msg.textContent=t};
go.onclick=async()=>{if(!confirm((p.summary||p.operation)+(p.impact==='disruptive'?'\n\nThis will interrupt the network for a short while.':'')+'\n\nApprove?'))return;done('Running\u2026');try{const o=await decide(p.id,'approve');msg.textContent=o.status==='done'?'Done.':'It did not work: '+(o.error||o.status)}catch(e){msg.textContent='Could not approve: '+e.message;go.disabled=no.disabled=false}setTimeout(()=>{if(panel.classList.contains('open'))loadHome()},1500)};
no.onclick=async()=>{done('Rejecting\u2026');try{await decide(p.id,'reject');msg.textContent='Rejected.'}catch(e){msg.textContent='Could not reject: '+e.message;go.disabled=no.disabled=false}setTimeout(()=>{if(panel.classList.contains('open'))loadHome()},800)};
row.append(go,no,msg);card.append(row);box.append(card)}
for(const p of recent){const r=el('div','lrow');r.append(el('i'),el('span','',p.summary||p.operation),el('small','',p.status==='failed'?'failed: '+(p.error||''):p.status));box.append(r)}
return box}
async function loadHome(){
const wrap=el('div');wrap.append(el('div','sec','Home network'));
let ov=null,devs=[],svc=null,lan=null;
try{[ov,devs]=await Promise.all([hn('overview'),hn('devices')])}catch(e){wrap.append(noteEl('Home network is starting up with the client. Routers, the dish and end devices appear here in a moment.'));setTimeout(()=>{if(panel.classList.contains('open'))loadHome()},3000)}
try{svc=await hn('service-map')}catch(e){}
try{lan=await hn('lan')}catch(e){}
let props=null;try{props=await hn('proposals')}catch(e){}
if(ov){
const al=(ov.active_alerts||[]);const t=el('div','tiles');
t.appendChild(tile('Infrastructure',String((ov.infrastructure||{}).count??devs.length),((ov.infrastructure||{}).unreachable||[]).length?'bad':'ok'));
t.appendChild(tile('Devices online',(ov.clients||{}).online+' / '+(ov.clients||{}).count,'ok'));
t.appendChild(tile('HomeNet alerts',String(al.length),al.length?'warn':'ok'));wrap.appendChild(t);
const at={};for(const s of (svc&&svc.services)||[])at[s.role]=s;
wrap.appendChild(lanList(lan))}
if(svc&&(svc.services||[]).length){const d=el('details'),s=el('summary','','Where GameBond found them');const l=el('div');for(const x of svc.services){const r=el('div','lrow');r.append(el('i'),el('span','',x.title),el('small','',x.addr+' \u00b7 '+(x.via==='lan'?'bridged LAN':'PC network')+(x.previous?' \u00b7 moved from '+x.previous:'')));l.appendChild(r)}for(const k in (svc.missing||{})){const r=el('div','lrow');r.append(el('i'),el('span','',k),el('small','','not found'));l.appendChild(r)}d.append(s,l);wrap.appendChild(d)}
const pb=proposalsBox(props);if(pb)wrap.insertBefore(pb,wrap.children[1]||null);
homeBox.replaceChildren(wrap)}
function renderStatus(){sub.textContent=status.ready?(status.model+' \u00b7 '+status.gateway):(status.problem||'not ready');pro.textContent=status.proactive?'Auto-updates: on':'Auto-updates: off';pro.classList.toggle('on',!!status.proactive);send.disabled=busy||!status.ready;
invBox.replaceChildren();for(const c of status.investigating||[]){const r=el('div','inv'+(c.running?' run':'')),d=el('i'),t=el('span','',c.title),w=el('small','',c.running?'checking now':c.next?'next check '+new Date(c.next).toLocaleTimeString().slice(0,5):'');r.title='Being investigated'+(c.sensor?' with the '+c.sensor+' sensor':'')+'. Click to ask where it stands.';r.append(d,t,w);r.onclick=()=>doAsk('Where does the investigation \u201c'+c.title+'\u201d stand?');invBox.appendChild(r)}}
async function loadStatus(){try{status=await call('status');renderStatus()}catch(e){sub.textContent=e.message}}
// ---- report cards
async function chart(metric,minutes){const b=el('div','chart'),cap=el('small'),val=el('span');cap.append(el('span','',metric.replace(/_/g,' ')+', '+minutes+' min'),val);b.appendChild(cap);
try{const pts=await call('series?metric='+encodeURIComponent(metric)+'&minutes='+minutes);const s=spark(pts,'#0f7ae5',360,78);s.setAttribute('height',78);b.appendChild(s);const last=pts[pts.length-1],hi=pts.reduce((m,p)=>Math.max(m,p[2]),0);val.textContent='now '+fmt(last[1])+' \u00b7 peak '+fmt(hi)}catch(e){b.appendChild(el('small','','no data for '+metric))}return b}
const KIND={resolved:['Resolved','ok'],escalation:['Getting worse','bad'],unresolved:['Still open','warn'],insight:['Insight','info'],security:['Security','warn'],analysis:['Incident','warn'],notice:['Note','unknown'],answer:['Answer','info']};
function card(p){const k=KIND[p.kind]||['Update','info'],level=p.level||k[1],c=el('div','rc');c.style.setProperty('--c',lvl(level)||lvl(k[1]));c.dataset.at=p.at||'';
const top=el('div','top'),kl=el('b','',k[0]);top.append(kl);const tm=el('span','',p.at?ago(p.at):'');tm.className='when';top.append(tm);c.appendChild(top);
if(p.title&&['resolved','escalation','unresolved','analysis'].includes(p.kind))c.appendChild(el('div','ask',p.title));
if(p.question)c.appendChild(el('div','ask','You asked: '+p.question));
c.appendChild(el('h3','',p.headline||p.text||p.title||''));
if((p.facts||[]).length){const t=el('div','tiles');for(const f of p.facts)t.appendChild(tile(f.label,f.value,f.level,f.unverified));c.appendChild(t)}
for(const ch of p.charts||[]){const ph=el('div');c.appendChild(ph);chart(ch.metric,ch.minutes).then(x=>ph.replaceWith(x))}
if(p.detail){const d=el('details'),s=el('summary','',p.kind==='security'?'Why this is suspicious':'Why');if(p.kind==='security')d.open=true;d.append(s,el('p','',p.detail));c.appendChild(d)}
if(p.device&&(p.device.mac||p.device.ip)){const d=p.device;c.appendChild(el('small','cites','Device: '+[d.name,d.vendor,d.ip,d.mac].filter(Boolean).join(' \u00b7 ')))}if(p.next)c.appendChild(el('div','next','Next: '+p.next));if(p.confidence){const q=el('small','cites','Confidence: '+p.confidence+(p.basis?' \u2013 '+p.basis:''));q.style.color=p.confidence==='high'?'#3fb950':p.confidence==='low'?'#d29922':'';c.appendChild(q)}if((p.cites||[]).length)c.appendChild(el('small','cites','Evidence '+p.cites.map(x=>'#'+x).join(' ')));return c}
function handled(p){const r=el('div','hd'),d=el('i');const f=(p.facts||[]).map(x=>x.label+' '+x.value).slice(0,2).join(' \u00b7 ');const w=el('small','',ago(p.at));w.className='when';r.append(d,el('span','',p.headline+(f?' \u2013 '+f:'')),w);r.dataset.at=p.at;return r}
function showPost(p){if(p.kind==='event')return;if(p.kind==='followup_scheduled'){loadStatus();return}
loadStatus();loadBrief();const node=p.kind==='handled'?handled(p):card(p);feed.prepend(node);while(feed.childNodes.length>40)feed.lastChild.remove();if(p.kind!=='handled')bump()}
setInterval(()=>{for(const n of feed.querySelectorAll('[data-at]')){const w=n.querySelector('.when');if(w&&n.dataset.at)w.textContent=ago(n.dataset.at)}},30000);
// ---- ask: the answer is a report card above the feed, not a transcript
function readSSE(res,on){const rd=res.body.getReader(),dec=new TextDecoder();let buf='';return(async()=>{for(;;){const{done,value}=await rd.read();if(done)return;buf+=dec.decode(value,{stream:true});let i;while((i=buf.indexOf('\n\n'))>=0){const blk=buf.slice(0,i);buf=buf.slice(i+2);let ev='message',data='';for(const l of blk.split('\n')){if(l.startsWith('event:'))ev=l.slice(6).trim();else if(l.startsWith('data:'))data+=l.slice(5).trim()}if(data){try{on(ev,JSON.parse(data))}catch(e){}}}}})()}
async function doAsk(q){if(busy||!status.ready)return;busy=true;renderStatus();box.value='';answerBox.replaceChildren();
const wait=el('div','rc'),w1=el('div','ask','You asked: '+q),w2=el('h3','','Looking\u2026');wait.append(w1,w2);answerBox.appendChild(wait);answerBox.scrollIntoView({block:'nearest'});let n=0,done=false;
try{const res=await fetch('/api/assistant/chat',{method:'POST',headers:H,body:JSON.stringify({question:q})});if(!res.ok)throw new Error((await res.text()).trim()||res.status);
await readSSE(res,(ev,e)=>{if(e.type==='tool'){n++;w2.textContent='Looking\u2026 ('+n+' check'+(n>1?'s':'')+')'}
else if(e.type==='report'){done=true;const c=card({kind:'answer',question:q,at:new Date().toISOString(),headline:e.report.headline,facts:e.report.facts,charts:e.report.charts,detail:e.report.detail,next:e.report.next,cites:e.report.cites,confidence:e.report.confidence,basis:e.report.basis});const x=el('button','mini','\u00d7');x.style.cssText='position:absolute;right:6px;top:4px';x.onclick=()=>answerBox.replaceChildren();c.style.position='relative';c.appendChild(x);answerBox.replaceChildren(c)}
else if(e.type==='error'){done=true;w2.textContent=e.error;wait.style.setProperty('--c',COL.bad)}})}
catch(e){w2.textContent=e.message;wait.style.setProperty('--c',COL.bad);done=true}
if(!done)answerBox.replaceChildren();busy=false;loadStatus();loadBrief()}
form.onsubmit=ev=>{ev.preventDefault();const q=box.value.trim();if(q)doAsk(q)};
for(const[t,q]of[['What is wrong?','What is wrong right now, if anything?'],['Compare lines','Compare the lines over the last hour'],['Last hour','What happened in the last hour?']]){const c=el('button','',t);c.type='button';c.onclick=()=>doAsk(q);chips.appendChild(c)}
pro.onclick=async()=>{try{status=await call('proactive','POST',{on:!status.proactive});renderStatus()}catch(e){}};
tab.onclick=()=>{panel.classList.toggle('open');if(panel.classList.contains('open')){unread=0;badge.hidden=true;loadBrief();loadStatus();box.focus()}};
close.onclick=()=>panel.classList.remove('open');
setInterval(()=>{if(panel.classList.contains('open')){loadBrief();loadStatus()}},5000);
setInterval(()=>{if(panel.classList.contains('open'))loadHome()},30000);
tab.addEventListener('click',()=>setTimeout(loadHome,300));
async function follow(){for(;;){try{const res=await fetch('/api/assistant/stream?since='+lastPost,{headers:H});if(!res.ok)throw new Error(res.status);await readSSE(res,(ev,p)=>{if(ev==='post'&&p.id>lastPost){lastPost=p.id;showPost(p)}})}catch(e){}await new Promise(r=>setTimeout(r,5000))}}
loadStatus().then(follow);loadBrief();
})();
