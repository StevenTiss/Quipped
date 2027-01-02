// ---------- three tracks ----------
// An open clip starts out alone on the bottom track, trimmed with the red
// handles. Cutting it, or adding another clip, turns it into an edit: pieces on
// three tracks. Where they overlap, the bottom track shows in front.
let M=null;            // the edit: {clips:[piece], sel:id, t:white line, playing}
let shown=10,serial=1; // seconds the timeline spans; the next piece's number
const size1=c=>c.out-c.in,stop1=c=>c.start+size1(c),near=(x,y)=>Math.abs(x-y)<.002;
const cur=()=>M?M.t:want??v.currentTime,span=()=>M?shown:dur;
const chosen=()=>M?.clips.find(c=>c.id===M.sel);
const total=()=>M.clips.reduce((m,c)=>Math.max(m,stop1(c)),0);
const facts={}; // each clip file's length, size and sound tracks
async function fact(name){
  if(!facts[name]){const d=await api(url('tracks',{clip:name}));if(!d.duration||!d.width)throw Error('That clip can’t be used.');facts[name]=d}
  return facts[name];
}
const canvas=()=>M.clips.map(c=>facts[c.clip]).filter(Boolean).reduce((m,f)=>f.width*f.height>m[0]*m[1]?[f.width,f.height]:m,[16,9]);

// ---------- undo ----------
let undos=[],redos=[],lastKey='',lastTime=0;
const snap=()=>JSON.stringify(M?{clips:M.clips,sel:M.sel,t:M.t}:{one:clip,a,b,gains:Object.fromEntries(sounds.map(x=>[x.track,x.gain]))});
// Call before changing anything. Changes with the same key in quick succession count as one.
function remember(key=''){
  const now=Date.now();
  if(!key||key!==lastKey||now-lastTime>900){undos.push(snap());if(undos.length>100)undos.shift();redos=[]}
  lastKey=key;lastTime=now;$('undo').disabled=false;
}
function travel(from,to){
  if(!from.length||busy)return;
  to.push(snap());lastKey='';
  const s=JSON.parse(from.pop());
  if(s.clips)resume(s);else{leave();open1(s.one,s)}
  $('undo').disabled=!undos.length;
}
const undo=()=>travel(undos,redos),redo=()=>travel(redos,undos);

// ---------- between one clip and an edit ----------
function enter(){
  if(M)return;
  remember();
  const t=cur(),name=clip,gains={};
  for(const x of sounds)if(x.gain!==1)gains[x.track]=x.gain;
  facts[name]??={width:v.videoWidth,height:v.videoHeight,duration:dur,mixed,tracks:sounds.map(x=>({track:x.track,name:x.name}))};
  const c={id:serial++,clip:name,track:0,start:0,in:a,out:b,opacity:1,fadeIn:0,fadeOut:0,gains,whole:a<.001&&b>dur-.001};
  if($('name').value===name.replace(/\.mp4$/i,'')+' trimmed')$('name').value=name.replace(/\.mp4$/i,'')+' edited';
  begin({clips:[c],sel:c.id,t:lim(t-a,0,Math.max(0,b-a-.001))});
}
function begin(m){
  v.pause();previewing=false;want=null;clip=null;soundFor(null);saved=null;
  M=m;M.playing=false;M.bare=true;
  $('empty').hidden=$('track').hidden=true;$('stack').hidden=$('lane0').hidden=$('piece').hidden=false;
  for(const i of['tracks','ruler','ctl','save','outbox'])$(i).hidden=false;
  $('tracks').classList.add('many');
  for(const x of $('list').querySelectorAll('[data-name]'))x.setAttribute('aria-current',false);
  say(help2);changed();
}
async function resume(s){
  const old=M;
  if(old){halt();M={...s,playing:false}}else begin(s);
  serial=Math.max(serial,...s.clips.map(c=>c.id+1));
  changed();
  try{await Promise.all([...new Set(s.clips.map(c=>c.clip))].map(fact))}catch(e){say(e.message,true)}
  if(M)changed();
}
function leave(){
  if(!M)return;
  halt();M=null;dur=0;
  for(const p of pool)drop(p);pool=[];
  for(const e of document.querySelectorAll('.piece,.behind'))e.remove();
  $('stack').hidden=$('lane0').hidden=$('piece').hidden=true;$('track').hidden=false;
  $('tracks').classList.remove('many');$('sound').style.minHeight='';keep();
}
// The edit is kept by Quipped itself, so it survives closing the window.
let keeping=0;
function keep(){clearTimeout(keeping);keeping=setTimeout(flush,500)}
const packed=()=>M&&M.clips.length?JSON.stringify({clips:M.clips,sel:M.sel,t:M.t,name:$('name').value}):'null';
function flush(){if(keeping){clearTimeout(keeping);keeping=0;fetch('project',{method:'POST',body:packed()}).catch(()=>{})}}
addEventListener('pagehide',()=>{if(keeping)navigator.sendBeacon('project',packed())});
$('name').addEventListener('input',()=>{if(M)keep()});

// ---------- editing ----------
// The free spot on a track nearest to where something was put.
function fit(track,start,len,id){
  let best=null,from=0;
  const row=M.clips.filter(c=>c.track===track&&c.id!==id).sort((x,y)=>x.start-y.start);
  for(const to of[...row,null]){
    const end=to?to.start:Infinity;
    if(end-from>=len-.002){const s=Math.max(from,Math.min(start,end-len));if(best===null||Math.abs(s-start)<Math.abs(best-start))best=s}
    if(to)from=Math.max(from,stop1(to));
  }
  return Math.max(0,best);
}
// A new clip goes in whole. On an empty track it starts together with the first
// clip; otherwise it follows the last one there.
async function add(name,track){
  if(busy)return;
  let f;try{f=await fact(name)}catch(e){say(e.message,true);return}
  if(!M){if(!dur)return;enter()}else remember();
  const early=l=>l.length?Math.min(...l.map(c=>c.start)):0,on=k=>M.clips.filter(c=>c.track===k),row=on(track),main=on(0);
  const start=row.length?Math.max(...row.map(stop1)):early(main.length?main:M.clips);
  const c={id:serial++,clip:name,track,start,in:0,out:f.duration,opacity:1,fadeIn:0,fadeOut:0,gains:{},whole:true};
  M.clips.push(c);M.sel=c.id;
  const cut=even(c);changed();
  if(cut>.05)say('Took '+(cut<.95?cut.toFixed(1)+' s':'a second')+' off the start of the longer clip so they end together.');
}
// Recordings of the same length differ by up to a second, as each has to begin
// at a full picture. Clips placed side by side that nearly match are evened out.
// It comes off the start, which is the extra; the end is the moment that was saved.
function even(c){
  const mates=M.clips.filter(x=>near(x.start,c.start)&&Math.abs(stop1(x)-stop1(c))<1.1),len=Math.min(...mates.map(size1));
  let most=0;
  for(const x of mates)if(x.whole&&size1(x)>len){most=Math.max(most,size1(x)-len);x.in=x.out-len}
  return most;
}
function split(){
  if(busy||!dur)return;
  const t=cur(),room=c=>t>c.start+MIN/2&&t<stop1(c)-MIN/2;
  if(!M){if(!(t>a+MIN/2&&t<b-MIN/2)){say('Put the white line where you want the cut, then press Split.');return}enter()}
  else{
    if(!M.clips.some(room)){say('Put the white line over a clip, then press Split.');return}
    remember();
  }
  const T=M.t,c=[chosen(),...[...M.clips].sort((x,y)=>x.track-y.track)].find(c=>c&&T>c.start+MIN/2&&T<stop1(c)-MIN/2);
  const d={...c,id:serial++,start:T,in:c.in+T-c.start,fadeIn:0,gains:{...c.gains}};
  c.whole=d.whole=false;c.out=d.in;c.fadeOut=0;M.clips.push(d);M.sel=d.id;changed();
}
function remove(close){
  const c=chosen();if(!c||busy)return;
  remember();
  M.clips=M.clips.filter(x=>x!==c);
  if(close)for(const x of M.clips)if(x.track===c.track&&x.start>=c.start)x.start=Math.max(0,x.start-size1(c));
  M.sel=null;changed();
  if(!close&&M.clips.some(x=>x.track===c.track&&x.start>c.start))say('Deleted. Hold Shift while deleting to close the gap too.');
}
// Moves one end of a piece, keeping it inside its clip and off its neighbours.
function trimTo(c,end,t){
  c.whole=false;c.cut=Date.now();
  const row=M.clips.filter(x=>x.track===c.track&&x!==c);
  if(end==='in'){
    const floor=Math.max(0,c.start-c.in,...row.filter(x=>x.start<c.start).map(stop1));
    const s=lim(t,floor,stop1(c)-MIN);c.in=Math.max(0,c.in+s-c.start);c.start=s;
  }else{
    const roof=Math.min(c.start+(facts[c.clip]?.duration??c.out)-c.in,...row.filter(x=>x.start>c.start).map(x=>x.start));
    c.out=c.in+lim(t,c.start+MIN,Math.max(c.start+MIN,roof))-c.start;
  }
}
function trimSel(end,t){
  const c=chosen();if(!c||!isFinite(t)){draw();return}
  remember('trim'+end+c.id);trimTo(c,end,t);changed();
}
// Pulls a time onto a nearby edge or the white line.
function snapTo(times,skip,line){
  const reach=8/$('tracks').clientWidth*shown,marks=[0,line,...M.clips.filter(c=>c.id!==skip).flatMap(c=>[c.start,stop1(c)])];
  let by=Infinity;
  for(const t of times)for(const m of marks)if(Math.abs(m-t)<Math.min(reach,Math.abs(by)))by=m-t;
  return isFinite(by)?by:0;
}
const laneAt=y=>{for(const i of[2,1]){const r=$('lane'+i).getBoundingClientRect();if(y<r.bottom+2)return i}return 0};
function laneDown(e){
  if(e.button)return;
  // The chosen piece's handles come first, before the white line or a piece next to it.
  const hit=document.elementsFromPoint(e.clientX,e.clientY).find(x=>x.matches('.piece.sel .grip'))||e.target;
  const box=$('tracks'),el=hit.closest('.piece'),c=el&&M.clips.find(x=>x.id===+el.dataset.id);
  const kind=hit.dataset?.end||(c?'move':'line'),x0=e.clientX,y0=e.clientY,line=M.t,was=M.playing;
  const r=box.getBoundingClientRect(),wide=shown,at=e=>(e.clientX-r.left)/r.width*wide,t0=at(e); // the scale at the start, as it can change on the way
  const grow=()=>{shown=Math.max(wide,total());draw();ruler()}; // makes room when something goes past the end
  const from=c&&{...c};let moved=false;
  document.activeElement?.blur();
  if(hit.id!=='head'&&M.sel!==(c?c.id:null)){M.sel=c?c.id:null;draw()}
  const off=hit.id==='head'?t0-line:0;
  const move=e=>{
    if(!M)return;
    const t=at(e);
    if(kind==='line'){if(!moved){moved=true;halt()}seek(t-off);return}
    if(!moved){if(Math.hypot(e.clientX-x0,e.clientY-y0)<4)return;moved=true;halt();remember();box.classList.add('moving');if(kind!=='move')ready(c)}
    if(kind==='move'){
      c.track=laneAt(e.clientY);
      let s=Math.max(0,from.start+t-t0);s+=snapTo([s,s+size1(c)],c.id,line);
      c.start=Math.min(fit(c.track,s,size1(c),c.id),3600-size1(c));
      grow();preview();
    }else{
      const at0=(kind==='in'?from.start:stop1(from))+t-t0;
      Object.assign(c,from);trimTo(c,kind,at0+snapTo([at0],c.id,line));
      grow();M.t=kind==='in'?c.start:Math.max(c.start,stop1(c)-1/fps);preview();tick();
    }
  };
  box.setPointerCapture(e.pointerId);
  if(kind==='line')move(e);
  box.onpointermove=move;
  box.onpointerup=box.onpointercancel=()=>{
    box.onpointermove=box.onpointerup=box.onpointercancel=null;box.classList.remove('moving');
    if(!M)return;
    if(kind!=='line'){if(moved)changed();else if(kind==='move'){halt();seek(t0)}}
    if(was&&(kind==='line'||!moved))playEdit();
    keep();
  };
  e.preventDefault();
}
// Clips dragged in from the list.
let carried=null;
function carry(bt,name){
  bt.draggable=true;
  bt.ondragstart=e=>{if(busy){e.preventDefault();return}carried=name;e.dataTransfer.setData('text/plain',name);e.dataTransfer.effectAllowed='copy';fact(name).catch(()=>{});$('tracks').classList.add('inviting')};
  bt.ondragend=()=>{carried=null;$('ghost').hidden=true;$('tracks').classList.remove('inviting')};
}
$('tracks').ondragover=e=>{
  if(!carried||!dur&&!M)return;
  e.preventDefault();e.dataTransfer.dropEffect='copy';
  const track=laneAt(e.clientY),row=track?$('lane'+track):M?$('lane0'):$('track'),g=$('ghost'); // light up the whole track
  g.hidden=false;for(const[k,x]of[['top',row.offsetTop],['left',row.offsetLeft],['width',row.offsetWidth],['height',row.offsetHeight]])g.style[k]=x+'px';
};
$('tracks').ondragleave=e=>{if(!$('tracks').contains(e.relatedTarget))$('ghost').hidden=true};
$('tracks').ondrop=e=>{
  if(!carried)return;
  e.preventDefault();$('ghost').hidden=true;
  add(carried,laneAt(e.clientY));
};

// ---------- drawing ----------
// Everything to do once the pieces have changed.
function changed(){
  dur=total();shown=dur||5; // the timeline ends where the last piece does
  M.t=lim(M.t,0,Math.max(0,dur-.001));
  const[w,h]=canvas();$('stack').style.setProperty('--w',w);$('stack').style.setProperty('--h',h);
  sizes();draw();ruler();films();pieceRow();room();preview();keep();
}
function drawEdit(){
  const have=new Map([...document.querySelectorAll('.piece')].map(e=>[+e.dataset.id,e]));
  const p=t=>t/shown*100+'%';
  for(const c of M.clips){
    let e=have.get(c.id);have.delete(c.id);
    if(!e){
      e=document.createElement('div');e.className='piece';e.dataset.id=c.id;e.tabIndex=0;e.setAttribute('role','button');
      e.innerHTML='<div class="film"><div class="reel"></div></div><i class="fade"></i><i class="fade late"></i><span></span><em class="num"></em><div class="grip in" data-end="in"></div><div class="grip out" data-end="out"></div>';
      e.onfocus=()=>{if(M&&M.sel!==c.id&&e.matches(':focus-visible')){M.sel=c.id;draw();pieceRow()}};
    }
    const row=$('lane'+c.track),len=size1(c),label=c.clip.replace(/\.mp4$/i,'');
    if(e.parentNode!==row)row.append(e);
    e.style.left=p(c.start);e.style.width=p(len);e.classList.toggle('sel',c.id===M.sel);
    e.style.setProperty('--see',.35+.65*c.opacity);
    const all=fullOf(c),reel=e.querySelector('.reel');reel.style.left=-c.in/len*100+'%';reel.style.width=all/len*100+'%';
    const[f1,f2]=e.querySelectorAll('.fade');f1.style.width=Math.min(1,c.fadeIn/len)*100+'%';f2.style.width=Math.min(1,c.fadeOut/len)*100+'%';
    e.querySelector('span').textContent=label+(c.opacity<1?' · '+Math.round(c.opacity*100)+'%':'');
    const em=e.querySelector('em');em.textContent=long(len);em.hidden=len/shown*$('tracks').clientWidth<44;
    e.setAttribute('aria-label',label+', '+short(c.start)+' to '+short(stop1(c)));e.setAttribute('aria-pressed',c.id===M.sel);
  }
  for(const e of have.values())e.remove();
  backs();
  const c=chosen();
  for(const[i,t]of[['tin',c?.start],['tout',c&&stop1(c)]]){$(i).disabled=!c;if(document.activeElement!==$(i))$(i).value=c?short(t):''}
  $('setin').disabled=$('setout').disabled=$('del').disabled=!c;
  if(pieceFor!==M.sel)pieceRow();
  tick();
}
// Pictures along each piece. They belong to moments of the clip, so they stay
// where they are while its ends are dragged, and the piece is a window onto them.
const fullOf=c=>Math.max(facts[c.clip]?.duration||0,c.out);
function films(){
  dropShots('film');const jobs=[];
  for(const c of M.clips){const e=document.querySelector(`.piece[data-id="${c.id}"] .reel`);if(e)tiles(e,c,c.in,c.out,jobs)}
  for(const c of M.clips){const e=document.querySelector(`.behind [data-id="${c.id}"]`);if(e)for(const[x,y]of[e.before,e.after])if(y-x>.02)tiles(e.firstChild,c,x,y,jobs)}
  shots.unshift(...jobs);nextShot();
}
function tiles(reel,c,from,to,jobs){
  const all=fullOf(c),ideal=$('lane0').clientHeight*1.42/$('tracks').clientWidth*shown,each=2**Math.ceil(Math.log2(ideal)); // doubling, so most are kept when the scale changes
  if(+reel.dataset.each!==each){reel.dataset.each=each;reel.replaceChildren()}
  const have=new Map([...reel.children].map(im=>[+im.dataset.i,im]));
  for(let i=Math.floor(from/each);i*each<to-.001;i++){
    let im=have.get(i);
    if(!im){
      im=new Image();im.alt='';im.draggable=false;im.dataset.i=i;
      im.style.left=i*each/all*100+'%';im.style.width=Math.min(each,all-i*each)/all*100+'%';reel.append(im);
    }
    if(!im.src)jobs.push({im,src:url('frame',{clip:c.clip,t:Math.max(0,Math.min((i+.5)*each,all-.2)).toFixed(2)}),group:'film'});
  }
}
// In the gaps on a track, the parts cut off the pieces either side show dimly.
// Where both would fill a gap, the one trimmed last is on top.
function backs(){
  for(const lane of[0,1,2]){
    const row=M.clips.filter(c=>c.track===lane).sort((x,y)=>x.start-y.start),box=$('lane'+lane);
    let all=box.querySelector('.behind');
    if(!all){all=document.createElement('div');all.className='behind';box.prepend(all)}
    const have=new Map([...all.children].map(e=>[+e.dataset.id,e]));
    row.forEach((c,i)=>{
      const from=i?stop1(row[i-1]):0,to=i+1<row.length?row[i+1].start:Math.max(shown,stop1(c)),w=to-from,full=fullOf(c);
      let e=have.get(c.id);have.delete(c.id);
      if(!e){e=document.createElement('div');e.dataset.id=c.id;e.innerHTML='<div class="reel"></div>';all.append(e)}
      e.style.left=from/shown*100+'%';e.style.width=w/shown*100+'%';e.style.zIndex=row.filter(x=>(x.cut||0)<(c.cut||0)).length;
      const s=e.firstChild.style;s.left=(c.start-c.in-from)/w*100+'%';s.width=full/w*100+'%';
      e.before=[Math.max(0,c.in-(c.start-from)),c.in];e.after=[c.out,Math.min(full,c.out+to-stop1(c))];
    });
    for(const e of have.values())e.remove();
  }
}
// Gets the pictures an end might uncover ready as it starts being dragged.
function ready(c){
  const reach=[Math.max(0,c.in-c.start),Math.min(fullOf(c),c.in-c.start+shown*1.35)],jobs=[];
  for(const reel of document.querySelectorAll(`[data-id="${c.id}"] .reel`))tiles(reel,c,...reach,jobs);
  shots.unshift(...jobs);nextShot();
}
// The chosen piece's opacity, fades and volume.
let pieceFor;
function pieceRow(){
  const c=chosen();pieceFor=M.sel;
  for(const i of['opacity','fadein','fadeout'])$(i).disabled=!c;
  $('opacity').value=c?c.opacity*100:100;$('opacityv').textContent=c?Math.round(c.opacity*100)+'%':'';
  for(const[i,k]of[['fadein','fadeIn'],['fadeout','fadeOut']])if(document.activeElement!==$(i))$(i).value=c?+c[k].toFixed(2):'';
  const f=c&&facts[c.clip];
  const list=f?f.tracks.map(t=>({track:t.track,name:t.name,gain:c.gains[t.track]??1})):[];
  const key=c?c.id+'|'+JSON.stringify(list):'';
  if($('sound').dataset.key===key)return;
  $('sound').dataset.key=key;
  volumes(list,x=>{const c=chosen();if(!c)return;remember('vol'+c.id+x.track);if(x.gain===1)delete c.gains[x.track];else c.gains[x.track]=x.gain;preview();keep()});
  room();
}
// Keeps the space for the volume sliders the same, whichever piece is chosen or
// none, so the rest of the window doesn't move. It's sized for the clip with the most.
let tall=56;
function room(){
  const row=$('sound');tall=Math.ceil(row.firstElementChild?.getBoundingClientRect().height||tall);
  const most=Math.max(1,...M.clips.map(c=>facts[c.clip]?.tracks.length||0)),fits=Math.max(1,Math.floor((row.clientWidth+16)/132)),rows=Math.ceil(most/fits);
  row.style.minHeight=rows*tall+(rows-1)*6+'px';
}
new ResizeObserver(()=>{if(M)room()}).observe($('tracks'));
$('opacity').oninput=e=>{const c=chosen();if(!c)return;remember('see'+c.id);c.opacity=e.target.value/100;$('opacityv').textContent=e.target.value+'%';draw();preview();keep()};
$('opacity').onpointerup=e=>e.target.blur();
for(const[i,k]of[['fadein','fadeIn'],['fadeout','fadeOut']]){
  $(i).oninput=e=>{const c=chosen(),x=+e.target.value;if(!c||!(x>=0))return;remember(k+c.id);c[k]=Math.min(x,size1(c));draw();preview();keep()};
  $(i).onkeydown=e=>{if(e.key==='Enter')e.target.blur()};$(i).onblur=()=>setTimeout(()=>M&&pieceRow());
}
$('split').onclick=split;$('del').onclick=e=>remove(e.shiftKey);$('undo').onclick=undo;

// ---------- playing ----------
// Each piece showing gets a video of its own, stacked in track order and kept in
// step with one clock. The next pieces are loaded ahead so cuts don't stutter.
let pool=[]; // {el, clip, id, want, extra:[separate sound tracks], split}
const showing=t=>M.clips.filter(c=>c.start<=t+1e-6&&stop1(c)>t+1e-6);
function level(c,t){
  const len=size1(c),x=t-c.start,f1=Math.min(c.fadeIn,len),f2=Math.min(c.fadeOut,len);
  return Math.max(0,Math.min(1,f1?x/f1:1))*Math.max(0,Math.min(1,f2?(len-x)/f2:1));
}
function drop(p){for(const x of p.extra){x.el.pause();x.el.removeAttribute('src');x.node.disconnect();x.amp.disconnect()}p.el.onseeked=p.el.onloadedmetadata=p.el.onerror=null;p.el.pause();p.el.removeAttribute('src');p.el.load();p.el.remove()}
// The player for a piece: its own, one carrying straight on from the piece
// before it, an idle one with the same clip, or a new one.
function player(c,busyIds){
  let p=pool.find(p=>p.id===c.id&&p.clip===c.clip);
  if(!p){
    const idle=pool.filter(p=>p.clip===c.clip&&!busyIds.has(p.id)),before=M.clips.find(x=>x.clip===c.clip&&near(stop1(x),c.start)&&near(x.out,c.in));
    p=idle.find(p=>p.id===before?.id)||idle[0];
    if(p)p.id=c.id;
  }
  if(!p){
    const el=document.createElement('video');el.playsInline=true;el.preload='auto';el.disablePictureInPicture=true;
    p={el,clip:c.clip,id:c.id,want:null,extra:[],split:false};pool.push(p);$('stack').append(el);
    el.onloadedmetadata=()=>{const w=p.want;if(w!==null){p.want=null;go(p,w)}};
    el.onseeked=()=>{const w=p.want;p.want=null;if(w!==null&&Math.abs(w-el.currentTime)>.001)go(p,w);if(M&&!M.playing)paint()};
    el.onloadeddata=()=>{if(M&&!M.playing)paint()};
    el.onerror=()=>{if(M&&el.src)say('“'+c.clip.replace(/\.mp4$/i,'')+'” can’t be played.',true)};
    el.src=url('video',{clip:c.clip});
  }
  return p;
}
function go(p,t){ // seeks wait their turn, so dragging stays smooth
  if(p.el.readyState<1||p.el.seeking){p.want=t;return}
  if(Math.abs(p.el.currentTime-t)>.0005)p.el.currentTime=t;
}
function cast(){ // the players needed now, and soon
  const now=showing(M.t),soon=M.clips.filter(c=>c.start>M.t&&c.start<M.t+3&&!now.some(x=>x.clip===c.clip&&near(stop1(x),c.start)&&near(x.out,c.in)));
  const ids=new Set([...now,...soon].map(c=>c.id)),on=now.map(c=>({c,p:player(c,ids)}));
  for(const c of soon){const p=player(c,ids);if(p.el.paused&&!p.el.seeking)go(p,c.in)}
  const spare=pool.filter(p=>!ids.has(p.id));
  for(const p of spare.slice(0,Math.max(0,pool.length-6))){drop(p);pool.splice(pool.indexOf(p),1)}
  return on;
}
const srcTime=c=>c.in+M.t-c.start;
// Shows the right videos at the right strength.
function paint(on=showing(M.t).map(c=>({c,p:pool.find(p=>p.id===c.id)})).filter(x=>x.p)){
  for(const p of pool)if(!on.some(x=>x.p===p)){if(!p.el.paused)p.el.pause();for(const x of p.extra)if(!x.el.paused)x.el.pause();p.el.style.visibility='hidden'}
  for(const{c,p}of on){
    const l=level(c,M.t);
    p.el.style.visibility='visible';p.el.style.opacity=c.opacity*l;p.el.style.zIndex=10*(3-c.track);
    loud(c,p,l);
  }
  if(M.bare&&(!on.length||on.every(x=>x.p.el.readyState>1&&!x.p.el.seeking))){M.bare=false;v.hidden=true;v.removeAttribute('src');v.load()} // the single clip stays up until this is ready
}
// Sound: the clip's own first track, or its separate ones if a volume was changed.
function loud(c,p,l){
  const f=facts[p.clip],split=!!f&&f.tracks.length>0&&(f.tracks.some(t=>(c.gains[t.track]??1)!==1)||(!f.mixed&&f.tracks.length>1));
  // Loaded ahead if another piece of this clip will need them.
  if(!p.extra.length&&f&&(split||M.clips.some(x=>x.clip===p.clip&&Object.keys(x.gains).length))){
    audio??=new AudioContext();
    p.extra=f.tracks.map(t=>{const el=new Audio(url('audio',{clip:p.clip,track:t.track}));el.preload='auto';const node=audio.createMediaElementSource(el),amp=audio.createGain();node.connect(amp).connect(audio.destination);return{track:t.track,el,node,amp}});
  }
  p.el.muted=split;p.el.volume=l;
  for(const x of p.extra){
    x.amp.gain.value=split?(c.gains[x.track]??1)*l:0;
    const run=split&&M.playing&&!p.el.paused&&!p.el.seeking;
    if(!run){if(!x.el.paused)x.el.pause();continue}
    const d=x.el.currentTime-p.el.currentTime,now=performance.now();
    if(x.el.paused){if(!x.el.seeking){if(Math.abs(d)>.03)x.el.currentTime=p.el.currentTime;x.el.play().catch(()=>{});x.next=now+250}}
    else if(Math.abs(d)>.07&&now>(x.next||0)){if(!x.el.seeking){x.el.currentTime=p.el.currentTime+.03;x.next=now+700}}
    else x.el.playbackRate=Math.abs(d)>.02?(d>0?.97:1.03):1;
  }
}
// A still of the edit at the white line.
function preview(){
  if(M.playing)return;
  const on=cast();
  for(const{c,p}of on){if(!p.el.paused)p.el.pause();p.el.playbackRate=1;go(p,srcTime(c))}
  paint(on);
}
function halt(){if(!M?.playing)return;M.playing=false;for(const p of pool){p.el.pause();for(const x of p.extra)x.el.pause()}$('play').textContent='Play';preview();keep()}
function playEdit(){
  if(!M.clips.length||M.playing)return;
  if(M.t>=dur-.05)M.t=0;
  preview();M.playing=true;M.last=null;M.stuck=0;$('play').textContent='Pause';
  if(audio?.state==='suspended')audio.resume();
  requestAnimationFrame(run);
}
function run(now){
  if(!M?.playing)return;
  const gap=M.last===null?0:Math.min(.25,(now-M.last)/1000);M.last=now;
  const on=cast(),over=({c,p})=>p.el.ended||srcTime(c)>p.el.duration-.05; // the sound can outlast the picture a little
  for(const{c,p}of on)if(p.el.paused&&!over({c,p})&&Math.abs(p.el.currentTime-srcTime(c))>.04)go(p,srcTime(c));
  const ready=on.every(x=>!x.p.el.seeking&&x.p.want===null&&(x.p.el.readyState>2||over(x)))||M.stuck>4;
  if(!ready){ // hold everything until the slow one has caught up
    M.stuck+=gap;for(const{p}of on)if(!p.el.paused&&!p.el.seeking)p.el.pause();
  }else{
    M.stuck=0;M.t+=gap;
    if(M.t>=dur-.001){M.t=Math.max(0,dur-.001);halt();tick();return}
    for(const{c,p}of on){
      const s=srcTime(c),el=p.el;
      if(over({c,p})||s>c.out+.05)continue;
      if(el.paused){el.playbackRate=1;el.play().catch(()=>{});p.since=now;continue}
      const d=el.currentTime-s;
      if(Math.abs(d)>.3&&now-p.since>600){go(p,s);p.since=now}
      else el.playbackRate=Math.abs(d)>.025?lim(1-d*.8,.85,1.15):1;
    }
  }
  paint(on);tick();requestAnimationFrame(run);
}
document.addEventListener('visibilitychange',()=>{if(document.hidden)halt()});
