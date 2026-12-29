'use strict';
const $ = id => document.getElementById(id);

// h('tag.class', {props}, ...children)
function h(sel, props, ...kids) {
  const [tag, ...cls] = sel.split('.');
  const e = document.createElement(tag);
  if (cls.length) e.className = cls.join(' ');
  for (const [k, v] of Object.entries(props || {})) {
    if (v == null) continue;
    if (k in e) e[k] = v; else e.setAttribute(k, v);
  }
  e.append(...kids.flat().filter(k => k != null && k !== false));
  return e;
}
function icon(name) {
  const NS = 'http://www.w3.org/2000/svg', s = document.createElementNS(NS, 'svg'), u = document.createElementNS(NS, 'use');
  u.setAttribute('href', '#i-' + name);
  s.append(u);
  return s;
}

let conf = {}, me = '', ws = null, ready = false;
let users = {}, chats = {}, online = new Set();
let cur = null;        // id of the open chat
let view = null;       // {chat, before, lastId, loading, live}: what is on screen
let outbox = [];       // unsent or unconfirmed: {cid, chat, text} or {cid, chat, file, meta, xhr, pct}
const drafts = {}, typing = {};
const touch = matchMedia('(pointer: coarse)').matches;

// ---- helpers ----
const pad = n => String(n).padStart(2, '0');
const clock = s => { s = Math.max(0, Math.round(s || 0)); return `${Math.floor(s / 60)}:${pad(s % 60)}`; };
// Date formatters are slow to create and midnights rarely change, so both are kept.
const timeFmt = new Intl.DateTimeFormat([], { hour: 'numeric', minute: '2-digit' });
// The compact look: terminal-like lines instead of bubbles, with or without icons.
const root = document.documentElement;
const mono = () => localStorage.mono === 'on', monoIcons = () => localStorage.icons === 'on';
const theme = () => ['light', 'dark'].includes(localStorage.theme) ? localStorage.theme : 'auto';
const barColors = [...document.querySelectorAll('meta[name=theme-color]')].map(e => [e, e.content]); // light, dark
function setLook() {
  const t = theme();
  for (const x of ['light', 'dark']) root.classList.toggle(x, t === x);
  for (const [e, own] of barColors) e.content = t === 'auto' ? own : barColors[t === 'dark' ? 1 : 0][1];
  root.classList.toggle('mono', mono());
  root.classList.toggle('plain', mono() && !monoIcons());
}
setLook();
const timeFmt24 = new Intl.DateTimeFormat('en-GB', { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' });
const hm = ts => (mono() ? timeFmt24 : timeFmt).format(ts);
const dayNames = new Map();
let dayNamesFor = '';
function day(ts) {
  const now = new Date().toDateString(), key = new Date(ts).toDateString();
  if (now !== dayNamesFor) { dayNames.clear(); dayNamesFor = now; }
  if (!dayNames.has(key)) dayNames.set(key, dayName(ts));
  return dayNames.get(key);
}
function dayName(ts) {
  const d = new Date(ts), t = new Date(), y = new Date();
  y.setDate(t.getDate() - 1);
  if (d.toDateString() === t.toDateString()) return 'Today';
  if (d.toDateString() === y.toDateString()) return 'Yesterday';
  return d.toLocaleDateString([], { day: 'numeric', month: 'short', year: d.getFullYear() === t.getFullYear() ? undefined : 'numeric' });
}
function bytes(n) {
  for (const u of ['B', 'KB', 'MB']) { if (n < 1000) return `${n < 10 && u !== 'B' ? n.toFixed(1) : Math.round(n)} ${u}`; n /= 1024; }
  return n.toFixed(1) + ' GB';
}
const newCid = () => Array.from(crypto.getRandomValues(new Uint8Array(12)), b => b.toString(16).padStart(2, '0')).join('');
let toastTimer;
function toast(msg) {
  $('toast').textContent = msg;
  $('toast').hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { $('toast').hidden = true; }, 4000);
}
async function api(path, data) {
  let r;
  try {
    r = await fetch(path, data ? { method: 'POST', body: JSON.stringify(data) } : undefined);
  } catch { throw Error('Can’t reach the server'); }
  const out = await r.json().catch(() => ({}));
  if (!r.ok) throw Object.assign(Error(out.error || 'Request failed'), { status: r.status });
  return out;
}
const attempt = f => async (...a) => { try { return await f(...a); } catch (e) { toast(e.message); } };

const name = id => users[id] || 'Someone';
const peer = c => c.members.find(m => m !== me);
const title = c => c.dm ? name(peer(c)) : c.name;
// How far one of my messages got. In a group, the slowest member decides.
function tickState(c, id) {
  const rest = c.members.filter(u => u !== me), all = m => rest.length > 0 && rest.every(u => (m?.[u] || 0) >= id);
  return all(c.reads) ? 'read' : all(c.gots) ? 'delivered' : 'sent';
}
function tick(state) {
  const e = h('span.tick', { role: 'img' });
  setTick(e, state);
  return e;
}
function setTick(e, state) {
  if (e.dataset.state === state) return;
  e.dataset.state = state;
  e.classList.toggle('read', state === 'read');
  e.title = { wait: 'Sending', sent: 'Sent', delivered: 'Delivered', read: 'Read' }[state];
  e.setAttribute('aria-label', e.title);
  e.replaceChildren(icon({ wait: 'wait', sent: 'tick' }[state] || 'ticks'));
}
function refreshTicks() {
  const c = chats[cur];
  if (c) for (const e of $('msgs').querySelectorAll('.mine .tick')) setTick(e, tickState(c, e.closest('.row').msg.id));
}

// Receipts are batched so a burst of messages costs one update, not one each.
const due = {};
let dueTimer;
function report(t, chat, seq) {
  (due[chat] ||= {})[t] = seq;
  dueTimer ||= setTimeout(() => {
    dueTimer = 0;
    for (const id in due) {
      const { got, read } = due[id];
      delete due[id];
      if (got > (read || 0)) wsSend({ t: 'got', chat: id, seq: got });
      if (read) wsSend({ t: 'read', chat: id, seq: read });
    }
  }, 150);
}
const unread = c => Math.max(0, c.seq - (c.read || 0));
// A person's picture: a mirrored 5x5 pattern and two colours, all from a hash of
// the name, so it is the same on every device and nothing has to be stored.
const faces = {};
function face(label) {
  const key = label.toLowerCase();
  if (faces[key]) return faces[key];
  let n = 2166136261; // FNV-1a, then mixed so that similar names look different
  for (const b of new TextEncoder().encode(key)) n = Math.imul(n ^ b, 16777619);
  const next = () => {
    n = (n + 0x9e3779b9) | 0;
    let x = Math.imul(n ^ (n >>> 16), 0x85ebca6b);
    x = Math.imul(x ^ (x >>> 13), 0xc2b2ae35);
    return (x ^ (x >>> 16)) >>> 0;
  };
  const hue = next() % 360, other = (hue + 90 + next() % 180) % 360;
  let d;
  for (let cells = 0; cells < 9 || cells > 17;) { // neither nearly empty nor nearly full
    const bits = next();
    d = '';
    cells = 0;
    for (let i = 0; i < 15; i++) {
      if (!(bits >>> i & 1)) continue;
      const x = i % 3, y = Math.floor(i / 3);
      for (const at of x < 2 ? [x, 4 - x] : [x]) { d += `M${at} ${y}h1v1h-1z`; cells++; }
    }
  }
  return faces[key] = { d, hue, back: `hsl(${hue} 45% 32%)`, fill: `hsl(${other} 75% 78%)` };
}
function drawFace(f) {
  const NS = 'http://www.w3.org/2000/svg', s = document.createElementNS(NS, 'svg'), p = document.createElementNS(NS, 'path');
  s.setAttribute('viewBox', '0 0 5 5');
  p.setAttribute('d', f.d);
  p.setAttribute('fill', f.fill);
  s.append(p);
  return s;
}
function avatar(label, id, group, on) {
  const e = h('span.avatar', { ariaHidden: 'true' });
  if (group) {
    let n = 0;
    for (const ch of id) n = (n * 31 + ch.charCodeAt(0)) % 360;
    e.textContent = label.split(' ').map(w => [...w][0]).slice(0, 2).join('').toUpperCase();
    e.style.background = `hsl(${n} 45% 40%)`;
  } else {
    const f = face(label);
    e.append(drawFace(f));
    e.style.background = f.back;
  }
  e.classList.toggle('group', !!group);
  e.classList.toggle('on', !!on);
  return e;
}
const chatAvatar = c => c.dm ? avatar(title(c), peer(c), false, online.has(peer(c))) : avatar(c.name, c.id, true);
const personAvatar = id => avatar(name(id), id, false, online.has(id));

// ---- people ----
// Clicking a person, wherever they are shown, opens the direct chat with them.
// Not inside a list of chats or search results, where a click opens that item.
function clickable(id, e, focusable = true) {
  if (id === me || !users[id]) return e;
  e.dataset.user = id;
  e.title = 'Chat with ' + name(id);
  if (focusable) { e.setAttribute('role', 'link'); e.tabIndex = 0; }
  return e;
}
const you = id => id === me ? 'You' : name(id);
// "You, Asha, Ben", each name clickable.
const nameLinks = ids => ids.flatMap((u, i) => [i ? ', ' : '', clickable(u, h('span', null, you(u)), false)]);
const openPerson = attempt(async id => {
  $('menu').close();
  openCreated((await api('/api/chat', { user: id })).id);
});
for (const t of ['click', 'keydown']) document.addEventListener(t, e => {
  const id = e.target.closest?.('[data-user]')?.dataset.user;
  if (!id || (t === 'keydown' && e.key !== 'Enter')) return;
  e.preventDefault();
  e.stopPropagation(); // some names are inside a button that does something else
  openPerson(id);
}, true);

// ---- mentions ----
// A mention is just "@name" in the text, so it needs nothing from the server.
let mentionKey = '', mentionRe = null;
function mentionPattern() {
  const names = Object.values(users), key = names.join('\n');
  if (key !== mentionKey) {
    mentionKey = key;
    // Longest first, so that "@mmp-phone" is not taken for "@mmp"; not inside an
    // address like a@mmp.com, nor as the start of some longer word.
    const any = names.sort((a, b) => b.length - a.length).map(n => n.replaceAll('.', '\\.')).join('|');
    mentionRe = any ? new RegExp(`(?<![\\p{L}\\p{M}\\p{N}_.\\-])@(${any})(?![.\\-]?[\\p{L}\\p{M}\\p{N}_])`, 'giu') : null;
  }
  return mentionRe;
}
// Marks the mentions in rendered text, leaving code and links alone.
function markMentions(root) {
  const re = mentionPattern(), texts = [];
  if (!re) return root;
  const walk = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
  while (walk.nextNode()) if (walk.currentNode.data.includes('@') && !walk.currentNode.parentNode.closest?.('code, a')) texts.push(walk.currentNode);
  for (const t of texts) {
    const out = [];
    let at = 0;
    for (const m of t.data.matchAll(re)) {
      const id = Object.keys(users).find(u => name(u).toLowerCase() === m[1].toLowerCase());
      const e = id === me ? h('span.mention.me', null, m[0]) : clickable(id, h('span.mention', null, m[0]));
      out.push(t.data.slice(at, m.index), e);
      at = m.index + m[0].length;
    }
    if (out.length) t.replaceWith(...out, t.data.slice(at));
  }
  return root;
}
const rich = text => text?.includes('@') ? markMentions(markdown(text)) : markdown(text || '');
const mentionsMe = m => m.from !== me && !m.sys && !m.del && !!m.text?.includes('@') && !!rich(m.text).querySelector('.mention.me');
const mentioned = c => !c.dm && (c.mention || 0) > (c.read || 0);
// After being away: looks for mentions among the unread messages of each group.
async function findMentions() {
  const all = chats;
  for (const c of Object.values(all)) {
    if (c.dm || !unread(c)) continue;
    try {
      const { msgs } = await api(`/api/history?chat=${c.id}`);
      if (chats !== all) return; // reconnected meanwhile, which starts this again
      const x = chats[c.id], m = msgs.findLast(m => m.id > (c.read || 0) && mentionsMe(m));
      if (x && m && m.id > (x.mention || 0)) { x.mention = m.id; renderSoon(); }
    } catch { /* the count still shows */ }
  }
}

const kinds = { png: 'image', jpg: 'image', jpeg: 'image', gif: 'image', webp: 'image', avif: 'image',
  mp3: 'audio', m4a: 'audio', ogg: 'audio', oga: 'audio', opus: 'audio', wav: 'audio', flac: 'audio', aac: 'audio', weba: 'audio',
  mp4: 'video', webm: 'video', mov: 'video', m4v: 'video' };
const kind = f => f.voice ? 'audio' : kinds[f.name.split('.').pop().toLowerCase()] || 'file';
const summaries = new WeakMap();
function summary(m) {
  if (!summaries.has(m)) summaries.set(m, summarize(m));
  return summaries.get(m);
}
function summarize(m) {
  if (m.del) return 'Message deleted';
  if (!m.file) return plainText(m.text || '');
  return m.file.voice ? '🎤 Voice message' : { image: '📷 ', audio: '🎵 ', video: '🎬 ', file: '📎 ' }[kind(m.file)] + m.file.name;
}

const wholeText = t => [...markdown(t).childNodes].map(n => n.textContent).join(' ').replace(/\s+/g, ' ').trim();

// ---- login ----
let signup = false;
function showLogin() {
  ready = false;
  $('app').hidden = true;
  $('login').hidden = false;
  $('sheet').close();
  setSignup(signup);
}
function setSignup(on) {
  signup = on;
  $('loginGo').textContent = on ? 'Create account' : 'Log in';
  $('loginSwap').textContent = on ? 'Have an account? Log in' : 'New here? Create an account';
  $('inviteRow').hidden = !(on && conf.invite);
  $('login').password.autocomplete = on ? 'new-password' : 'current-password';
  $('loginError').textContent = '';
}
$('loginSwap').onclick = () => setSignup(!signup);
$('login').onsubmit = async e => {
  e.preventDefault();
  const f = $('login');
  $('loginGo').disabled = true;
  $('loginError').textContent = '';
  try {
    await api('/api/login', { name: f.elements.name.value, password: f.password.value, invite: f.invite.value, signup });
    f.password.value = '';
    start();
  } catch (err) { $('loginError').textContent = err.message; }
  $('loginGo').disabled = false;
};

async function start() {
  try { conf = await api('/api/me'); } catch { return setTimeout(start, 2000); }
  if (!conf.id) return showLogin();
  if (me && me !== conf.id) return location.replace('/'); // someone else logged in: start clean
  $('login').hidden = true;
  $('app').hidden = false;
  connect();
}

// ---- live connection ----
let retry = 0, heard = 0, retryTimer;
function connect() {
  clearTimeout(retryTimer);
  if (ws) return;
  const s = ws = new WebSocket(location.origin.replace(/^http/, 'ws') + '/ws');
  heard = Date.now();
  s.onmessage = e => { heard = Date.now(); handle(JSON.parse(e.data)); };
  s.onclose = () => { if (ws === s) lost(); };
}
function lost() {
  ws = null;
  ready = false;
  $('offline').hidden = false;
  retryTimer = setTimeout(start, Math.min(500 * 2 ** retry++, 10000));
}
function wsSend(o) {
  if (!ready || !ws || ws.readyState !== 1) return false;
  ws.send(JSON.stringify(o));
  return true;
}
function checkAlive() {
  if (ws && Date.now() - heard > 60000) { const s = ws; s.onclose = null; s.close(); lost(); }
}
setInterval(checkAlive, 10000);
function wake() {
  if (document.hidden) return;
  checkAlive();
  if (!ws && !$('app').hidden) { retry = 0; clearTimeout(retryTimer); start(); }
  markRead();
}
document.addEventListener('visibilitychange', wake);
addEventListener('focus', wake);
addEventListener('online', wake);

function handle(d) {
  const c = chats[d.chat];
  switch (d.t) {
    case 'ping': return wsSend({ t: 'pong' });
    case 'init':
      ({ users, me } = d);
      chats = Object.fromEntries(d.chats.map(x => [x.id, x]));
      ready = true;
      retry = 0;
      $('offline').hidden = true;
      $('meBtn').replaceChildren(avatar(name(me), me));
      for (const o of outbox) if (!o.file) wsSend({ t: 'send', chat: o.chat, text: o.text, cid: o.cid });
      for (const x of d.chats) if (x.seq > (x.gots[me] || 0)) report('got', x.id, x.seq);
      route();
      refreshTicks();
      findMentions();
      if (view) loadLatest();
      break;
    case 'user': users[d.id] = d.name; break;
    case 'online': online = new Set(d.ids); break;
    case 'chat': {
      const x = chats[d.chat.id];
      chats[d.chat.id] = { ...d.chat, read: Math.max(x?.read || 0, d.chat.reads[me] || 0), mention: x?.mention };
      break;
    }
    case 'gone':
      delete chats[d.chat];
      if (cur === d.chat) location.hash = '';
      break;
    case 'read': if (c) c.read = Math.max(c.read || 0, d.seq); break;
    case 'marks': if (c) {
      c.gots[d.user] = d.got;
      c.reads[d.user] = d.read;
    } break;
    case 'typing': if (c) {
      (typing[d.chat] ||= {})[d.user] = Date.now();
      setTimeout(renderHead, 4100);
    } break;
    case 'del':
      if (c?.last?.id === d.id) c.last = { id: d.id, from: c.last.from, ts: c.last.ts, del: true };
      if (view && view.chat === d.chat) view.loading ? view.live.push(d) : apply(d);
      break;
    case 'react':
      if (view && view.chat === d.chat) view.loading ? view.live.push(d) : apply(d);
      if (c && d.emoji && d.author === me && d.user !== me) alertUser(c, `${name(d.user)} reacted ${d.emoji}`);
      return;
    case 'error': return toast(d.error);
    case 'ack': return settle(d.cid);
    case 'reject':
      for (const o of outbox) if (o.cid === d.cid) o.error = d.error;
      return renderPending();
    case 'msg':
      if (!c) return;
      c.last = d.m;
      c.seq = d.m.id;
      if (d.m.from === me && !d.m.sys) c.read = d.m.id;
      if (!d.m.sys) c.gots[d.m.from] = c.reads[d.m.from] = d.m.id;
      if (d.m.from !== me) report('got', c.id, d.m.id);
      if (mentionsMe(d.m)) c.mention = d.m.id;
      if (typing[d.chat]) delete typing[d.chat][d.m.from];
      if (view && view.chat === d.chat) view.loading ? view.live.push(d) : apply(d);
      settle(d.m.cid);
      if (d.m.from !== me) {
        notify(c, d.m);
        if (!d.m.sys) beep();
      }
      markRead();
      break;
  }
  renderSoon();
}

// Redraws once for a burst of events. A timer, unlike an animation frame, also
// runs in a hidden tab, where the unread count in the title matters most.
let renderTimer = 0;
function renderSoon() {
  renderTimer ||= setTimeout(() => {
    renderTimer = 0;
    renderList();
    renderHead();
    refreshTicks();
  }, 16);
}

// ---- chat list ----
function renderList() {
  const list = Object.values(chats).filter(c => c.last || c.id === cur || !c.dm)
    .sort((a, b) => (b.last?.ts || 0) - (a.last?.ts || 0));
  const focused = document.activeElement?.dataset?.chat;
  $('chats').replaceChildren(...list.map(c => {
    const n = unread(c), m = c.last;
    const when = m && (day(m.ts) === 'Today' ? hm(m.ts) : day(m.ts));
    const from = m && (m.sys || !c.dm || m.from === me) ? (m.from === me ? 'You' : name(m.from)) + (m.sys ? ' ' : ': ') : '';
    const e = h('button.item', { onclick: () => { location.hash = c.id; } }, chatAvatar(c),
      h('span.two', null, h('b', null, title(c)), h('small', null, m && m.from === me && !m.sys && tick(tickState(c, m.id)), m ? from + summary(m) : 'No messages yet')),
      h('span.meta', null, when, n > 0 && h('span.badges', null,
        mentioned(c) && h('span.badge.at', { ariaLabel: 'You were mentioned' }, '@'), h('span.badge', { ariaLabel: n + ' unread' }, n > 99 ? '99+' : n))));
    e.dataset.chat = c.id;
    e.classList.toggle('unread', n > 0);
    e.setAttribute('aria-current', c.id === cur);
    return e;
  }));
  if (!list.length) $('chats').append(h('p.hint', null, 'No chats yet. Tap + to start one.'));
  if (focused) $('chats').querySelector(`[data-chat="${focused}"]`)?.focus();
  const total = list.reduce((s, c) => s + unread(c), 0);
  document.title = (total ? `(${total}) ` : '') + 'Chat';
}

// ---- open chat ----
function route() {
  if (!ready) return;
  const id = location.hash.slice(1), c = chats[id];
  if (cur && cur !== id) drafts[cur] = $('input').value;
  $('app').classList.toggle('open', !!c);
  $('room').hidden = !c;
  $('empty').hidden = !!c;
  if (!c) { cur = view = null; stopRecording(false); renderList(); return; }
  if (cur === id) return;
  stopRecording(false);
  cur = id;
  $('emoji').hidden = true;
  $('input').value = drafts[id] || '';
  closePicks();
  sizeInput();
  $('msgs').replaceChildren();
  $('msgs').className = c.dm ? 'dm' : '';
  $('jump').hidden = true;
  if (jump?.chat === id) openAt(id, jump.id); else openLatest(id);
  jump = null;
  renderPending();
  renderList();
  renderHead();
  if (!touch) $('input').focus();
}
addEventListener('hashchange', route);
$('backBtn').onclick = () => { location.hash = ''; };

function renderHead() {
  const c = chats[cur];
  if (!c) return;
  $('roomName').textContent = title(c);
  $('roomAvatar').replaceChildren(chatAvatar(c));
  const who = Object.entries(typing[cur] || {}).filter(([, t]) => Date.now() - t < 4000).map(([u]) => u);
  const sub = h('small', null, who.length ? (c.dm ? 'typing…' : [...nameLinks(who), ' typing…'])
    : c.dm ? (online.has(peer(c)) ? 'Online' : 'Offline')
    : nameLinks(c.members));
  // Replacing the names during a click would lose the click.
  if (sub.innerHTML !== $('roomSub').innerHTML) $('roomSub').replaceChildren(...sub.childNodes);
}

const scroller = $('scroll');
let stick = true; // keep the view pinned to the newest message
const toBottom = () => {
  if (view?.detached) return openLatest(view.chat);
  scroller.scrollTop = scroller.scrollHeight; stick = true; $('jump').hidden = true; $('jump').classList.remove('new');
};
scroller.addEventListener('scroll', () => {
  stick = scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 60 && !view?.detached;
  $('jump').hidden = stick;
  if (stick) { $('jump').classList.remove('new'); markRead(); }
  if (scroller.scrollTop < 400) loadOlder();
  if (view?.detached && scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 400) loadNewer();
}, { passive: true });
new ResizeObserver(() => { if (stick) toBottom(); }).observe(scroller);
new ResizeObserver(() => { if (stick) toBottom(); }).observe($('msgs'));
$('jump').onclick = () => toBottom();

async function fetchPage(chat, before, id) {
  const p = await api(`/api/history?chat=${chat}&before=${before || ''}&id=${id || ''}`);
  return withExtras(p);
}
// The page that follows message id.
const fetchAfter = async (chat, id) => withExtras(await api(`/api/history?chat=${chat}&after=${id}`));
function withExtras(p) {
  const gone = new Set(p.gone);
  for (const m of p.msgs) {
    if (p.reacts[m.id]) m.reacts = p.reacts[m.id];
    if (gone.has(m.id)) m.gone = true; // the attachment has expired
  }
  return p;
}
let jump = null; // {chat, id}: where to land when that chat opens
function resetView(chat) {
  $('msgs').replaceChildren();
  $('jump').hidden = true;
  $('jump').classList.remove('new');
  // detached: showing an older part of the chat, with newer messages not loaded
  return view = { chat, before: 0, lastId: 0, loading: false, live: [], detached: false };
}
function openLatest(chat) {
  resetView(chat);
  stick = true;
  loadLatest();
}
async function openAt(chat, id) {
  const v = resetView(chat);
  stick = false;
  v.loading = v.detached = true;
  try {
    const { msgs } = await fetchAfter(chat, Math.max(0, id - 25));
    if (view !== v) return;
    msgs.forEach(addRow);
    v.before = msgs[0]?.id > 1 ? 1 : 0;
    v.detached = v.lastId < chats[chat].seq;
    $('jump').hidden = !v.detached;
    const r = rowOf(id);
    if (r) {
      r.scrollIntoView({ block: 'center' });
      r.classList.add('found');
      setTimeout(() => r.classList.remove('found'), 2500);
    }
  } catch (e) {
    if (view === v) toast(e.message);
  } finally {
    v.loading = false;
    if (view === v) v.live.splice(0).forEach(apply);
  }
}
async function loadNewer() {
  const v = view;
  if (!v || v.loading || !v.detached) return;
  v.loading = true;
  try {
    const { msgs } = await fetchAfter(v.chat, v.lastId);
    if (view !== v) return;
    msgs.forEach(addRow);
    v.detached = v.lastId < chats[v.chat].seq;
  } catch { /* scrolling again retries */ } finally {
    v.loading = false;
    if (view === v) v.live.splice(0).forEach(apply);
  }
}
// Catches up on deletions and reactions missed while disconnected.
async function refreshDetached() {
  const v = view;
  try {
    for (let id = $('msgs').firstChild?.msg.id - 1; id < v.lastId;) {
      const { msgs } = await fetchAfter(v.chat, id);
      if (view !== v || !msgs.length) return;
      msgs.forEach(refreshRow);
      id = msgs.at(-1).id;
    }
  } catch { /* the next reconnect tries again */ }
}

async function loadLatest() {
  const v = view;
  if (v.detached) return refreshDetached();
  if (v.loading) { v.again = true; return; }
  v.loading = true;
  try {
    const { msgs, before } = await fetchPage(v.chat);
    if (view !== v) return;
    const fresh = msgs.filter(m => m.id > v.lastId);
    if (v.lastId && fresh.length && fresh[0].id !== v.lastId + 1) { // missed more than a page
      $('msgs').replaceChildren();
      v.lastId = 0;
    }
    if (!v.lastId) v.before = before;
    // After a reconnect, rows already on screen may have missed deletions and reactions.
    const oldest = $('msgs').firstChild?.msg.id;
    for (let p = { msgs, before }; oldest && p.msgs.length;) {
      p.msgs.forEach(refreshRow);
      if (p.msgs[0].id <= oldest || !p.before) break;
      p = await fetchPage(v.chat, p.before);
      if (view !== v) return;
    }
    const wasStuck = stick || !v.lastId;
    fresh.forEach(addRow);
    if (wasStuck) toBottom();
    for (const m of msgs) settle(m.cid);
  } catch (e) {
    if (view === v && e.status) toast(e.message); // network errors resolve on reconnect
  } finally {
    v.loading = false;
    if (view === v) {
      v.live.splice(0).forEach(apply);
      if (v.again) { v.again = false; loadLatest(); }
      markRead();
    }
  }
}
async function loadOlder() {
  const v = view;
  if (!v || v.loading || !v.before) return;
  v.loading = true;
  try {
    const first = $('msgs').firstChild;
    const { msgs, before } = await fetchPage(v.chat, v.before, first?.msg.id);
    if (view !== v || first !== $('msgs').firstChild) return;
    v.before = before;
    const fromEnd = scroller.scrollHeight - scroller.scrollTop;
    const rows = msgs.map(row);
    $('msgs').prepend(...rows);
    rows.forEach((r, i) => decorate(r, rows[i - 1]));
    if (first) decorate(first, rows.at(-1));
    scroller.scrollTop = scroller.scrollHeight - fromEnd;
  } catch { /* scrolling again retries */ } finally {
    v.loading = false;
    if (view === v) v.live.splice(0).forEach(apply);
  }
}
function addRow(m) {
  const r = row(m);
  decorate(r, $('msgs').lastChild);
  $('msgs').append(r);
  view.lastId = m.id;
}
// Applies a live event to the open chat.
function apply(d) {
  if (d.t === 'msg') return appendLive(d.m);
  const m = rowOf(d.id)?.msg;
  if (!m) return;
  if (d.t === 'del') refreshRow({ id: m.id, from: m.from, ts: m.ts, del: true });
  else {
    const reacts = { ...m.reacts, [d.user]: d.emoji };
    if (!d.emoji) delete reacts[d.user];
    refreshRow({ ...m, reacts });
  }
}
// Ids are consecutive, so a row's place follows from its id.
function rowOf(id) {
  const rows = $('msgs').children, r = rows[id - rows[0]?.msg.id];
  return r?.msg.id === id ? r : [...rows].find(x => x.msg.id === id);
}
// Brings a row up to date, touching only what changed so playing audio survives.
function refreshRow(m) {
  const r = rowOf(m.id);
  if (!r) return;
  if (!!m.del !== !!r.msg.del) {
    if (playing && r.contains(playing.box)) playing.pause();
    const n = row(m);
    r.replaceWith(n);
    decorate(n, n.previousSibling);
  } else if (JSON.stringify(m.reacts || {}) !== JSON.stringify(r.msg.reacts || {})) {
    r.msg = m;
    r.querySelector('.reacts')?.remove();
    r.append(...chips(m));
  }
}
function appendLive(m) {
  if (m.id <= view.lastId) return;
  if (view.detached) return m.from === me ? toBottom() : $('jump').classList.add('new');
  if (m.id !== view.lastId + 1) return loadLatest();
  const pin = stick || m.from === me;
  addRow(m);
  if (!pin) return $('jump').classList.add('new');
  if (stick) trimRows(); else toBottom(); // when already at the bottom, the resize observer follows
}
// A chat left open for days must not grow without end. Scrolling up reloads what was dropped.
function trimRows() {
  const rows = $('msgs').children;
  if (rows.length < 400) return;
  while (rows.length > 200) rows[0].remove();
  decorate(rows[0], null);
  view.before ||= 1;
}
function markRead() {
  const c = chats[cur];
  if (!c || !stick || document.hidden || !document.hasFocus() || !view || view.loading) return;
  if (unread(c)) { c.read = c.seq; report('read', c.id, c.seq); renderList(); }
}

// Day headings and sender grouping depend only on the row before.
function decorate(r, prev) {
  const a = r.msg, b = prev && prev.msg, d = day(a.ts);
  if (b && day(b.ts) === d) delete r.dataset.day; else r.dataset.day = d;
  r.classList.toggle('cont', !!b && !r.dataset.day && b.from === a.from && !b.sys && !a.sys && a.ts - b.ts < 300000);
}
function who(id) {
  const e = h('div.who', null, mono() && monoIcons() && avatar(name(id), id), name(id));
  e.style.setProperty('--hue', face(name(id)).hue);
  return clickable(id, e, false);
}
function sysText(m) {
  const by = nameLinks([m.from]), added = m.text.match(/^added (.+)$/);
  if (!added) return [...by, ' ' + m.text];
  const ids = added[1].split(', ').map(n => Object.keys(users).find(u => name(u) === n));
  return ids.every(Boolean) ? [...by, ' added ', ...nameLinks(ids)] : [...by, ' ' + m.text];
}
function row(m) {
  let r;
  if (m.sys) r = h('div.row.sys', null, ...sysText(m));
  else r = h(m.from === me ? 'div.row.mine' : 'div.row', null, who(m.from),
    h('div.line', null, bubble(m), !m.del && h('button.icon.more', { ariaLabel: 'Message options', onclick: e => openMenu(r, e.currentTarget) }, icon('more'))), chips(m));
  r.msg = m;
  return r;
}
function react(m, emoji) {
  $('menu').close();
  sheet.close();
  if (!wsSend({ t: 'react', chat: cur, seq: m.id, text: m.reacts?.[me] === emoji ? '' : emoji })) toast('You’re offline');
}
function reactors(m) {
  const by = {};
  for (const [u, e] of Object.entries(m.reacts || {})) (by[e] ||= []).push(u);
  return Object.entries(by).sort((a, b) => b[1].length - a[1].length);
}
const people = ids => ids.map(you).join(', ');
function chips(m) {
  const by = m.del ? [] : reactors(m);
  return by.length ? [h('div.reacts', null, by.map(([e, us]) => h(us.includes(me) ? 'button.me' : 'button',
    { title: people(us), ariaLabel: `${e} ${people(us)}`, onclick: () => react(m, e) }, us.length > 1 ? `${e} ${us.length}` : e)))] : [];
}
function openMenu(r, anchor) {
  const m = r.msg, menu = $('menu');
  if (m.del || m.sys) return;
  const mark = e => m.reacts?.[me] === e ? 'button.me' : 'button';
  const act = (label, f, cls = '') => h('button.act' + cls, { onclick: () => { menu.close(); f(); } }, label);
  showMenu(anchor,
    h('div.quick', null, ['👍', '❤️', '😂', '😮', '😢', '🙏'].map(e => h(mark(e), { ariaLabel: 'React ' + e, onclick: () => react(m, e) }, e)),
      h('button', { ariaLabel: 'More emoji', onclick: () => { menu.close(); reactAny(m); } }, icon('plus'))),
    ...reactors(m).map(([e, us]) => h('p', null, e + ' ', ...nameLinks(us))),
    m.text ? act('Copy text', () => navigator.clipboard.writeText(m.text).then(() => toast('Copied'), () => toast('Couldn’t copy'))) : '',
    m.from === me ? act('Delete for everyone', () => {
      if (confirm('Delete this message for everyone?') && !wsSend({ t: 'del', chat: view.chat, seq: m.id })) toast('You’re offline');
    }, '.danger') : '');
}
function showMenu(anchor, ...kids) {
  const menu = $('menu');
  menu.replaceChildren(...kids);
  menu.style.left = menu.style.top = '';
  menu.showModal();
  menu.focus(); // otherwise the first emoji looks preselected
  if (innerWidth >= 720) {
    const a = anchor.getBoundingClientRect(), b = menu.getBoundingClientRect();
    menu.style.left = Math.max(8, Math.min(a.left, innerWidth - b.width - 8)) + 'px';
    menu.style.top = Math.max(8, a.bottom + b.height + 8 > innerHeight ? a.top - b.height : a.bottom) + 'px';
  }
}
$('menu').onclick = e => { if (e.target === $('menu')) $('menu').close(); };
function reactAny(m) {
  const list = h('div'), find = h('input', { type: 'search', placeholder: 'Search emoji', ariaLabel: 'Search emoji' });
  const draw = () => fillEmoji(list, find.value, e => react(m, e));
  find.oninput = draw;
  draw();
  openSheet('React', find, list);
}

// Touch: press and hold a message for its menu.
let hold = 0, held = false, holdAt;
const dropHold = () => { clearTimeout(hold); hold = 0; };
$('msgs').addEventListener('pointerdown', e => {
  dropHold();
  held = false;
  const b = e.target.closest('.bubble');
  if (e.pointerType !== 'touch' || !b || e.target.closest('input')) return;
  holdAt = [e.clientX, e.clientY];
  hold = setTimeout(() => { hold = 0; held = true; navigator.vibrate?.(10); openMenu(b.closest('.row'), b); }, 450);
});
$('msgs').addEventListener('pointermove', e => { if (hold && Math.hypot(e.clientX - holdAt[0], e.clientY - holdAt[1]) > 10) dropHold(); });
for (const t of ['pointerup', 'pointercancel']) addEventListener(t, dropHold);
$('msgs').addEventListener('contextmenu', e => { if (hold || held) e.preventDefault(); });
// Lifting the finger after a hold must not also open the link, or press the menu that just appeared.
addEventListener('click', e => { if (held) { held = false; e.preventDefault(); e.stopPropagation(); } }, true);
addEventListener('mousedown', e => { if (held) e.preventDefault(); }, true); // nor focus it
addEventListener('pointerdown', () => { held = false; }, true);

function bubble(m) {
  if (m.del) return h('div.bubble.gone', null, m.from === me ? 'You deleted this message' : 'Message deleted', h('time', null, hm(m.ts)));
  const time = h('time', { title: new Date(m.ts).toLocaleString() }, hm(m.ts), m.from === me && tick(tickState(chats[view.chat], m.id)));
  if (m.file) {
    if (m.gone) return h('div.bubble', null, h('div.file.lost', null, icon('file'), h('span.two', null, h('b', null, m.file.voice ? 'Voice message' : m.file.name),
      h('small', null, conf.keepDays ? `Deleted after ${conf.keepDays} days` : 'No longer available'))), time);
    const f = m.file, url = `/f/${view.chat}/${f.id}/${encodeURIComponent(f.name)}`, k = kind(f);
    if (k === 'image') {
      const img = h('img', { src: url, alt: f.name, loading: 'lazy' });
      if (f.w) { img.width = f.w; img.height = f.h; img.style.aspectRatio = `${f.w}/${f.h}`; }
      const b = h('button', { ariaLabel: 'Open ' + f.name, onclick: () => openImage(url, f.name) }, img);
      return h('div.bubble.media', null, b, time);
    }
    if (k === 'video') {
      const v = h('video', { src: url + '#t=0.1', controls: true, preload: 'metadata', playsInline: true });
      if (f.w) v.style.aspectRatio = `${f.w}/${f.h}`;
      return h('div.bubble.media.video', null, v, time, h('a.file', { href: url + '?dl' }, h('small', null, f.name)));
    }
    if (k === 'audio') return h('div.bubble', null, !f.voice && h('div.audioname', null, h('a.file', { href: url + '?dl' }, f.name)), player(url, f.dur), time);
    return h('div.bubble', null, h('a.file', { href: url }, icon('file'), h('span.two', null, h('b', null, f.name), h('small', null, bytes(f.size)))), time);
  }
  const jumbo = onlyEmoji.test(m.text.replace(/:([a-z0-9_+-]+):/g, (s, n) => SHORTCODES.get(n) || s).trim());
  const b = h('div.bubble', null, h('div.text', null, rich(m.text)), time);
  if (jumbo) b.classList.add('jumbo');
  return b;
}
function openImage(url, alt) {
  const v = $('viewer');
  v.replaceChildren(h('img', { src: url, alt }),
    h('div', null, h('a.icon', { href: url + '?dl', ariaLabel: 'Download' }, icon('down')), h('button.icon', { ariaLabel: 'Close' }, icon('close'))));
  v.onclick = e => { if (!e.target.closest('a')) v.close(); };
  v.showModal();
}

let playing = null;
function player(url, dur) {
  // Recordings often lack a length in the file, so the sender's measurement is the fallback.
  const a = new Audio();
  a.preload = 'none';
  const total = () => isFinite(a.duration) && a.duration > 0 ? a.duration : dur || 0;
  const btn = h('button', { ariaLabel: 'Play' }, icon('play'));
  const bar = h('input', { type: 'range', min: 0, max: 1000, value: 0, ariaLabel: 'Position' });
  const t = h('small', null, total() ? clock(total()) : '');
  const show = () => {
    const on = !a.paused && !a.ended;
    btn.replaceChildren(icon(on ? 'pause' : 'play'));
    btn.setAttribute('aria-label', on ? 'Pause' : 'Play');
    if (total()) bar.value = a.currentTime / total() * 1000;
    t.textContent = clock(a.currentTime && !a.ended ? a.currentTime : total());
  };
  btn.onclick = () => {
    if (!a.src) a.src = url;
    if (!a.paused) return a.pause();
    if (playing && playing !== a) playing.pause();
    playing = a;
    a.play().catch(e => { if (e.name !== 'AbortError') toast('This browser can’t play that audio'); });
  };
  bar.oninput = () => { if (a.src && total()) a.currentTime = bar.value / 1000 * total(); };
  a.onplay = a.onpause = a.ontimeupdate = a.ondurationchange = show;
  a.onended = () => { show(); bar.value = 0; };
  return a.box = h('div.audio', null, btn, bar, t);
}

// ---- sending ----
const input = $('input');
function sizeInput() {
  input.style.height = 'auto';
  input.style.height = input.scrollHeight + 'px';
  const has = !!input.value.trim();
  $('sendBtn').hidden = !has;
  $('micBtn').hidden = has;
  $('camBtn').hidden = has;
}
// Suggests members while an @name is being typed.
let picks = [], picked = 0, pickAt = 0;
function suggest() {
  const c = chats[cur], at = input.selectionStart;
  const m = c && at === input.selectionEnd && input.value.slice(0, at).match(/(?<![\p{L}\p{M}\p{N}_.\-])@([\p{L}\p{M}\p{N} _.\-]{0,24})$/u);
  const typedName = m ? m[1].toLowerCase() : '', low = u => name(u).toLowerCase();
  picks = !m ? [] : c.members.filter(u => u !== me && (low(u).startsWith(typedName) || (typedName && low(u).split(/[ _.\-]/).some(w => w.startsWith(typedName)))))
    .sort((a, b) => low(b).startsWith(typedName) - low(a).startsWith(typedName) || name(a).localeCompare(name(b)));
  picked = 0;
  pickAt = m ? m.index : 0;
  drawPicks();
}
function drawPicks() {
  const box = $('mentions');
  box.hidden = !picks.length;
  box.replaceChildren(...picks.map((u, i) => {
    const e = h('div.item', { id: 'pick' + i, role: 'option', ariaSelected: String(i === picked), onclick: () => pick(i) }, personAvatar(u), h('b', null, name(u)));
    return e;
  }));
  box.children[picked]?.scrollIntoView({ block: 'nearest' });
  if (picks.length) input.setAttribute('aria-activedescendant', 'pick' + picked); else input.removeAttribute('aria-activedescendant');
}
function closePicks() { if (picks.length) { picks = []; drawPicks(); } }
function pick(i) {
  const end = input.selectionStart, spaced = /^\s/.test(input.value.slice(end));
  input.setRangeText('@' + name(picks[i]) + (spaced ? '' : ' '), pickAt, end, 'end');
  closePicks();
  sizeInput();
  input.focus();
}
// Returns true if the key was for the list.
function pickKey(e) {
  if (!picks.length || e.isComposing || e.ctrlKey || e.metaKey || e.altKey) return false;
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
    picked = (picked + (e.key === 'ArrowDown' ? 1 : picks.length - 1)) % picks.length;
    drawPicks();
  } else if (e.key === 'Escape') closePicks();
  else if ((e.key === 'Enter' && !e.shiftKey) || (e.key === 'Tab' && !e.shiftKey)) {
    // The whole name is there already: Enter means send.
    if (e.key === 'Enter' && input.value.slice(pickAt + 1, input.selectionStart).toLowerCase() === name(picks[picked]).toLowerCase()) { closePicks(); return false; }
    pick(picked);
  } else return false;
  e.preventDefault();
  return true;
}
$('mentions').onmousedown = e => e.preventDefault(); // keeps the phone keyboard open
input.onblur = closePicks;
input.onclick = suggest;
input.onkeyup = e => { if (['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(e.key)) suggest(); };

let typed = 0;
input.oninput = () => {
  const at = input.selectionStart, m = input.value.slice(0, at).match(/:([a-z0-9_+-]{2,20}):$/);
  if (m && SHORTCODES.has(m[1])) input.setRangeText(SHORTCODES.get(m[1]), at - m[0].length, at, 'end');
  sizeInput();
  suggest();
  if (input.value && Date.now() - typed > 2500) { typed = Date.now(); wsSend({ t: 'typing', chat: cur }); }
};
input.onkeydown = e => {
  if (pickKey(e)) return;
  if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && !touch) { e.preventDefault(); sendText(); }
};
function sendText() {
  const text = input.value;
  if (!text.trim() || !cur) return;
  const o = { cid: newCid(), chat: cur, text };
  outbox.push(o);
  input.value = '';
  typed = 0;
  sizeInput();
  closePicks();
  wsSend({ t: 'send', chat: o.chat, text, cid: o.cid });
  renderPending();
  toBottom();
  askNotify();
}
$('sendBtn').onclick = () => { sendText(); input.focus(); };
$('sendBtn').onmousedown = e => e.preventDefault(); // keeps the phone keyboard open

function settle(cid) {
  const n = outbox.length;
  if (cid) outbox = outbox.filter(o => o.cid !== cid);
  if (outbox.length !== n) renderPending();
}
function renderPending() {
  $('pending').replaceChildren(...outbox.filter(o => o.chat === cur).map(o => {
    const b = h('div.bubble');
    if (o.file) {
      o.bar = h('progress', { max: 1, value: o.pct || 0 });
      b.append(o.meta.voice ? 'Voice message' : o.file.name, o.error ? '' : o.bar);
    } else b.append(h('div.text', null, rich(o.text)));
    if (!o.error) b.append(h('time', null, tick('wait')));
    const drop = () => { o.xhr?.abort(); settle(o.cid); };
    const again = () => {
      o.error = null;
      if (o.file) upload(o); else wsSend({ t: 'send', chat: o.chat, text: o.text, cid: o.cid });
      renderPending();
    };
    const acts = o.error ? h('div.acts', null, h('span.danger', { style: '' }, o.error), h('button', { onclick: again }, 'Retry'), h('button', { onclick: drop }, 'Discard'))
      : o.file && h('div.acts', null, h('button', { onclick: drop }, 'Cancel'));
    return h('div.row.mine' + (o.error ? '.failed' : ''), null, b, acts);
  }));
  if (stick) toBottom();
}

async function sendFiles(files, chat = cur, known = {}) {
  if (!chat) return;
  askNotify();
  for (const file of files) {
    if (file.size > conf.maxUpload) { toast(`${file.name} is over the ${bytes(conf.maxUpload)} limit`); continue; }
    const meta = { ...known };
    if (!meta.w && kind(file) === 'image') {
      try { const b = await createImageBitmap(file); meta.w = b.width; meta.h = b.height; b.close(); } catch { /* shown without a reserved size */ }
    }
    queueUpload(chat, file, meta);
  }
}
function queueUpload(chat, file, meta) {
  const o = { cid: newCid(), chat, file, meta };
  outbox.push(o);
  upload(o);
  renderPending();
  toBottom();
}
function upload(o) {
  const x = o.xhr = new XMLHttpRequest();
  x.open('POST', '/api/upload?' + new URLSearchParams({ chat: o.chat, name: o.file.name, cid: o.cid, ...o.meta }));
  x.upload.onprogress = e => { o.pct = e.loaded / e.total; if (o.bar) o.bar.value = o.pct; };
  const fail = msg => { o.error = msg; renderPending(); };
  x.onerror = () => fail('Upload failed');
  x.onload = () => {
    if (x.status === 200) return settle(o.cid);
    let msg = 'Upload failed';
    try { msg = JSON.parse(x.responseText).error || msg; } catch { /* keep default */ }
    fail(msg);
  };
  x.send(o.file);
}
$('attachBtn').onclick = () => $('files').click();
$('files').onchange = () => { sendFiles([...$('files').files]); $('files').value = ''; };
input.onpaste = e => {
  const f = [...e.clipboardData.files];
  if (f.length && !e.clipboardData.getData('text/plain')) { e.preventDefault(); sendFiles(f); }
};
const isFiles = e => e.dataTransfer?.types.includes('Files');
addEventListener('dragover', e => { if (isFiles(e)) { e.preventDefault(); if (cur) $('drop').hidden = false; } });
addEventListener('dragleave', e => { if (!e.relatedTarget) $('drop').hidden = true; });
addEventListener('drop', e => { if (isFiles(e)) { e.preventDefault(); $('drop').hidden = true; sendFiles([...e.dataTransfer.files]); } });
addEventListener('beforeunload', e => { if (outbox.length) e.preventDefault(); });

// ---- emoji ----
const recentEmoji = () => { try { return JSON.parse(localStorage.recentEmoji) || []; } catch { return []; } };
function fillEmoji(el, query, pick) {
  const q = query.trim().toLowerCase().replace(/^:|:$/g, '');
  const grid = list => h('div.grid', null, list.map(([e, n]) => h('button', { title: `:${n}:`, ariaLabel: n.replace(/_/g, ' '), onclick: () => pick(e, n) }, e)));
  const out = [];
  if (q) {
    const hits = Object.values(EMOJI).flat().filter(([, n]) => n.replace(/_/g, ' ').includes(q.replace(/_/g, ' ')));
    out.push(hits.length ? grid(hits) : h('p.hint', null, 'No match'));
  } else {
    const r = recentEmoji();
    if (r.length) out.push(h('h2', null, 'Recent'), grid(r));
    for (const [g, list] of Object.entries(EMOJI)) out.push(h('h2', null, g), grid(list));
  }
  el.replaceChildren(...out);
}
const renderEmoji = () => fillEmoji($('emojiList'), $('emojiFind').value, pickEmoji);
function pickEmoji(e, n) {
  input.setRangeText(e, input.selectionStart, input.selectionEnd, 'end');
  sizeInput();
  localStorage.recentEmoji = JSON.stringify([[e, n], ...recentEmoji().filter(x => x[0] !== e)].slice(0, 16));
  if (!touch) input.focus();
}
$('emojiFind').oninput = renderEmoji;
$('emojiBtn').onclick = () => {
  const open = $('emoji').hidden;
  $('emoji').hidden = !open;
  if (!open) return input.focus();
  $('emojiFind').value = '';
  renderEmoji();
  if (!touch) $('emojiFind').focus();
};
addEventListener('keydown', e => { if (e.key === 'Escape' && !$('emoji').hidden) { $('emoji').hidden = true; input.focus(); } });

// ---- voice messages ----
let rec = null;
$('micBtn').onclick = async () => {
  if (rec) return;
  if (!navigator.mediaDevices || !window.MediaRecorder) return toast('Recording needs an https:// address');
  const r = rec = { chat: cur };
  try { r.stream = await navigator.mediaDevices.getUserMedia({ audio: true }); } catch (e) {
    if (rec === r) rec = null;
    return toast(e.name === 'NotFoundError' ? 'No microphone found' : 'Microphone access was blocked');
  }
  const release = () => r.stream.getTracks().forEach(t => t.stop());
  if (rec !== r) return release(); // left the chat while the permission prompt was up
  const type = ['audio/mp4;codecs=mp4a.40.2', 'audio/webm;codecs=opus', 'audio/ogg;codecs=opus', 'audio/mp4'].find(t => MediaRecorder.isTypeSupported(t));
  const m = r.media = new MediaRecorder(r.stream, { mimeType: type, audioBitsPerSecond: 32000 });
  const parts = [];
  m.ondataavailable = e => { if (e.data.size) parts.push(e.data); };
  m.onstop = () => {
    release();
    const dur = (Date.now() - r.t0) / 1000;
    if (!r.send) return;
    if (dur < 0.6 || !parts.length) return toast('That was too short');
    const mime = m.mimeType.split(';')[0], ext = { 'audio/mp4': 'm4a', 'audio/ogg': 'ogg' }[mime] || 'weba';
    queueUpload(r.chat, new File(parts, 'voice.' + ext, { type: mime }), { voice: 1, dur: dur.toFixed(1) });
  };
  m.start(1000);
  r.t0 = Date.now();
  r.timer = setInterval(() => {
    const s = (Date.now() - r.t0) / 1000;
    $('recTime').textContent = clock(s);
    if (s > 900) stopRecording(true);
  }, 250);
  $('recTime').textContent = '0:00';
  $('compose').hidden = true;
  $('recording').hidden = false;
  $('emoji').hidden = true;
};
function stopRecording(send) {
  const r = rec;
  rec = null;
  if (!r || !r.media) return;
  clearInterval(r.timer);
  r.send = send;
  if (r.media.state !== 'inactive') r.media.stop();
  $('compose').hidden = false;
  $('recording').hidden = true;
}
$('recCancel').onclick = () => stopRecording(false);
$('recSend').onclick = () => { stopRecording(true); askNotify(); };

// ---- camera ----
// Phones hand over to their own camera app; elsewhere there is a webcam view.
$('camBtn').onclick = () => {
  if (!touch) return openCamera();
  const item = (label, id) => h('button.act', { onclick: () => { $('menu').close(); $(id).click(); } }, label);
  showMenu($('camBtn'), item('Take photo', 'takePhoto'), item('Record video', 'takeVideo'));
};
for (const id of ['takePhoto', 'takeVideo']) $(id).onchange = () => { sendFiles([...$(id).files]); $(id).value = ''; };

async function openCamera() {
  if (!navigator.mediaDevices || !window.MediaRecorder) return toast('The camera needs an https:// address');
  const box = $('cam'), chat = cur;
  let stream = null, mic = null, media = null, timer = 0, url = '', open = true, device = null;
  const stop = s => s?.getTracks().forEach(t => t.stop());
  const live = h('video.stage', { autoplay: true, muted: true, playsInline: true });
  const button = (label, cls, onclick) => h('button.shot' + cls, { onclick }, label);
  const close = h('button.icon', { ariaLabel: 'Close camera', onclick: () => box.close() }, icon('close'));
  const show = (stage, ...bar) => box.replaceChildren(stage, h('div.bar', null, ...bar));
  box.onclose = () => {
    open = false;
    clearInterval(timer);
    if (media && media.state !== 'inactive') media.stop();
    stop(stream);
    stop(mic);
    URL.revokeObjectURL(url);
    box.replaceChildren();
  };

  async function preview() {
    stop(stream);
    stream = null;
    URL.revokeObjectURL(url);
    const size = { width: { ideal: 1280 }, height: { ideal: 720 } };
    let s;
    try {
      s = await navigator.mediaDevices.getUserMedia({ video: device ? { ...size, deviceId: { exact: device } } : size });
    } catch (e) {
      box.close();
      return toast({ NotFoundError: 'No camera found', NotReadableError: 'The camera is in use by another app' }[e.name] || 'Camera access was blocked');
    }
    if (!open) return stop(s); // closed while the permission prompt was up
    stream = s;
    const track = s.getVideoTracks()[0];
    track.onended = () => { if (open && stream === s) { box.close(); toast('The camera was disconnected'); } };
    live.srcObject = s;
    live.classList.toggle('mirror', track.getSettings().facingMode !== 'environment');
    const cams = (await navigator.mediaDevices.enumerateDevices()).filter(d => d.kind === 'videoinput');
    if (!open) return;
    show(live, close, button('Take photo', '', photo), button('Record video', '.alt', record),
      cams.length > 1 && h('button.icon', { ariaLabel: 'Switch camera', onclick: () => {
        const at = cams.findIndex(d => d.deviceId === track.getSettings().deviceId);
        device = cams[(at + 1) % cams.length].deviceId;
        preview();
      } }, icon('flip')));
  }

  // Shows the result; nothing is sent until the user says so.
  function review(blob, ext, w, h0) {
    stop(stream);
    stream = null;
    const video = ext !== 'jpg', d = new Date();
    const stamp = `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}.${pad(d.getMinutes())}.${pad(d.getSeconds())}`;
    const file = new File([blob], `${video ? 'Video' : 'Photo'} ${stamp}.${ext}`, { type: blob.type });
    url = URL.createObjectURL(blob);
    const send = button('Send', '', () => { box.close(); sendFiles([file], chat, { w, h: h0 }); });
    show(video ? h('video.stage', { src: url, controls: true, playsInline: true }) : h('img.stage', { src: url, alt: 'Your photo' }),
      close, button('Retake', '.alt', preview), send);
    send.focus();
  }

  function photo() {
    const w = live.videoWidth, h0 = live.videoHeight;
    if (!w) return; // no frame yet
    const c = h('canvas', { width: w, height: h0 });
    c.getContext('2d').drawImage(live, 0, 0);
    c.toBlob(b => { if (open && b) review(b, 'jpg', w, h0); }, 'image/jpeg', 0.9);
  }

  async function record() {
    const w = live.videoWidth, h0 = live.videoHeight;
    if (!w) return;
    for (const b of box.querySelectorAll('.shot')) b.disabled = true;
    try { mic = await navigator.mediaDevices.getUserMedia({ audio: true }); } catch { mic = null; toast('No microphone, recording without sound'); }
    if (!open || !stream) return stop(mic);
    const codecs = mic ? ['video/mp4;codecs=avc1.42E01E,mp4a.40.2', 'video/webm;codecs=vp8,opus'] : ['video/mp4;codecs=avc1.42E01E', 'video/webm;codecs=vp8'];
    const type = [...codecs, 'video/webm', 'video/mp4'].find(t => MediaRecorder.isTypeSupported(t));
    const m = media = new MediaRecorder(new MediaStream([...stream.getVideoTracks(), ...(mic?.getAudioTracks() || [])]),
      { mimeType: type, videoBitsPerSecond: 2500000, audioBitsPerSecond: 64000 });
    const parts = [];
    let size = 0;
    const end = () => { clearInterval(timer); if (m.state !== 'inactive') m.stop(); };
    m.ondataavailable = d => {
      if (d.data.size) parts.push(d.data);
      size += d.data.size;
      if (size > conf.maxUpload * 0.95 - 2e6) end(); // stop while it still fits the upload limit
    };
    m.onstop = () => {
      stop(mic);
      mic = null;
      if (!open) return;
      const mime = m.mimeType.split(';')[0];
      review(new Blob(parts, { type: mime }), mime === 'video/mp4' ? 'mp4' : 'webm', w, h0);
    };
    const t0 = Date.now(), time = h('span', null, '0:00');
    m.start(1000);
    timer = setInterval(() => { time.textContent = clock((Date.now() - t0) / 1000); }, 250);
    show(live, h('span.dot'), time, button('Stop', '.stop', end));
  }

  show(live, close, h('span', null, 'Starting camera…'));
  box.showModal();
  preview();
}

// ---- notifications ----
let sw = null;
if ('serviceWorker' in navigator) {
  navigator.serviceWorker.register('/sw.js').then(() => navigator.serviceWorker.ready).then(r => { sw = r; })
    .catch(() => { /* untrusted certificate: plain notifications still work on desktop */ });
  navigator.serviceWorker.addEventListener('message', e => { if (e.data.open) location.hash = e.data.open; });
}
// Browsers want a user gesture before asking, so this rides on the first send.
function askNotify() {
  if (window.Notification && Notification.permission === 'default') Notification.requestPermission();
}
function notify(c, m) {
  alertUser(c, (c.dm ? '' : name(m.from) + (m.sys ? ' ' : mentionsMe(m) ? ' mentioned you: ' : ': ')) + summary(m));
}
function alertUser(c, body) {
  if (!document.hidden && document.hasFocus()) return;
  if (!window.Notification || Notification.permission !== 'granted') return;
  const opt = { body: body.slice(0, 200), tag: c.id, renotify: true, icon: '/icon.svg', data: c.id };
  if (sw) return sw.showNotification(title(c), opt);
  try {
    const n = new Notification(title(c), opt);
    n.onclick = () => { focus(); location.hash = c.id; n.close(); };
  } catch { /* Android allows notifications only through the service worker */ }
}

// ---- message sound ----
let sound = null;
const soundOn = () => localStorage.sound !== 'off';
// Browsers stay silent until the page has been clicked, tapped or typed in.
function unlockSound() {
  if (!soundOn() || !window.AudioContext) return;
  sound ||= new AudioContext();
  if (sound.state !== 'running') sound.resume().catch(() => {});
}
for (const t of ['click', 'keydown']) addEventListener(t, unlockSound, true);
// Two short notes. At most one beep a second, counting other tabs too.
function beep() {
  const now = Date.now();
  // A beep queued while blocked would play late, and one while recording would be recorded.
  if (!soundOn() || sound?.state !== 'running' || rec || $('cam').open || Math.abs(now - (localStorage.beeped || 0)) < 1000) return;
  localStorage.beeped = now;
  const osc = sound.createOscillator(), vol = sound.createGain(), t = sound.currentTime;
  osc.frequency.setValueAtTime(740, t);
  osc.frequency.setValueAtTime(988, t + 0.09);
  vol.gain.setValueAtTime(0, t);
  vol.gain.linearRampToValueAtTime(0.2, t + 0.01);
  vol.gain.setValueAtTime(0.2, t + 0.12);
  vol.gain.exponentialRampToValueAtTime(0.001, t + 0.3);
  osc.connect(vol).connect(sound.destination);
  osc.start(t);
  osc.stop(t + 0.3);
}

// ---- find ----
const plainFind = s => s.toLowerCase();
// Text with the searched words marked, starting a little before the first one.
function excerpt(text, words) {
  const low = plainFind(text), exact = low.length === text.length; // a few letters change length in lower case
  const first = exact ? Math.min(...words.map(w => low.indexOf(w)).filter(i => i >= 0)) : 0;
  const from = isFinite(first) && first > 40 ? text.lastIndexOf(' ', first - 25) + 1 : 0;
  const out = [from ? '… ' : ''];
  let at = from;
  while (exact && at < text.length) {
    let i = Infinity, n = 0;
    for (const w of words) {
      const j = low.indexOf(w, at);
      if (j >= 0 && (j < i || (j === i && w.length > n))) { i = j; n = w.length; }
    }
    if (!n) break;
    out.push(text.slice(at, i), h('mark', null, text.slice(i, i + n)));
    at = i + n;
  }
  out.push(text.slice(at, at + 300));
  return out;
}
function openFind(chat) {
  const c = chats[chat], list = h('div.hits', { ariaLive: 'polite' });
  const box = h('input', { type: 'search', placeholder: 'Words in a message or file name', ariaLabel: 'Find', maxLength: 100, enterKeyHint: 'search' });
  let timer, running = null;
  const find = async () => {
    running?.abort();
    const words = plainFind(box.value).split(/\s+/).filter(Boolean);
    if (!words.length) return list.replaceChildren();
    const mine = running = new AbortController();
    try {
      const r = await fetch('/api/search?' + new URLSearchParams({ q: box.value, chat: chat || '' }), { signal: mine.signal });
      const d = await r.json();
      if (mine !== running) return;
      if (!r.ok) throw Error(d.error);
      list.replaceChildren(...d.hits.filter(x => chats[x.chat]).map(({ chat: id, m }) => h('button.item', { onclick: () => goTo(id, m.id) },
        chat ? personAvatar(m.from) : chatAvatar(chats[id]),
        h('span.two', null, h('b', null, chat ? (m.from === me ? 'You' : name(m.from)) : title(chats[id]) + (m.from === me ? ' · You' : chats[id].dm ? '' : ' · ' + name(m.from))),
          h('small', null, excerpt(m.file ? m.file.name : wholeText(m.text), words))),
        h('span.meta', null, day(m.ts) === 'Today' ? hm(m.ts) : day(m.ts)))));
      if (!d.hits.length) list.append(h('p.hint', null, 'Nothing found'));
      if (d.more) list.append(h('p.hint', null, 'Showing the newest 50. Add a word to narrow it down.'));
    } catch (e) {
      if (e.name !== 'AbortError' && mine === running) list.replaceChildren(h('p.hint', null, e instanceof TypeError ? 'Can’t reach the server' : e.message));
    }
  };
  box.oninput = () => { clearTimeout(timer); timer = setTimeout(find, 250); };
  openSheet(c ? 'Find in ' + title(c) : 'Find', h('form', { onsubmit: e => { e.preventDefault(); clearTimeout(timer); find(); } }, box), list);
  box.focus();
}
function goTo(chat, id) {
  sheet.close();
  if (cur === chat) return openAt(chat, id);
  jump = { chat, id };
  location.hash = chat;
}
$('findBtn').onclick = () => openFind();
$('findHere').onclick = () => openFind(cur);

// ---- sheets ----
const sheet = $('sheet');
function openSheet(heading, ...kids) {
  sheet.replaceChildren(h('header', null, h('h2', null, heading), h('button.icon', { ariaLabel: 'Close', onclick: () => sheet.close() }, icon('close'))),
    h('div.pad', null, ...kids));
  if (!sheet.open) sheet.showModal();
}
sheet.onclick = e => { if (e.target === sheet) sheet.close(); };

const byName = (a, b) => name(a).localeCompare(name(b));
const others = () => Object.keys(users).filter(u => u !== me).sort(byName);
const person = (id, extra) => [personAvatar(id), h('span.two', null, h('b', null, id === me ? name(id) + ' (you)' : name(id))), extra];
function picker(ids) {
  const boxes = ids.map(id => h('input', { type: 'checkbox', value: id }));
  return {
    el: h('div.list', null, ids.map((id, i) => h('label.item', null, person(id, boxes[i])))),
    picked: () => boxes.filter(b => b.checked).map(b => b.value),
  };
}
const openChat = id => { sheet.close(); location.hash = id; };

// The new chat can reach us over the socket just after the HTTP reply.
async function openCreated(id) {
  for (let i = 0; !chats[id] && i < 40; i++) await new Promise(r => setTimeout(r, 50));
  openChat(id);
}
$('newBtn').onclick = () => {
  const ids = others();
  openSheet('New chat',
    ids.length ? h('button.btn', { onclick: newGroup }, 'New group…') : h('p.hint', null, 'Nobody else has joined yet. Share this address: ' + location.origin),
    h('div.list', null, ids.map(id => h('button.item', { onclick: attempt(async () => openCreated((await api('/api/chat', { user: id })).id)) }, person(id)))));
};
function newGroup() {
  const p = picker(others()), n = h('input', { maxLength: 40, required: true });
  openSheet('New group', h('form', {
    onsubmit: attempt(async e => { e.preventDefault(); openCreated((await api('/api/chat', { name: n.value, members: p.picked() })).id); }),
  }, h('label', null, 'Group name', n), p.el, h('button.primary', null, 'Create group')));
  n.focus();
}
$('roomInfo').onclick = () => {
  const c = chats[cur];
  if (!c) return;
  if (c.dm) return openSheet(title(c), clickable(peer(c), h('div.item', null, person(peer(c)))), h('small', null, online.has(peer(c)) ? 'Online now' : 'Offline'));
  const n = h('input', { value: c.name, maxLength: 40, required: true });
  const rest = others().filter(u => !c.members.includes(u)), p = picker(rest);
  const edit = data => api('/api/chat/' + c.id, data);
  openSheet(c.name,
    h('form', { onsubmit: attempt(async e => { e.preventDefault(); if (n.value !== c.name) await edit({ name: n.value }); sheet.close(); }) },
      h('label', null, 'Group name', n), h('button.link', null, 'Rename')),
    h('small', null, `${c.members.length} member${c.members.length > 1 ? 's' : ''}`),
    h('div.list', null, [...c.members].sort(byName).map(id => clickable(id, h('div.item', null, person(id))))),
    rest.length && h('details', null, h('summary', null, 'Add people'), p.el,
      h('button.primary', { onclick: attempt(async () => { if (p.picked().length) await edit({ add: p.picked() }); sheet.close(); }) }, 'Add')),
    h('button.btn.danger', { onclick: attempt(async () => {
      const last = c.members.length === 1;
      if (!confirm(last ? 'You are the last member. Leaving deletes this group and its files for good. Leave?' : `Leave ${c.name}?`)) return;
      await edit({ leave: true });
      sheet.close();
    }) }, 'Leave group'));
};
$('meBtn').onclick = () => {
  const N = window.Notification, state = N ? N.permission : 'none';
  const old = h('input', { type: 'password', autocomplete: 'current-password', required: true });
  const next = h('input', { type: 'password', autocomplete: 'new-password', minLength: 8, required: true });
  const snd = h('input', { type: 'checkbox', checked: soundOn(), onchange: () => {
    localStorage.sound = snd.checked ? 'on' : 'off';
    unlockSound();
  } });
  const look = () => {
    localStorage.mono = compact.checked ? 'on' : 'off';
    localStorage.icons = icons.checked ? 'on' : 'off';
    iconsRow.hidden = !compact.checked;
    setLook();
    renderList();
    renderHead();
    sizeInput();
    if (cur) openLatest(cur);
  };
  const compact = h('input', { type: 'checkbox', checked: mono(), onchange: look });
  const icons = h('input', { type: 'checkbox', checked: monoIcons(), onchange: look });
  const iconsRow = h('label.item.sub', { hidden: !mono() }, icons, 'Show people’s icons');
  const themes = h('select', { onchange: () => { localStorage.theme = themes.value; setLook(); } },
    ...[['auto', 'Automatic'], ['light', 'Light'], ['dark', 'Dark']].map(([v, t]) => h('option', { value: v }, t)));
  themes.value = theme();
  openSheet(name(me),
    h('label.item', null, 'Theme', themes),
    h('label.item', null, compact, 'Compact monospace mode'),
    iconsRow,
    h('label.item', null, snd, 'Beep when a message arrives'),
    state === 'default' ? h('button.btn', { onclick: async () => { await N.requestPermission(); $('meBtn').click(); } }, 'Turn on notifications')
      : h('small', null, { granted: 'Notifications are on while Chat is open in a tab or in the background.', denied: 'Notifications are blocked in your browser’s site settings.', none: 'This browser doesn’t offer notifications here. On iPhone, add Chat to the Home Screen first.' }[state]),
    conf.ca && h('small', null, 'Browser warns about this site? Install and trust ', h('a', { href: '/ca.crt' }, 'this server’s certificate'), '. Android needs it for notifications.'),
    conf.keepDays > 0 && h('small', null, `Photos, videos and files are deleted after ${conf.keepDays} days. Download what you want to keep.`),
    h('details', null, h('summary', null, 'Change password'), h('form', {
      onsubmit: attempt(async e => { e.preventDefault(); await api('/api/password', { old: old.value, new: next.value }); sheet.close(); toast('Password changed. Other devices were logged out.'); }),
    }, h('label', null, 'Current password', old), h('label', null, 'New password', next), h('button.primary', null, 'Change'))),
    h('button.btn.danger', { onclick: attempt(async () => { await api('/api/logout', {}); outbox = []; location.replace('/'); }) }, 'Log out'));
};

start();
