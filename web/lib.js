// Helpers: DOM building, API access, formatting, plaintext rendering, IndexedDB cache.
// Email-derived strings only ever reach the DOM through textContent / text nodes.

export const $ = (sel, root = document) => root.querySelector(sel);
export const enc = encodeURIComponent;

// el('div', {class: 'x', text: 'hi', onclick: fn}, child, 'text', ...) — strings become text nodes.
export function el(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') e.className = v;
    else if (k === 'text') e.textContent = v;
    else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v === true ? '' : v);
  }
  for (const c of kids.flat()) if (c != null && c !== false) e.append(c);
  return e;
}

const SVGNS = 'http://www.w3.org/2000/svg';
export function icon(name, cls = 'ico') {
  const s = document.createElementNS(SVGNS, 'svg');
  s.setAttribute('class', cls);
  s.setAttribute('aria-hidden', 'true');
  const u = document.createElementNS(SVGNS, 'use');
  u.setAttribute('href', '#i-' + name);
  s.append(u);
  return s;
}

// ---------- API ----------

export class OfflineError extends Error {}
export class ApiError extends Error {}

let netListener = () => {};
export const onNetChange = (fn) => { netListener = fn; };

// Session token from /api/unlock (per tab). When the server answers 401 the
// unlocker (set by app.js: saved password or the unlock screen) gets a new one.
let token = sessionStorage.getItem('le.token') || '';
let unlocker = null;
let unlocking = null;
export const setUnlocker = (fn) => { unlocker = fn; };
export function clearToken() { token = ''; sessionStorage.removeItem('le.token'); }

// Exchanges the instance password for a session token. Returns '' on success,
// or an error message.
export async function unlockWith(password) {
  let res;
  try {
    res = await fetch('/api/unlock', { method: 'POST', cache: 'no-store', headers: { 'X-LE': '1', 'Content-Type': 'application/json' }, body: JSON.stringify({ password }) });
  } catch { return 'Cannot reach lightemails'; }
  const data = await res.json().catch(() => null);
  if (!res.ok || !data?.token) return data?.error || `Error ${res.status}`;
  token = data.token;
  sessionStorage.setItem('le.token', token);
  return '';
}

async function relock() {
  clearToken();
  unlocking ||= Promise.resolve(unlocker && unlocker()).finally(() => { unlocking = null; });
  await unlocking;
}

function authHeaders(extra) {
  const h = { 'X-LE': '1', ...extra };
  if (token) h.Authorization = 'Bearer ' + token;
  return h;
}

// Fire-and-forget POST that survives page unload (used to save a draft on close).
export function beacon(path, body) {
  try {
    fetch(path, { method: 'POST', keepalive: true, headers: authHeaders({ 'Content-Type': 'application/json' }), body: JSON.stringify(body) });
  } catch { /* best effort */ }
}

// Downloads an attachment through an authenticated fetch (never previewed).
export async function download(path, name) {
  let res = await fetch(path, { headers: authHeaders(), cache: 'no-store' });
  if (res.status === 401) { await relock(); res = await fetch(path, { headers: authHeaders(), cache: 'no-store' }); }
  if (!res.ok) throw new ApiError(((await res.json().catch(() => null))?.error) || `Error ${res.status}`);
  const url = URL.createObjectURL(await res.blob());
  const a = el('a', { href: url, download: name || 'attachment' });
  document.body.append(a); a.click(); a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 60000);
}

// GET when body is undefined, POST JSON otherwise. Network failures and 502/503/504
// (backend can't reach the mail server) raise OfflineError.
export async function api(path, body, retried) {
  if (!navigator.onLine) { netListener(false); throw new OfflineError('You are offline'); }
  const opt = { headers: authHeaders(), cache: 'no-store', credentials: 'same-origin' };
  if (body !== undefined) {
    opt.method = 'POST';
    opt.headers['Content-Type'] = 'application/json';
    opt.body = JSON.stringify(body);
  }
  let res;
  try { res = await fetch(path, opt); } catch { netListener(false); throw new OfflineError('You are offline'); }
  if (res.status === 401 && !retried) { await relock(); return api(path, body, true); }
  let data = null;
  try { data = await res.json(); } catch { /* empty or non-JSON body */ }
  if ([502, 503, 504].includes(res.status)) { netListener(false); throw new OfflineError((data && data.error) || 'You are offline'); }
  netListener(true);
  if (!res.ok) throw new ApiError((data && data.error) || `Error ${res.status}`);
  return data;
}

// ---------- formatting ----------

const pad = (n) => String(n).padStart(2, '0');
const hm = (d) => `${pad(d.getHours())}:${pad(d.getMinutes())}`;
const weekday = (d) => d.toLocaleDateString(undefined, { weekday: 'short' });
const dayStart = (d) => new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime();
const daysAgo = (d) => Math.round((dayStart(new Date()) - dayStart(d)) / 864e5);
const dm = (d) => `${pad(d.getDate())}/${pad(d.getMonth() + 1)}`; // always day first, whatever the browser's locale
const numDate = (d) => `${dm(d)}/${d.getFullYear()}`;
const toDate = (iso) => { const d = new Date(iso); return isNaN(d) ? null : d; };

// List: "13:25" today, "Tue 13:25" this week, else "08/12/2026".
export function fmtListTime(iso) {
  const d = toDate(iso); if (!d) return '';
  const n = daysAgo(d);
  if (n === 0) return hm(d);
  if (n > 0 && n < 7) return `${weekday(d)} ${hm(d)}`;
  return numDate(d);
}

// Expanded message header: "Thu 01/01/2026 09:00".
export function fmtFull(iso) {
  const d = toDate(iso); if (!d) return '';
  return `${weekday(d)} ${numDate(d)} ${hm(d)}`;
}

// Collapsed message: "Today, 12:13" / "Yesterday, 15:37" / "Wed 25/11, 16:21" / "25/11/2024".
export function fmtShort(iso) {
  const d = toDate(iso); if (!d) return '';
  const n = daysAgo(d);
  if (n === 0) return `Today, ${hm(d)}`;
  if (n === 1) return `Yesterday, ${hm(d)}`;
  if (d.getFullYear() === new Date().getFullYear())
    return `${weekday(d)} ${dm(d)}, ${hm(d)}`;
  return numDate(d);
}

export function fmtSize(n) {
  if (!(n >= 0)) return '';
  if (n < 1024) return `${n} B`;
  if (n < 1048576) return `${Math.round(n / 1024)} KB`;
  return `${(n / 1048576).toFixed(1)} MB`;
}

export const addrName = (a) => (a && (a.name || a.addr)) || '';
export const addrFull = (a) => (!a ? '' : a.name ? `${a.name} <${a.addr}>` : a.addr || '');
// Composer fields hold bare addresses only.
export const addrList = (list) => (list || []).map((a) => a?.addr).filter(Boolean).join(', ');

// ---------- plaintext rendering ----------

const URL_RE = /\b(?:https?:\/\/|mailto:)[^\s<>"'`]+/gi;

function trimUrl(u) {
  for (;;) {
    const c = u.slice(-1);
    if ('.,;:!?\'"'.includes(c)) u = u.slice(0, -1);
    else if (c === ')' && (u.match(/\(/g) || []).length < (u.match(/\)/g) || []).length) u = u.slice(0, -1);
    else if (c === ']' && !u.includes('[')) u = u.slice(0, -1);
    else return u;
  }
}

function safeHref(u) {
  try {
    const p = new URL(u);
    return ['http:', 'https:', 'mailto:'].includes(p.protocol) ? p.href : null;
  } catch { return null; }
}

// Text → fragment of text nodes and <a> elements for http(s)/mailto URLs.
export function linkify(text) {
  const frag = document.createDocumentFragment();
  let last = 0;
  for (const m of text.matchAll(URL_RE)) {
    const url = trimUrl(m[0]);
    const href = safeHref(url);
    if (!href) continue;
    if (m.index > last) frag.append(text.slice(last, m.index));
    frag.append(el('a', { href, target: '_blank', rel: 'noopener noreferrer', text: url }));
    last = m.index + url.length;
  }
  if (last < text.length) frag.append(text.slice(last));
  return frag;
}

const SEP_RE = /^\s*(-{2,}\s*(original message|ursprüngliche nachricht|message d['’]origine|forwarded message|weitergeleitete nachricht|message transf[ée]r[ée])\s*-*|_{10,}\s*$|begin forwarded message:)/i;
const ATTR_END_RE = /(wrote|a écrit|schrieb|escribió|ha scritto|schreef)\s*:\s*$/i;
const ATTR_START_RE = /^\s*(on|le|am|el|il|op)\s/i;

// The header block Outlook puts above the previous email, often without any
// separator: From, Sent, To, Subject. (Keep in step with historyHeader in quote.go.)
const HDR_FROM_RE = /^\s*\*{0,2}(from|von|de)\s?:\*{0,2}\s*\S/i;
const HDR_DATE_RE = /^\s*\*{0,2}(sent|date|gesendet|datum|envoyé)\s?:/i;
const HDR_SUBJ_RE = /^\s*\*{0,2}(subject|betreff|objet)\s?:/i;
const isHistory = (lines, i) => {
  if (!HDR_FROM_RE.test(lines[i])) return false;
  const next = lines.slice(i + 1, i + 12);
  return next.some((l) => HDR_DATE_RE.test(l)) && next.some((l) => HDR_SUBJ_RE.test(l));
};

// Split a plaintext body into [main, trailingQuote]. trailingQuote is '' when none is found
// or when nothing would remain visible above it.
export function splitQuote(text) {
  const lines = text.replace(/\r\n?/g, '\n').split('\n');
  const isQ = (l) => /^\s*>/.test(l);
  const blank = (l) => !l.trim();
  let start = lines.findIndex((l, i) => SEP_RE.test(l) || isHistory(lines, i));
  // trailing run of quoted/blank lines
  let q = lines.length;
  while (q > 0 && (isQ(lines[q - 1]) || blank(lines[q - 1]))) q--;
  if (q < lines.length && lines.slice(q).some(isQ)) {
    let s = q;
    let j = q - 1;
    while (j >= 0 && blank(lines[j])) j--;
    if (j >= 0 && ATTR_END_RE.test(lines[j])) {
      s = j;
      // attribution wrapped over up to 3 lines ("On Tue, ... \n ... wrote:")
      for (let k = j; k >= Math.max(0, j - 2); k--) if (ATTR_START_RE.test(lines[k])) { s = k; break; }
    }
    if (start < 0 || s < start) start = s;
  }
  if (start <= 0) return [text, ''];
  const head = lines.slice(0, start);
  while (head.length && blank(head[head.length - 1])) head.pop();
  if (!head.length) return [text, ''];
  return [head.join('\n'), lines.slice(start).join('\n')];
}

// ---------- IndexedDB cache ----------

export const CACHE_MSGS = 5000; // latest inbox + sent messages kept for offline use
const CACHE_SPARE = 500; // plus copies from opened threads
let dbp = null;

function openDb() {
  dbp ||= new Promise((resolve, reject) => {
    const r = indexedDB.open('lightemails', 3);
    r.onupgradeneeded = () => {
      const d = r.result;
      if (!d.objectStoreNames.contains('heads')) {
        d.createObjectStore('heads'); // "box:uid" -> headOf(message), next to every entry in messages
        if (d.objectStoreNames.contains('messages')) r.transaction.objectStore('messages').clear(); // downloaded again with heads
      }
      if (!d.objectStoreNames.contains('lists')) d.createObjectStore('lists');
      if (!d.objectStoreNames.contains('messages')) {
        const ms = d.createObjectStore('messages');
        ms.createIndex('threadKey', 'threadKey');
        ms.createIndex('ts', 'ts');
      }
      // User-uploaded fonts: name -> ArrayBuffer. Never pruned with the mail cache.
      if (!d.objectStoreNames.contains('fonts')) d.createObjectStore('fonts');
    };
    r.onsuccess = () => {
      // Let a newer tab upgrade the schema instead of blocking it.
      r.result.onversionchange = () => { r.result.close(); dbp = null; };
      resolve(r.result);
    };
    r.onerror = () => reject(r.error);
  });
  return dbp;
}

const reqP = (r) => new Promise((res, rej) => { r.onsuccess = () => res(r.result); r.onerror = () => rej(r.error); });
const txDone = (t) => new Promise((res) => { t.oncomplete = () => res(true); t.onerror = t.onabort = () => res(false); });

export async function idbGet(store, key) {
  try { return await reqP((await openDb()).transaction(store).objectStore(store).get(key)); } catch { return null; }
}

export async function idbPut(store, key, val) {
  try { const t = (await openDb()).transaction(store, 'readwrite'); t.objectStore(store).put(val, key); return await txDone(t); } catch { return false; }
}

export async function idbDel(store, key) {
  try { const t = (await openDb()).transaction(store, 'readwrite'); t.objectStore(store).delete(key); await txDone(t); } catch { /* ignore */ }
}

export async function idbKeys(store) {
  try { return await reqP((await openDb()).transaction(store).objectStore(store).getAllKeys()); } catch { return []; }
}

// Short version of a message, enough for the offline list and the address
// autocomplete without reading thousands of bodies.
const headOf = (m, ts) => ({
  box: m.box, uid: m.uid, key: m.threadKey, from: m.from, to: m.to, cc: m.cc, subject: m.subject,
  date: m.date, ts, seen: m.seen, draft: m.draft, attachment: !!m.attachments?.length,
});

let keep = new Set(); // what syncCache wants to stay

// Store messages (attachment metadata only — the API never returns contents). Beyond
// the limit, messages not in `keep` (copies from opened threads) go first, oldest first.
export async function cacheMessages(msgs) {
  if (!msgs || !msgs.length) return true;
  try {
    const t = (await openDb()).transaction(['messages', 'heads'], 'readwrite');
    const os = t.objectStore('messages'), hs = t.objectStore('heads');
    const now = Date.now();
    for (const m of msgs) {
      const k = `${m.box}:${m.uid}`, ts = Date.parse(m.date) || 0;
      os.put({ ...m, ts, cachedAt: now }, k);
      hs.put(headOf(m, ts), k);
    }
    os.count().onsuccess = (e) => {
      const extra = e.target.result - CACHE_MSGS - CACHE_SPARE;
      if (extra <= 0) return;
      os.index('ts').getAllKeys().onsuccess = (e2) => { // oldest first
        const all = e2.target.result;
        const out = [...all.filter((k) => !keep.has(k)), ...all.filter((k) => keep.has(k))].slice(0, extra);
        for (const k of out) { os.delete(k); hs.delete(k); }
      };
    };
    return await txDone(t);
  } catch { return false; }
}

// Align the cache with the server's list of recent messages: forget inbox and
// sent messages that are gone, refresh read marks. Returns the missing keys.
export async function syncCache(keys, unseen) {
  keep = new Set(keys);
  const un = new Set(unseen);
  const have = new Set();
  const t = (await openDb()).transaction(['messages', 'heads'], 'readwrite');
  const os = t.objectStore('messages'), hs = t.objectStore('heads');
  hs.getAll().onsuccess = (e) => {
    for (const h of e.target.result) {
      const k = `${h.box}:${h.uid}`;
      if (keep.has(k)) {
        have.add(k);
        if (h.seen === un.has(k)) hs.put({ ...h, seen: !un.has(k) }, k);
      } else if (h.box === 'inbox' || h.box === 'sent') { os.delete(k); hs.delete(k); }
    }
  };
  if (!await txDone(t)) throw new Error('cache unavailable');
  return keys.filter((k) => !have.has(k));
}

export async function cachedHeads() {
  try { return await reqP((await openDb()).transaction('heads').objectStore('heads').getAll()); } catch { return []; }
}

// The saved inbox or sent list as list rows, one per conversation, newest first.
export async function cachedRows(box) {
  const rows = new Map();
  for (const h of (await cachedHeads()).filter((x) => x.box === box).sort((a, b) => b.ts - a.ts)) {
    const key = h.key || `${h.box}:${h.uid}`;
    let r = rows.get(key);
    if (!r) rows.set(key, r = { key, uids: [], uid: h.uid, from: [], subject: h.subject, date: h.date, count: 0 });
    r.uids.push(h.uid);
    r.count++;
    r.unseen ||= !h.seen;
    r.attachment ||= h.attachment;
    for (const a of box === 'sent' ? h.to || [] : [h.from]) {
      if (a && !r.from.some((x) => x.addr.toLowerCase() === a.addr.toLowerCase())) r.from.push(a);
    }
  }
  return [...rows.values()];
}

// Messages for exact cache keys ("box:uid"), or null if any is missing.
export async function cachedMessages(keys) {
  try {
    const os = (await openDb()).transaction('messages').objectStore('messages');
    const out = [];
    for (const k of keys) {
      const m = await reqP(os.get(k));
      if (!m) return null;
      out.push(m);
    }
    return out;
  } catch { return null; }
}

// Cached messages of a thread (by thread key, plus the given uids of `box`), latest first,
// one copy per Message-ID (Gmail has the same email under several labels).
export async function cachedThread(threadKey, box, uids) {
  try {
    const os = (await openDb()).transaction('messages').objectStore('messages');
    const byKey = new Map();
    if (threadKey) for (const m of await reqP(os.index('threadKey').getAll(threadKey))) byKey.set(`${m.box}:${m.uid}`, m);
    for (const u of uids || []) {
      const m = await reqP(os.get(`${box}:${u}`));
      if (m) byKey.set(`${box}:${u}`, m);
    }
    const seenIds = new Set();
    return [...byKey.values()].sort((a, b) => b.ts - a.ts).filter((m) => {
      if (!m.messageId) return true;
      if (seenIds.has(m.messageId)) return false;
      seenIds.add(m.messageId); return true;
    });
  } catch { return []; }
}
