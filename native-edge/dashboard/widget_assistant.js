// Sidebar assistant. The top of the panel is a live brief computed from the client's data with no model involved (headline,
// one card per line with its own history, findings, incidents). Below it the assistant speaks: its answers, and the
// analyses it posts on its own when an incident happens. Everything it says is untrusted text and is only ever set as
// text nodes; the small markup it may use (bullets, **bold**, {{chart ...}}) is built here from the DOM.
(function(){
const COL={ok:'#1f9d55',warn:'#c98600',bad:'#d64545',info:'#0f7ae5',down:'#d64545',degraded:'#c98600',up:'#1f9d55',flapping:'#c98600',unknown:'#7b8089'};
const st=document.createElement('style');
st.textContent='#asst-tab{position:fixed;right:0;top:42%;z-index:60;writing-mode:vertical-rl;transform:rotate(180deg);background:#0f7ae5;color:#fff;border:0;border-radius:0 10px 10px 0;padding:14px 8px;font:600 13px system-ui,sans-serif;cursor:pointer;box-shadow:0 2px 8px #0003}#asst-tab .n{display:inline-block;transform:rotate(180deg);background:#e5361b;border-radius:9px;min-width:18px;padding:0 4px;margin-bottom:6px;font-size:11px;text-align:center}'
+'#asst{--bd:#e1e5eb;--mut:#6b7380;--card:#f5f7fa;position:fixed;top:0;right:0;bottom:0;width:430px;max-width:100vw;z-index:61;display:none;flex-direction:column;background:#fff;color:#1c2128;border-left:1px solid #d7dce3;box-shadow:-4px 0 18px #0002;font:13px/1.45 system-ui,sans-serif}#asst.open{display:flex}'
+'#asst header{display:flex;align-items:center;gap:8px;padding:9px 12px;border-bottom:1px solid var(--bd)}#asst header b{font-size:14px}#asst header span{color:var(--mut);font-size:11px;flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}#asst button.mini{border:1px solid #cfd5dd;background:var(--card);border-radius:6px;padding:2px 8px;cursor:pointer;font-size:12px;color:inherit}#asst button.mini.on{background:#dff6d5;border-color:#9bd48a;color:#1f6b00}'
+'#asst-body{flex:1;overflow:auto;padding:10px 12px;display:flex;flex-direction:column;gap:10px}'
+'.hl{display:flex;align-items:center;gap:8px;font-size:15px;font-weight:600}.hl i{width:11px;height:11px;border-radius:50%;flex:none}.hl small{font-weight:400;color:var(--mut);margin-left:auto;font-size:11px}'
+'.lc{display:grid;grid-template-columns:1fr auto;gap:2px 10px;background:var(--card);border-radius:10px;padding:8px 10px}.lc .nm{font-weight:600}.lc .nm em{font-style:normal;font-size:11px;font-weight:600;border-radius:9px;padding:1px 7px;margin-left:6px;color:#fff}.lc .big{font-size:18px;font-weight:600;text-align:right}.lc .big small{font-size:11px;font-weight:400;color:var(--mut)}.lc .sub{color:var(--mut);font-size:11.5px}.lc .sp{grid-column:1/3;display:flex;gap:10px}.lc .sp div{flex:1}.lc .sp small{display:block;color:var(--mut);font-size:10.5px}'
+'.fd{display:flex;flex-direction:column;gap:4px}.fd div{display:flex;gap:7px;align-items:flex-start}.fd i{width:8px;height:8px;border-radius:50%;margin-top:5px;flex:none}.sec{font-size:11px;text-transform:uppercase;letter-spacing:.04em;color:var(--mut);margin:2px 0 -4px}'
+'.ic{display:flex;gap:8px;align-items:baseline;padding:3px 0;border-top:1px solid var(--bd);cursor:pointer}.ic b{font-weight:600;white-space:nowrap}.ic span{color:var(--mut);flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}'
+'.am{word-break:break-word;border-radius:10px;padding:8px 10px;max-width:96%}.am.user{align-self:flex-end;background:#0f7ae5;color:#fff;white-space:pre-wrap}.am.bot{background:var(--card)}.am.err{background:#fde0df;color:#a8120e}.am p{margin:0 0 4px}.am ul{margin:2px 0 4px;padding-left:18px}.am li{margin:1px 0}'
+'.chk{font-size:11px;color:var(--mut)}.chk summary{cursor:pointer}.chk div{padding-left:10px}'
+'.card{border:1px solid var(--bd);border-left:4px solid #0f7ae5;border-radius:8px;padding:8px 10px;word-break:break-word}.card.followup{border-left-color:#7a4de0}.card.notice{border-left-color:#c98600}.card h4{margin:0 0 4px;font-size:11.5px;color:var(--mut);font-weight:600}.card p{margin:0 0 4px}.card ul{margin:2px 0 4px;padding-left:18px}'
+'.invs{display:flex;flex-direction:column;gap:5px}.inv{display:flex;align-items:center;gap:8px;border:1px solid #e6c36a;background:#fff7e0;color:#6b4a00;border-radius:16px;padding:4px 10px;font-size:12px;cursor:pointer}.inv i{width:8px;height:8px;border-radius:50%;background:#c98600;flex:none;animation:asp 1.4s ease-in-out infinite}.inv.run i{background:#0f7ae5}.inv span{flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}.inv small{color:#8a6a1f;font-size:11px;white-space:nowrap}@keyframes asp{50%{opacity:.25}}'
+'.sens{display:flex;gap:5px;flex-wrap:wrap}.sen{border:1px solid var(--bd);border-radius:12px;padding:1px 9px;font-size:11.5px;cursor:pointer;display:flex;gap:5px;align-items:center;background:none;color:inherit}.sen i{width:7px;height:7px;border-radius:50%}'
+'.card.resolved{border-left-color:#1f9d55}.card.escalation{border-left-color:#d64545}.card.unresolved{border-left-color:#c98600}.card.insight{border-left-color:#0f7ae5}'
+'.quiet{font-size:11px;color:var(--mut);display:flex;justify-content:space-between;gap:8px}.quiet button{border:0;background:none;color:#0f7ae5;cursor:pointer;font-size:11px;padding:0}'
+'.chart{margin:4px 0}.chart small{display:flex;justify-content:space-between;color:var(--mut);font-size:10.5px}.chart svg{display:block;width:100%;height:84px;background:var(--card);border-radius:6px}'
+'#asst-chips{display:flex;gap:6px;flex-wrap:wrap;padding:6px 12px 0}#asst-chips button{border:1px solid #cfd5dd;background:none;border-radius:12px;padding:2px 9px;font-size:11.5px;cursor:pointer;color:inherit}'
+'#asst form{display:flex;gap:6px;padding:8px 12px 10px}#asst textarea{flex:1;resize:none;height:40px;border:1px solid #cfd5dd;border-radius:8px;padding:6px 8px;font:inherit;background:inherit;color:inherit}#asst form button{border:0;background:#0f7ae5;color:#fff;border-radius:8px;padding:0 14px;font-weight:600;cursor:pointer}#asst form button:disabled{opacity:.5}'
+'html[data-theme=dark] #asst{--bd:#3a404b;--mut:#9aa1ab;--card:#262b33;background:#1b1f26;color:#e3e7ed;border-color:#3a404b}html[data-theme=dark] #asst button.mini{border-color:#3a404b}html[data-theme=dark] #asst textarea,html[data-theme=dark] #asst-chips button{border-color:#3a404b}';
document.head.appendChild(st);
const NS='http://www.w3.org/2000/svg';
const el=(tag,cls,text)=>{const e=document.createElement(tag);if(cls)e.className=cls;if(text!==undefined)e.textContent=text;return e};
const fmt=(v,d)=>v==null||isNaN(v)?'\u2013':(Math.abs(v)>=100?v.toFixed(0):v.toFixed(d==null?1:d));
function svg(tag,attrs){const e=document.createElementNS(NS,tag);for(const k in attrs)e.setAttribute(k,attrs[k]);return e}
// spark draws a line (average) over a faint band up to the maximum.
function spark(pts,color,w,h){const s=svg('svg',{viewBox:'0 0 '+w+' '+h,preserveAspectRatio:'none',width:'100%',height:h});if(!pts||pts.length<2){s.appendChild(svg('line',{x1:0,x2:w,y1:h-1,y2:h-1,stroke:color,'stroke-opacity':.3}));return s}
const t0=pts[0][0],t1=pts[pts.length-1][0]||t0+1;let hi=0;for(const p of pts)hi=Math.max(hi,p[2],p[1]);hi=hi||1;
const X=t=>(t-t0)/Math.max(1,t1-t0)*w,Y=v=>h-2-(v/hi)*(h-4);
s.appendChild(svg('polygon',{points:pts.map(p=>X(p[0])+','+Y(p[2])).join(' ')+' '+pts.slice().reverse().map(p=>X(p[0])+','+Y(p[1])).join(' '),fill:color,'fill-opacity':.15}));
s.appendChild(svg('polyline',{points:pts.map(p=>X(p[0])+','+Y(p[1])).join(' '),fill:'none',stroke:color,'stroke-width':1.6,'stroke-linejoin':'round','vector-effect':'non-scaling-stroke'}));return s}
const tab=el('button');tab.id='asst-tab';tab.title='Network assistant';const badge=el('span','n');badge.hidden=true;tab.append(badge,el('span','','Network assistant'));
const panel=el('aside');panel.id='asst';panel.setAttribute('aria-label','Network assistant');
const head=el('header'),sub=el('span'),pro=el('button','mini'),rst=el('button','mini','New chat'),close=el('button','mini','\u00d7');close.setAttribute('aria-label','Close');pro.title='React to incidents without being asked';head.append(el('b','','Network assistant'),sub,pro,rst,close);
const body=el('div');body.id='asst-body';const invBox=el('div','invs'),briefBox=el('div'),feed=el('div');feed.style.cssText='display:flex;flex-direction:column;gap:8px';body.append(invBox,briefBox,feed);
const chips=el('div');chips.id='asst-chips';
const form=el('form'),box=el('textarea'),send=el('button','','Send');box.placeholder='Ask about your connection\u2026';box.setAttribute('aria-label','Question');send.type='submit';form.append(box,send);
panel.append(head,body,chips,form);document.body.append(tab,panel);
let unread=0,lastPost=0,busy=false,status={},openIncident=null;
const scroll=()=>{body.scrollTop=body.scrollHeight};
const bump=()=>{if(!panel.classList.contains('open')){unread++;badge.hidden=false;badge.textContent=unread}};
async function call(path,method,b){const r=await fetch('/api/assistant/'+path,{method:method||'GET',headers:H,body:b===undefined?undefined:JSON.stringify(b)});if(!r.ok)throw new Error((await r.text()).trim()||r.status);return r.json()}
// ---- the brief
function renderBrief(b){briefBox.replaceChildren();if(!b||!b.headline)return;
const hl=el('div','hl'),dot=el('i');dot.style.background=COL[b.headline.level==='down'?'bad':b.headline.level==='degraded'?'warn':b.headline.level==='ok'?'ok':'unknown'];hl.append(dot,el('span','',b.headline.text),el('small','',b.at.slice(11)));briefBox.appendChild(hl);
if((b.sensors||[]).length){const sn=el('div','sens');for(const x of b.sensors){const c=el('button','sen'),d=el('i');d.style.background=x.concerning?COL.bad:x.notable?COL.warn:x.info?COL.ok:'#b8bec7';c.append(d,el('span','',x.name));c.type='button';c.title=x.role+(x.latest?' \u2014 '+x.latest:'');c.onclick=()=>{box.value='What does the '+x.name+' sensor show?';form.requestSubmit()};sn.appendChild(c)}briefBox.appendChild(sn)}
for(const l of b.lines||[]){const c=el('div','lc'),nm=el('div','nm',l.name),badge=el('em','',l.state);badge.style.background=COL[l.state]||COL.unknown;nm.appendChild(badge);
const big=el('div','big',fmt(l.rtt_ms,0));big.appendChild(el('small','',' ms'));
const f1=l.failures_1h,f24=l.failures_24h;const subt=el('div','sub','normally '+fmt(l.rtt_normal_ms,0)+' ms \u00b7 jitter '+fmt(l.jitter_ms)+' ms \u00b7 '+(f1||f24?f1+' drops/h, '+f24+'/24h':'no drops in 24 h'));
const fl=el('div','sub',l.state_for_s>=90?'for '+Math.round(l.state_for_s/60)+' min':'for '+l.state_for_s+' s');fl.style.textAlign='right';
const sp=el('div','sp'),a=el('div'),d=el('div');a.append(spark(l.rtt_series,'#0f7ae5',160,30),el('small','','round trip, 30 min'));
const dl=(l.down_mbps_series||[]).reduce((m,p)=>Math.max(m,p[2]),0);d.append(spark(l.down_mbps_series,'#1f9d55',160,30),el('small','','download, peak '+fmt(dl)+' Mbit/s'));sp.append(a,d);
c.append(nm,big,subt,fl,sp);briefBox.appendChild(c)}
const tr=b.traffic||{};if((tr.queue_expired_per_s||[]).length>1||(tr.upload_copies_lost_per_s||[]).length>1){const c=el('div','lc'),sp=el('div','sp'),q=el('div'),u=el('div');
const pk=s=>(s||[]).reduce((m,p)=>Math.max(m,p[2]),0);q.append(spark(tr.queue_expired_per_s,'#c98600',160,28),el('small','','send-queue drops/s, peak '+fmt(pk(tr.queue_expired_per_s),0)));u.append(spark(tr.upload_copies_lost_per_s,'#d64545',160,28),el('small','','upload copies lost/s, peak '+fmt(pk(tr.upload_copies_lost_per_s),0)));sp.append(q,u);c.appendChild(sp);c.querySelector('.sp').style.gridColumn='1/3';c.style.gridTemplateColumns='1fr';briefBox.appendChild(c)}
briefBox.appendChild(el('div','sec','Findings'));const fd=el('div','fd');for(const f of b.findings||[]){const r=el('div'),i=el('i');i.style.background=COL[f.level]||COL.info;r.append(i,el('span','',f.text));fd.appendChild(r)}briefBox.appendChild(fd);
if((b.incidents||[]).length){briefBox.appendChild(el('div','sec','Incidents'));for(const n of b.incidents){const r=el('div','ic'),w=el('b','',n.opened.slice(11,16)),i=el('i');r.title='Ask about this incident';
const when=n.open?'ongoing':fmt(n.duration_s,0)+' s';const ab=n.absorption||'',ac=ab==='absorbed'?COL.ok:ab==='partial'?COL.warn:ab==='failed'?COL.bad:COL.unknown,tag=el('em','',ab||'open');tag.style.cssText='font-style:normal;font-size:10.5px;font-weight:600;color:#fff;border-radius:8px;padding:0 6px;background:'+ac;r.append(w,tag,el('span','',n.absorption_summary||n.top_fault||''),el('small','',when));r.onclick=()=>{box.value='Explain incident '+n.id;form.requestSubmit()};briefBox.appendChild(r)}}
}
async function loadBrief(){try{renderBrief(await call('brief'))}catch(e){}}
setInterval(()=>{if(panel.classList.contains('open')){loadBrief();loadStatus()}},5000);
// ---- text with a little markup
function inline(parent,text){const parts=text.split(/(\*\*[^*]+\*\*)/);for(const p of parts){if(p.startsWith('**')&&p.endsWith('**')&&p.length>4)parent.appendChild(el('b','',p.slice(2,-2)));else if(p)parent.appendChild(document.createTextNode(p))}}
async function chart(metric,minutes){const box=el('div','chart'),cap=el('small'),lab=el('span','',metric.replace(/_/g,' ')+', '+minutes+' min'),val=el('span');cap.append(lab,val);box.appendChild(cap);
try{const pts=await call('series?metric='+encodeURIComponent(metric)+'&minutes='+minutes);const w=360,h=84;const s=spark(pts,'#0f7ae5',w,h);s.setAttribute('height',h);box.appendChild(s);const last=pts[pts.length-1],hi=pts.reduce((m,p)=>Math.max(m,p[2]),0);val.textContent='now '+fmt(last[1])+' \u00b7 peak '+fmt(hi)}catch(e){box.appendChild(el('small','','no data for '+metric))}return box}
function render(target,text){let list=null;for(const raw of text.split('\n')){const line=raw.trimEnd();if(!line.trim()){list=null;continue}
const ch=line.match(/^\s*\{\{chart\s+([\w.]+)\s+(\d+)\s*\}\}\s*$/);if(ch){list=null;const m=Math.min(360,Math.max(5,+ch[2]));const ph=el('div');target.appendChild(ph);chart(ch[1],m).then(c=>ph.replaceWith(c));continue}
const b=line.match(/^\s*[-\u2022*]\s+(.*)$/);if(b){if(!list){list=el('ul');target.appendChild(list)}const li=el('li');inline(li,b[1]);list.appendChild(li);continue}
list=null;const p=el('p');inline(p,line.replace(/^#+\s*/,''));target.appendChild(p)}}
// ---- the conversation
function add(cls,text){const d=el('div',cls);if(text!==undefined)d.textContent=text;feed.appendChild(d);scroll();return d}
function renderStatus(){sub.textContent=status.ready?(status.model+' \u00b7 '+status.gateway):(status.problem||'not ready');pro.textContent=status.proactive?'Proactive: on':'Proactive: off';pro.classList.toggle('on',!!status.proactive);send.disabled=busy||!status.ready;
invBox.replaceChildren();
for(const c of status.investigating||[]){const r=el('div','inv'+(c.running?' run':'')),d=el('i'),t=el('span','',c.title),w=el('small','',c.running?'checking now':c.next?'next check '+new Date(c.next).toLocaleTimeString().slice(0,5):'');r.title='Being investigated'+(c.sensor?' with the '+c.sensor+' sensor':'')+'. Click to ask where it stands.';r.append(d,t,w);r.onclick=()=>{box.value='Where does the investigation \u201c'+c.title+'\u201d stand?';form.requestSubmit()};invBox.appendChild(r)}}
async function loadStatus(){try{status=await call('status');renderStatus()}catch(e){sub.textContent=e.message}}
pro.onclick=async()=>{try{status=await call('proactive','POST',{on:!status.proactive});renderStatus()}catch(e){}};
rst.onclick=async()=>{try{await call('reset','POST');feed.replaceChildren()}catch(e){}};
tab.onclick=()=>{panel.classList.toggle('open');if(panel.classList.contains('open')){unread=0;badge.hidden=true;loadBrief();loadStatus();scroll();box.focus()}};
close.onclick=()=>panel.classList.remove('open');
function readSSE(res,on){const rd=res.body.getReader(),dec=new TextDecoder();let buf='';return(async()=>{for(;;){const{done,value}=await rd.read();if(done)return;buf+=dec.decode(value,{stream:true});let i;while((i=buf.indexOf('\n\n'))>=0){const blk=buf.slice(0,i);buf=buf.slice(i+2);let ev='message',data='';for(const l of blk.split('\n')){if(l.startsWith('event:'))ev=l.slice(6).trim();else if(l.startsWith('data:'))data+=l.slice(5).trim()}if(data){try{on(ev,JSON.parse(data))}catch(e){}}}}})()}
async function ask(q){busy=true;renderStatus();add('am user',q);const bot=el('div','am bot'),checked=el('details','chk'),sum=el('summary','','Working\u2026');checked.appendChild(sum);let text='',n=0,shown=false;
const show=()=>{if(!shown){feed.append(checked,bot);shown=true}};
try{const res=await fetch('/api/assistant/chat',{method:'POST',headers:H,body:JSON.stringify({question:q})});if(!res.ok)throw new Error((await res.text()).trim()||res.status);show();
await readSSE(res,(ev,e)=>{if(e.type==='text'){text+=e.text;sum.textContent=n?'Checked '+n+' source'+(n>1?'s':''):'Answering';bot.replaceChildren();render(bot,text);scroll()}
else if(e.type==='tool'){n++;sum.textContent='Checking\u2026 ('+n+')';checked.appendChild(el('div','',e.name+(e.args&&e.args!=='{}'?' '+e.args:'')))}
else if(e.type==='error'){add('am err',e.error)}})}
catch(e){add('am err',e.message)}
if(!n)checked.remove();else sum.textContent='Checked '+n+' source'+(n>1?'s':'');if(!text.trim())bot.remove();
busy=false;loadStatus();loadBrief()}
form.onsubmit=ev=>{ev.preventDefault();const q=box.value.trim();if(!q||busy||!status.ready)return;box.value='';ask(q)};
box.onkeydown=ev=>{if(ev.key==='Enter'&&!ev.shiftKey){ev.preventDefault();form.requestSubmit()}};
for(const[t,q]of[['What is wrong?','What is wrong right now, if anything?'],['Compare lines','Compare the lines over the last hour'],['Why drops?','Why is the worst line dropping?'],['Last hour','What happened in the last hour?']]){const c=el('button','',t);c.type='button';c.onclick=()=>{box.value=q;form.requestSubmit()};chips.appendChild(c)}
// ---- what it posts on its own
function showPost(p){if(p.kind==='event'){return}
if(p.kind==='followup_scheduled'){loadStatus();return}
loadStatus();
const c=el('div','card '+(['resolved','escalation','unresolved','insight','notice'].includes(p.kind)?p.kind:'')),h=el('h4','',new Date(p.at).toLocaleTimeString().slice(0,5)+' \u00b7 '+(p.title||p.kind));c.append(h);render(c,p.text||'');feed.appendChild(c);scroll();bump();loadBrief()}
async function follow(){for(;;){try{const res=await fetch('/api/assistant/stream?since='+lastPost,{headers:H});if(!res.ok)throw new Error(res.status);await readSSE(res,(ev,p)=>{if(ev==='post'&&p.id>lastPost){lastPost=p.id;showPost(p)}})}catch(e){}await new Promise(r=>setTimeout(r,5000))}}
loadStatus().then(follow);loadBrief();
})();
