// Sidebar assistant. A tab on the right edge opens a chat with the network analyst. The analyst runs in the client
// (the key never reaches this page) and also speaks on its own: incident analyses, follow-up results and warnings arrive
// through /api/assistant/stream. Everything it says is untrusted text and is only ever set as textContent.
(function(){
const st=document.createElement('style');
st.textContent='#asst-tab{position:fixed;right:0;top:42%;z-index:60;writing-mode:vertical-rl;transform:rotate(180deg);background:#0f7ae5;color:#fff;border:0;border-radius:0 10px 10px 0;padding:14px 8px;font:600 13px system-ui,sans-serif;cursor:pointer;box-shadow:0 2px 8px #0003}#asst-tab .n{display:inline-block;transform:rotate(180deg);background:#e5361b;border-radius:9px;min-width:18px;padding:0 4px;margin-bottom:6px;font-size:11px;text-align:center}'
+'#asst{position:fixed;top:0;right:0;bottom:0;width:400px;max-width:100vw;z-index:61;display:none;flex-direction:column;background:#fff;color:#1c2128;border-left:1px solid #d7dce3;box-shadow:-4px 0 18px #0002;font:13px/1.45 system-ui,sans-serif}#asst.open{display:flex}'
+'#asst header{display:flex;align-items:center;gap:8px;padding:10px 12px;border-bottom:1px solid #e1e5eb}#asst header b{font-size:14px}#asst header span{color:#7b8089;font-size:11px;flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}#asst button.mini{border:1px solid #cfd5dd;background:#f5f7fa;border-radius:6px;padding:3px 8px;cursor:pointer;font-size:12px;color:inherit}#asst button.mini.on{background:#dff6d5;border-color:#9bd48a}'
+'#asst-msgs{flex:1;overflow:auto;padding:10px 12px;display:flex;flex-direction:column;gap:8px}.am{white-space:pre-wrap;word-break:break-word;border-radius:10px;padding:8px 10px;max-width:96%}.am.user{align-self:flex-end;background:#0f7ae5;color:#fff}.am.bot{background:#eef1f5}.am.err{background:#fde0df;color:#a8120e}'
+'.am.step{font-size:11px;color:#7b8089;background:none;padding:0 4px;white-space:normal}.card{border:1px solid #d7dce3;border-left:4px solid #0f7ae5;border-radius:8px;padding:8px 10px;white-space:pre-wrap;word-break:break-word}.card.followup{border-left-color:#7a4de0}.card.notice{border-left-color:#c98600}.card.event{border-left-color:#c8ccd2;font-size:12px;color:#5a616b;padding:4px 8px}.card h4{margin:0 0 4px;font-size:12px;color:#5a616b}'
+'#asst-fu{padding:0 12px;font-size:12px;color:#5a616b}#asst-fu div{display:flex;gap:6px;align-items:center;padding:2px 0}#asst-fu span{flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}'
+'#asst form{display:flex;gap:6px;padding:10px 12px;border-top:1px solid #e1e5eb}#asst textarea{flex:1;resize:none;height:44px;border:1px solid #cfd5dd;border-radius:8px;padding:6px 8px;font:inherit;background:inherit;color:inherit}#asst form button{border:0;background:#0f7ae5;color:#fff;border-radius:8px;padding:0 14px;font-weight:600;cursor:pointer}#asst form button:disabled{opacity:.5}'
+'html[data-theme=dark] #asst{background:#1b1f26;color:#e3e7ed;border-color:#3a404b}html[data-theme=dark] #asst header,html[data-theme=dark] #asst form{border-color:#3a404b}html[data-theme=dark] .am.bot{background:#262b33}html[data-theme=dark] .card{border-color:#3a404b}html[data-theme=dark] #asst button.mini{background:#262b33;border-color:#3a404b}html[data-theme=dark] .card.event{color:#9aa1ab}';
document.head.appendChild(st);
const tab=document.createElement('button');tab.id='asst-tab';tab.title='Network assistant';
const tabText=document.createElement('span');tabText.textContent='Network assistant';const badge=document.createElement('span');badge.className='n';badge.hidden=true;tab.append(badge,tabText);
const panel=document.createElement('aside');panel.id='asst';panel.setAttribute('aria-label','Network assistant');
const head=document.createElement('header'),title=document.createElement('b'),sub=document.createElement('span'),pro=document.createElement('button'),rst=document.createElement('button'),close=document.createElement('button');
title.textContent='Network assistant';pro.className='mini';pro.title='Let the assistant react to incidents without being asked';rst.className='mini';rst.textContent='New chat';close.className='mini';close.textContent='\u00d7';close.setAttribute('aria-label','Close');
head.append(title,sub,pro,rst,close);
const msgs=document.createElement('div');msgs.id='asst-msgs';
const fu=document.createElement('div');fu.id='asst-fu';
const form=document.createElement('form'),box=document.createElement('textarea'),send=document.createElement('button');
box.placeholder='Ask about your connection\u2026';box.setAttribute('aria-label','Question');send.textContent='Send';send.type='submit';form.append(box,send);
panel.append(head,msgs,fu,form);document.body.append(tab,panel);
let unread=0,lastPost=0,busy=false,status={};
function add(cls,text,parent){const d=document.createElement('div');d.className=cls;d.textContent=text;(parent||msgs).appendChild(d);scroll();return d}
function scroll(){msgs.scrollTop=msgs.scrollHeight}
function bump(){if(!panel.classList.contains('open')){unread++;badge.hidden=false;badge.textContent=unread}}
tab.onclick=()=>{panel.classList.toggle('open');if(panel.classList.contains('open')){unread=0;badge.hidden=true;scroll();box.focus();loadStatus()}};
close.onclick=()=>panel.classList.remove('open');
async function call(path,method,body){const r=await fetch('/api/assistant/'+path,{method:method||'GET',headers:H,body:body===undefined?undefined:JSON.stringify(body)});if(!r.ok)throw new Error((await r.text()).trim()||r.status);return r.json()}
function renderStatus(){sub.textContent=status.ready?(status.model+' via '+status.gateway):(status.problem||'not ready');pro.textContent=status.proactive?'Proactive: on':'Proactive: off';pro.classList.toggle('on',!!status.proactive);send.disabled=busy||!status.ready;
fu.replaceChildren();if((status.followups||[]).length){const h=document.createElement('div');h.textContent='Follow-ups it scheduled:';fu.appendChild(h)}
for(const f of status.followups||[]){const row=document.createElement('div'),t=document.createElement('span'),x=document.createElement('button');t.textContent='#'+f.id+' '+new Date(f.due).toLocaleTimeString()+' \u2013 '+f.instruction;t.title=f.instruction;x.className='mini';x.textContent='Cancel';x.onclick=async()=>{try{status=await call('followup/cancel?id='+f.id,'POST');renderStatus()}catch(e){add('am err',e.message)}};row.append(t,x);fu.appendChild(row)}}
async function loadStatus(){try{status=await call('status');renderStatus()}catch(e){sub.textContent=e.message}}
pro.onclick=async()=>{try{status=await call('proactive','POST',{on:!status.proactive});renderStatus()}catch(e){add('am err',e.message)}};
rst.onclick=async()=>{try{await call('reset','POST');msgs.replaceChildren()}catch(e){add('am err',e.message)}};
function readSSE(res,onEvent){const reader=res.body.getReader(),dec=new TextDecoder();let buf='';return(async()=>{for(;;){const{done,value}=await reader.read();if(done)return;buf+=dec.decode(value,{stream:true});let i;while((i=buf.indexOf('\n\n'))>=0){const block=buf.slice(0,i);buf=buf.slice(i+2);let ev='message',data='';for(const line of block.split('\n')){if(line.startsWith('event:'))ev=line.slice(6).trim();else if(line.startsWith('data:'))data+=line.slice(5).trim()}if(data){try{onEvent(ev,JSON.parse(data))}catch(e){}}}}})()}
async function ask(q){busy=true;renderStatus();add('am user',q);let bot=null;
try{const res=await fetch('/api/assistant/chat',{method:'POST',headers:H,body:JSON.stringify({question:q})});if(!res.ok)throw new Error((await res.text()).trim()||res.status);
await readSSE(res,(ev,e)=>{if(e.type==='text'){if(!bot)bot=add('am bot','');bot.textContent+=e.text;scroll()}
else if(e.type==='tool'){bot=null;add('am step','\u2026 '+e.name+(e.args&&e.args!=='{}'?' '+e.args:''))}
else if(e.type==='tool_result'){add('am step','   '+e.name+' \u2192 '+(e.error?'error: '+e.error:e.bytes+' bytes, '+e.ms+' ms'))}
else if(e.type==='error'){add('am err',e.error)}})}
catch(e){add('am err',e.message)}
busy=false;loadStatus()}
form.onsubmit=ev=>{ev.preventDefault();const q=box.value.trim();if(!q||busy||!status.ready)return;box.value='';ask(q)};
box.onkeydown=ev=>{if(ev.key==='Enter'&&!ev.shiftKey){ev.preventDefault();form.requestSubmit()}};
function showPost(p){if(p.kind==='event'&&Date.now()-new Date(p.at)>300000)return;const c=document.createElement('div');c.className='card '+(p.kind==='followup'||p.kind==='followup_scheduled'?'followup':p.kind);const h=document.createElement('h4');h.textContent=new Date(p.at).toLocaleTimeString()+' \u00b7 '+(p.title||p.kind);c.append(h,document.createTextNode(p.text||''));msgs.appendChild(c);scroll();if(p.kind!=='event')bump();if(p.kind==='followup_scheduled')loadStatus()}
async function follow(){for(;;){try{const res=await fetch('/api/assistant/stream?since='+lastPost,{headers:H});if(!res.ok)throw new Error(res.status);await readSSE(res,(ev,p)=>{if(ev==='post'&&p.id>lastPost){lastPost=p.id;showPost(p)}})}catch(e){}await new Promise(r=>setTimeout(r,5000))}}
loadStatus().then(follow);
})();
