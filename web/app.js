// lightemails UI. No frameworks; all email-derived text goes through textContent (see lib.js).
import {
  $, el, icon, enc, api, OfflineError, onNetChange, fmtListTime, fmtFull, fmtShort, fmtSize,
  addrName, addrFull, addrList, linkify, splitQuote, idbGet, idbPut, idbDel, idbKeys, CACHE_MSGS, syncCache, cachedHeads, cachedRows, cacheMessages, cachedThread,
  setUnlocker, unlockWith, clearToken, download, beacon, cachedMessages,
} from './lib.js';

const BOX_NAMES = { inbox: 'Inbox', spam: 'Spam', sent: 'Sent', drafts: 'Drafts', trash: 'Trash' };
const FOLDERS = ['inbox', 'spam', 'sent', 'drafts'];

const LS = {
  get(k, d) { try { const v = localStorage.getItem('le.' + k); return v == null ? d : JSON.parse(v); } catch { return d; } },
  set(k, v) { try { localStorage.setItem('le.' + k, JSON.stringify(v)); } catch { /* ignore */ } },
};

const S = {
  config: { email: '', name: '', folders: { inbox: true } },
  box: 'inbox', q: '',
  rows: [], firstPage: 0, cursor: null, fromCache: false, listSeq: 0, loadingMore: false,
  sel: null,      // selected row key
  open: null,     // row key shown in the pane
  thread: null,   // thread shown in the pane
  comp: null,     // open composer state
  html: false,    // "HTML" toggle: render HTML bodies (off on every load)
  offline: false,
  status: null,
};

const listEl = $('#list');
const paneEl = $('#pane');
const searchEl = $('#search');
const mobile = matchMedia('(max-width: 800px)');

// ---------- small UI helpers ----------

function toast(msg, err) {
  const t = el('div', { class: 'toast' + (err ? ' err' : ''), role: 'status', text: msg });
  $('#toasts').append(t);
  setTimeout(() => t.remove(), err ? 5000 : 2500);
}

const btn = (text, onclick, cls = 'linkbtn') => el('button', { type: 'button', class: cls, text, onclick });
const rowByKey = (k) => S.rows.find((r) => r.key === k);
const offlineNow = () => S.offline || !navigator.onLine;
const pageActive = () => !document.hidden && document.hasFocus();

let pop = null, popBtn = null;
function togglePop(p, b) {
  const was = pop === p;
  closePops();
  if (was) return;
  p.hidden = false; pop = p; popBtn = b;
  b?.setAttribute('aria-expanded', 'true');
}
function closePops() {
  if (!pop) return false;
  pop.hidden = true; popBtn?.setAttribute('aria-expanded', 'false');
  pop = popBtn = null;
  return true;
}
document.addEventListener('click', (e) => {
  if (pop && !pop.contains(e.target) && !popBtn?.contains(e.target)) closePops();
});

function setOffline(v) {
  if (S.offline === v) return;
  S.offline = v;
  $('#offline').hidden = !v;
  document.body.classList.toggle('is-offline', v);
  if (!v && S.fromCache) loadList({ keep: true });
}
onNetChange((online) => setOffline(!online));

const brandTitle = () => (LS.get('title', '') || '').trim() || 'lightemails';
function setTitle(unseen) { document.title = unseen > 0 ? `(${unseen}) ${brandTitle()}` : brandTitle(); }

// Top-bar title: the default renders as the two-weight "light|emails" wordmark.
function applyTitle() {
  const t = brandTitle();
  const parts = () => (t === 'lightemails'
    ? [el('span', { class: 'brand-l', text: 'light' }), el('span', { class: 'brand-e', text: 'emails' })]
    : [el('span', { class: 'brand-c', text: t })]);
  $('#brand-text').replaceChildren(...parts());
  $('#lock-title').replaceChildren(...parts());
  setTitle(S.status?.unseen || 0);
}

// ---------- theme & settings ----------

// Muted single-hue palettes; every tint in the UI is derived from this one colour.
const PALETTES = {
  rust: '#b24f2e', slate: '#5a6f8c', sage: '#62806a', sand: '#8c7759', mauve: '#7c6a87', clay: '#9a6a5c', graphite: '#5f6368',
};
const ZOOM = 110; // default
const zoomLevel = () => LS.get('zoom', ZOOM);

function applyTheme() {
  const theme = LS.get('theme', 'system');
  const root = document.documentElement;
  if (theme === 'system') root.removeAttribute('data-theme'); else root.dataset.theme = theme;
  let pal = LS.get('palette', 'rust');
  if (!PALETTES[pal]) pal = 'rust';
  root.style.setProperty('--accent', PALETTES[pal]);
  for (const r of document.querySelectorAll('#theme-radios input')) r.checked = r.value === theme;
  for (const s of document.querySelectorAll('.swatch')) s.setAttribute('aria-pressed', String(s.dataset.palette === pal));
  const z = zoomLevel();
  root.style.zoom = z === 100 ? '' : String(z / 100);
  $('#zoom-val').textContent = z + '%';
}

function setZoom(z) { LS.set('zoom', Math.max(50, Math.min(200, z))); applyTheme(); fitListWidth(); }

// ---------- fonts ----------

// Built-in choices are system font stacks (nothing is downloaded); '' keeps the stylesheet default.
const FONTS = {
  default: ['Default', ''],
  humanist: ['Humanist', 'Seravek, "Gill Sans Nova", Ubuntu, Calibri, "DejaVu Sans", source-sans-pro, sans-serif'],
  geometric: ['Geometric', 'Avenir, "Avenir Next", Montserrat, Corbel, "URW Gothic", source-sans-pro, sans-serif'],
  rounded: ['Rounded', 'ui-rounded, "Hiragino Maru Gothic ProN", Quicksand, Comfortaa, Manjari, "Arial Rounded MT", "Arial Rounded MT Bold", Calibri, source-sans-pro, sans-serif'],
  serif: ['Serif', 'Charter, "Bitstream Charter", "Sitka Text", Cambria, Georgia, serif'],
  oldstyle: ['Old style', '"Iowan Old Style", "Palatino Linotype", "URW Palladio L", P052, serif'],
  mono: ['Monospace', 'ui-monospace, "Cascadia Code", "Source Code Pro", Menlo, Consolas, "DejaVu Sans Mono", monospace'],
};
const FONT_MAX = 10 << 20;
const userFonts = new Map(); // name -> FontFace registered in document.fonts
// Uploaded names are reduced to letters/digits/space/._- so they can be quoted in CSS safely.
const userFamily = (name) => '"LE ' + name + '"';

async function loadUserFont(name) {
  if (userFonts.has(name)) return true;
  const buf = await idbGet('fonts', name);
  if (!buf) return false;
  const face = new FontFace('LE ' + name, buf);
  await face.load();
  document.fonts.add(face);
  userFonts.set(name, face);
  return true;
}

let fontSeq = 0;
async function applyFont() {
  const seq = ++fontSeq;
  let sel = LS.get('font', 'default');
  let stack = '';
  if (typeof sel === 'string' && sel.startsWith('u:')) {
    let ok = false;
    try { ok = await loadUserFont(sel.slice(2)); } catch { /* unreadable: fall back */ }
    if (seq !== fontSeq) return;
    if (ok) stack = userFamily(sel.slice(2)) + ', "Segoe UI", system-ui, sans-serif';
    else sel = 'default';
  } else if (FONTS[sel]) stack = FONTS[sel][1];
  else sel = 'default';
  const root = document.documentElement;
  if (stack) root.style.setProperty('--font', stack); else root.style.removeProperty('--font');
  $('#font-select').value = sel;
  $('#font-remove').hidden = !sel.startsWith('u:');
}

async function renderFontOptions() {
  const s = $('#font-select');
  const builtin = el('optgroup', { label: 'Built in' }, Object.entries(FONTS).map(([k, [label, stack]]) => {
    const o = el('option', { value: k, text: label });
    if (stack) o.style.fontFamily = stack;
    return o;
  }));
  const names = (await idbKeys('fonts')).filter((n) => typeof n === 'string').sort((a, b) => a.localeCompare(b));
  s.replaceChildren(builtin);
  if (names.length) {
    s.append(el('optgroup', { label: 'Uploaded' }, names.map((n) => {
      const o = el('option', { value: 'u:' + n, text: n });
      if (userFonts.has(n)) o.style.fontFamily = userFamily(n);
      return o;
    })));
  }
}

async function uploadFont(f) {
  if (f.size > FONT_MAX) return toast('Font files are limited to 10 MB', true);
  const name = f.name.replace(/\.(woff2?|ttf|otf)$/i, '').replace(/[^\p{L}\p{N} ._-]+/gu, ' ').replace(/\s+/g, ' ').trim().slice(0, 60) || 'Custom font';
  const buf = await f.arrayBuffer();
  let face;
  try {
    face = new FontFace('LE ' + name, buf.slice(0));
    await face.load();
  } catch { return toast('This file is not a font the browser can read', true); }
  const old = userFonts.get(name);
  if (old) document.fonts.delete(old);
  document.fonts.add(face);
  userFonts.set(name, face);
  if (!await idbPut('fonts', name, buf)) toast('The font is applied but could not be saved for next time', true);
  LS.set('font', 'u:' + name);
  await renderFontOptions();
  await applyFont();
}

async function removeFont() {
  const sel = LS.get('font', 'default');
  if (typeof sel !== 'string' || !sel.startsWith('u:')) return;
  const name = sel.slice(2);
  if (!confirm(`Remove the uploaded font "${name}"?`)) return;
  await idbDel('fonts', name);
  const face = userFonts.get(name);
  if (face) { document.fonts.delete(face); userFonts.delete(name); }
  LS.set('font', 'default');
  await renderFontOptions();
  await applyFont();
}

function bindFonts() {
  renderFontOptions().then(applyFont);
  $('#font-select').addEventListener('change', (e) => { LS.set('font', e.target.value); applyFont(); });
  $('#font-upload').addEventListener('click', () => $('#font-file').click());
  $('#font-file').addEventListener('change', (e) => {
    const f = e.target.files[0];
    e.target.value = '';
    if (f) uploadFont(f);
  });
  $('#font-remove').addEventListener('click', removeFont);
}

// ---------- resizable list column ----------

const DEFAULT_LISTW = 440;
function setListWidth(w, save) {
  const max = window.innerWidth / (zoomLevel() / 100) - 380;
  w = Math.round(Math.max(300, Math.min(w, max)));
  document.documentElement.style.setProperty('--listw', w + 'px');
  if (save) LS.set('listw', w);
  return w;
}
const listWidth = () => parseFloat(getComputedStyle(document.documentElement).getPropertyValue('--listw')) || DEFAULT_LISTW;
function fitListWidth() { setListWidth(LS.get('listw', DEFAULT_LISTW)); }

function bindResizer() {
  const r = $('#resizer');
  fitListWidth();
  window.addEventListener('resize', fitListWidth);
  r.addEventListener('pointerdown', (e) => {
    if (e.button !== 0) return;
    e.preventDefault();
    r.setPointerCapture(e.pointerId);
    const startX = e.clientX, startW = listWidth(), z = zoomLevel() / 100;
    r.classList.add('drag'); document.body.classList.add('resizing');
    const move = (ev) => setListWidth(startW + (ev.clientX - startX) / z);
    const up = (ev) => {
      setListWidth(startW + (ev.clientX - startX) / z, true);
      r.classList.remove('drag'); document.body.classList.remove('resizing');
      r.removeEventListener('pointermove', move); r.removeEventListener('pointerup', up); r.removeEventListener('pointercancel', up);
    };
    r.addEventListener('pointermove', move);
    r.addEventListener('pointerup', up);
    r.addEventListener('pointercancel', up);
  });
  r.addEventListener('dblclick', () => setListWidth(DEFAULT_LISTW, true));
  r.addEventListener('keydown', (e) => {
    const d = { ArrowLeft: -16, ArrowRight: 16 }[e.key];
    if (d) { e.preventDefault(); e.stopPropagation(); setListWidth(listWidth() + d, true); }
  });
}

function bindSettings() {
  $('#btn-settings').addEventListener('click', (e) => togglePop($('#pop-settings'), e.currentTarget));
  $('#theme-radios').addEventListener('change', (e) => { LS.set('theme', e.target.value); applyTheme(); });
  for (const s of document.querySelectorAll('.swatch')) {
    s.style.setProperty('--a1', PALETTES[s.dataset.palette]);
    s.title = s.getAttribute('aria-label');
    s.addEventListener('click', () => { LS.set('palette', s.dataset.palette); applyTheme(); });
  }
  $('#opt-html').addEventListener('change', (e) => {
    S.html = e.target.checked;
    bodies = bodies.filter((b) => b.c.isConnected);
    for (const b of bodies) renderBody(b.m, b.c);
  });
  $('#zoom-in').addEventListener('click', () => setZoom(zoomLevel() + 2));
  $('#zoom-out').addEventListener('click', () => setZoom(zoomLevel() - 2));
  $('#zoom-val').addEventListener('click', () => setZoom(ZOOM));
  bindFonts();
  const ti = $('#title-input');
  ti.value = LS.get('title', '');
  ti.addEventListener('input', () => { LS.set('title', ti.value.trim()); applyTitle(); });
  $('#btn-forget').addEventListener('click', async () => {
    LS.set('pw', '');
    try { await api('/api/lock', {}, true); } catch { /* offline: nothing to revoke */ }
    clearToken(); location.reload();
  });
  const optFold = $('#opt-fold');
  optFold.checked = LS.get('foldquote', false);
  optFold.addEventListener('change', () => LS.set('foldquote', optFold.checked));
  const optNotify = $('#opt-notify'), optDot = $('#opt-dot');
  optNotify.checked = LS.get('notify', false) && 'Notification' in window && Notification.permission === 'granted';
  optDot.checked = LS.get('dot', true);
  optDot.addEventListener('change', () => { LS.set('dot', optDot.checked); if (!optDot.checked) setDot(false); });
  optNotify.addEventListener('change', async () => {
    if (!optNotify.checked) { LS.set('notify', false); return; }
    if (!('Notification' in window)) { optNotify.checked = false; toast('Notifications are not supported by this browser', true); return; }
    const perm = Notification.permission === 'granted' ? 'granted' : await Notification.requestPermission();
    if (perm !== 'granted') { optNotify.checked = false; toast('Notifications are blocked in the browser settings', true); return; }
    LS.set('notify', true);
  });
}

// ---------- unlock ----------

// Called by api() on 401: try the saved instance password, else show the unlock screen.
// Resolves once a session token was obtained.
async function unlock() {
  const saved = LS.get('pw', '');
  if (saved) {
    const err = await unlockWith(saved);
    if (!err) return;
    if (err !== 'wrong instance password') { if (err !== 'Cannot reach lightemails') toast(err, true); }
    else LS.set('pw', '');
  }
  const lock = $('#lock'), form = $('#lock-form'), pw = $('#lock-pw'), msg = $('#lock-err'), b = $('#lock-btn');
  lock.hidden = false; msg.hidden = true; pw.value = '';
  pw.focus();
  return new Promise((resolve) => {
    form.onsubmit = async (e) => {
      e.preventDefault();
      b.disabled = true; b.textContent = 'Unlocking…';
      const err = await unlockWith(pw.value);
      b.disabled = false; b.textContent = 'Unlock';
      if (err) { msg.textContent = err; msg.hidden = false; pw.select(); return; }
      if ($('#lock-remember').checked) LS.set('pw', pw.value);
      pw.value = ''; lock.hidden = true; form.onsubmit = null;
      resolve();
    };
  });
}
setUnlocker(unlock);

// ---------- favicon dot & notifications ----------

let dotOn = false;
function setDot(on) {
  const link = $('#favicon');
  if (on && !LS.get('dot', true)) on = false;
  if (on === dotOn) return;
  dotOn = on;
  if (!on) { link.href = '/icon.svg'; return; }
  const img = new Image();
  img.onload = () => {
    if (!dotOn) return;
    const c = document.createElement('canvas');
    c.width = c.height = 64;
    const g = c.getContext('2d');
    g.drawImage(img, 0, 0, 64, 64);
    g.beginPath(); g.arc(49, 15, 13, 0, Math.PI * 2);
    g.fillStyle = '#e81123'; g.fill();
    g.lineWidth = 3; g.strokeStyle = '#fff'; g.stroke();
    link.href = c.toDataURL('image/png');
  };
  img.src = '/icon.svg';
}
function clearAlert() { if (pageActive()) setDot(false); }
document.addEventListener('visibilitychange', clearAlert);
window.addEventListener('focus', clearAlert);

function notify(rows) {
  if (!LS.get('notify', false) || !('Notification' in window) || Notification.permission !== 'granted') return;
  const opts = { icon: '/icon-192.png' };
  try {
    if (rows.length > 3) {
      const n = new Notification(`${rows.length} new emails`, { ...opts, tag: 'le-summary', body: rows.slice(0, 4).map((r) => addrName(r.from?.[0])).join(', ') });
      n.onclick = () => { window.focus(); n.close(); };
      return;
    }
    for (const r of rows) {
      const n = new Notification(addrName(r.from?.[0]) || 'New email', { ...opts, tag: 'le-' + r.key, body: r.subject || '(no subject)' });
      n.onclick = () => { window.focus(); n.close(); if (S.box === 'inbox' && !S.q && rowByKey(r.key)) openRow(r.key); };
    }
  } catch { /* some platforms only allow notifications from a service worker */ }
}

// ---------- folders & list ----------

function applyFolders() {
  for (const b of document.querySelectorAll('.folder')) {
    b.hidden = S.config.folders?.[b.dataset.box] === false || (b.dataset.box !== 'inbox' && !S.config.folders?.[b.dataset.box]);
    b.classList.toggle('active', b.dataset.box === S.box);
    b.setAttribute('aria-pressed', String(b.dataset.box === S.box));
  }
}

async function switchFolder(box) {
  if (box === S.box && !S.q) return;
  S.box = box; S.q = ''; S.sel = null;
  searchEl.value = ''; $('#search-clear').hidden = true;
  history.replaceState(history.state, '', '#' + box);
  applyFolders();
  if (!S.comp) showEmpty();
  listEl.scrollTop = 0;
  await loadList();
}

async function loadList({ keep = false } = {}) {
  const seq = ++S.listSeq;
  const { box, q } = S;
  $('#list-title').textContent = q ? 'Search results' : BOX_NAMES[box];
  if (!keep) listEl.replaceChildren(el('div', { class: 'list-msg', text: 'Loading…' }));
  let data, fromCache = false;
  try {
    data = await api(`/api/list?box=${enc(box)}${q ? '&q=' + enc(q) : ''}`);
  } catch (e) {
    if (e instanceof OfflineError && !q) { data = await offlineList(box); fromCache = true; }
    if (seq !== S.listSeq) return;
    if (!data) {
      if (keep) return;
      listEl.replaceChildren(el('div', { class: 'list-msg', text: e instanceof OfflineError ? (q ? 'Search is not available offline' : 'No saved emails for this folder') : e.message }));
      S.rows = []; S.cursor = null;
      return;
    }
  }
  if (seq !== S.listSeq) return;
  let rows = data.threads || [], cursor = data.cursor || null;
  if (keep && !fromCache && !S.fromCache && S.rows.length > S.firstPage) {
    // keep rows loaded via "Load more" beyond the first page
    const keys = new Set(rows.map((r) => r.key));
    const extra = S.rows.slice(S.firstPage).filter((r) => !keys.has(r.key));
    if (extra.length) { rows = rows.concat(extra); cursor = S.cursor; }
  }
  S.rows = rows; S.firstPage = (data.threads || []).length;
  S.cursor = cursor;
  S.fromCache = fromCache;
  renderList();
  if (!fromCache && !q) {
    idbPut('lists', box, data);
    if (box === 'inbox') prefetch();
  }
}

// The last list seen, continued with every cached conversation. The cursor is the
// rows not shown yet.
async function offlineList(box) {
  const last = await idbGet('lists', box);
  const rows = last?.threads || [];
  const shown = new Set(rows.map((r) => r.key));
  const older = (await cachedRows(box)).filter((r) => !shown.has(r.key));
  if (!last && !older.length) return null;
  const all = [...rows, ...older];
  return { threads: all.slice(0, 100), cursor: all.length > 100 ? all.slice(100) : null };
}

async function loadMore() {
  if (!S.cursor || S.loadingMore) return;
  if (S.fromCache) {
    S.rows.push(...S.cursor.splice(0, 100));
    if (!S.cursor.length) S.cursor = null;
    renderList();
    return;
  }
  const seq = S.listSeq;
  S.loadingMore = true;
  const b = $('.load-more', listEl);
  if (b) { b.disabled = true; b.textContent = 'Loading…'; }
  try {
    const d = await api(`/api/list?box=${enc(S.box)}${S.q ? '&q=' + enc(S.q) : ''}&cursor=${enc(S.cursor)}`);
    if (seq !== S.listSeq) return;
    for (const r of d.threads || []) {
      const old = rowByKey(r.key);
      if (old) old.uids = [...new Set([...old.uids, ...r.uids])];
      else S.rows.push(r);
    }
    S.cursor = d.cursor || null;
    renderList();
  } catch (e) {
    if (!(e instanceof OfflineError)) toast(e.message, true);
    if (b) { b.disabled = false; b.textContent = 'Load more'; }
  } finally { S.loadingMore = false; }
}

function renderList() {
  const top = listEl.scrollTop;
  const frag = document.createDocumentFragment();
  if (!S.rows.length) frag.append(el('div', { class: 'list-msg', text: S.q ? 'No results' : 'Nothing here' }));
  for (const r of S.rows) frag.append(rowEl(r));
  if (S.cursor) frag.append(el('button', { type: 'button', class: 'load-more', text: 'Load more', onclick: loadMore }));
  listEl.replaceChildren(frag);
  listEl.scrollTop = top;
}

function rowEl(r) {
  const outgoing = S.box === 'sent' || S.box === 'drafts';
  const who = (r.from || []).map(addrName).join('; ') || (outgoing ? '(no recipients)' : '(unknown sender)');
  const e = el('div', {
    class: 'row' + (r.unseen ? ' unseen' : '') + (r.key === S.sel ? ' selected' : ''),
    role: 'option', 'aria-selected': String(r.key === S.sel), 'data-key': r.key,
  },
  r.count > 1 && icon('caret', 'ico row-caret'),
  el('div', { class: 'row-l1' },
    (S.box === 'drafts' || r.draft) && el('span', { class: 'row-draft', text: '[Draft]' }),
    el('span', { class: 'row-from', text: who }),
    el('span', { class: 'row-icons' }, r.answered && icon('reply'), r.attachment && icon('clip'))),
  el('div', { class: 'row-l2' },
    el('span', { class: 'row-subj', text: r.subject || '(no subject)' }),
    el('span', { class: 'row-time', text: fmtListTime(r.date), title: fmtFull(r.date) })));
  return e;
}

function updateRow(r) {
  const old = listEl.querySelector(`.row[data-key="${CSS.escape(r.key)}"]`);
  if (old) old.replaceWith(rowEl(r));
}

function selectKey(key, scroll = true) {
  S.sel = key;
  for (const e of listEl.querySelectorAll('.row')) {
    const on = e.dataset.key === key;
    e.classList.toggle('selected', on);
    e.setAttribute('aria-selected', String(on));
    if (on && scroll) e.scrollIntoView({ block: 'nearest' });
  }
}

// Moving through the list opens each email, once the keys rest a moment (so
// that holding an arrow does not fetch every thread on the way). Not drafts,
// which open in the editor, nor while writing.
let moveTimer = 0;
function moveSel(d) {
  if (!S.rows.length) return;
  const i = S.rows.findIndex((r) => r.key === S.sel);
  const n = i < 0 ? 0 : Math.max(0, Math.min(S.rows.length - 1, i + d));
  const key = S.rows[n].key;
  selectKey(key);
  clearTimeout(moveTimer);
  if (S.box === 'drafts' || S.comp || key === S.open) return;
  moveTimer = setTimeout(() => { if (S.sel === key && !S.comp) openRow(key); }, 120);
}

// ---------- reading pane ----------

function showPane() {
  document.body.classList.add('pane-open');
  if (mobile.matches && !history.state?.pane) history.pushState({ pane: 1 }, '');
}
function hidePane() { document.body.classList.remove('pane-open'); }
function backBtn() {
  return el('button', { type: 'button', class: 'back', 'aria-label': 'Back to list', onclick: () => (history.state?.pane ? history.back() : hidePane()) }, icon('back', 'ico-l'));
}
window.addEventListener('popstate', () => { if (!history.state?.pane) hidePane(); });

function showEmpty() {
  S.open = null; S.thread = null;
  bodies = []; refreshHtmlToggle();
  paneEl.replaceChildren(el('div', { class: 'empty', text: 'Select an item to read' }));
  hidePane();
}
function paneMsg(text) { paneEl.replaceChildren(el('div', { class: 'reader' }, backBtn(), el('div', { class: 'pane-msg', text }))); }

async function openRow(key) {
  const r = rowByKey(key);
  if (!r) return;
  selectKey(key);
  if (S.box === 'drafts') return openDraft(r);
  if (!(await leaveComposer())) return;
  S.open = key; S.thread = null;
  showPane();
  // Cache first: if this thread was fetched before, show exactly that snapshot
  // instantly, then re-render only if the live version visibly differs.
  const snapKey = `thread:${S.box}:${r.uid}`;
  const snap = await idbGet('lists', snapKey);
  let snapMsgs = snap && await cachedMessages(snap.keys);
  let snapSubject = snap?.subject;
  if (!snapMsgs?.length) {
    // never opened: show what the background prefetch already saved
    snapMsgs = await cachedThread(r.key, S.box, r.uids);
    snapSubject = r.subject;
  }
  if (S.open !== key) return;
  let shown = null;
  if (snapMsgs?.length) {
    shown = { subject: snapSubject, messages: snapMsgs };
    S.thread = shown;
    renderThread(shown);
  } else {
    // keep the previous pane briefly; only say "Loading…" if it takes a while
    setTimeout(() => { if (S.open === key && !S.thread && !S.comp) paneMsg('Loading…'); }, 250);
  }
  let th = null;
  try {
    th = await api(`/api/thread?box=${enc(S.box)}&uid=${r.uid}`);
    await cacheMessages(th.messages);
    idbPut('lists', snapKey, { subject: th.subject, keys: th.messages.map((m) => `${m.box}:${m.uid}`) });
  } catch (e) {
    if (S.open !== key) return;
    if (!shown) {
      if (!(e instanceof OfflineError)) return paneMsg(e.message);
      const msgs = await cachedThread(r.key, S.box, r.uids); // offline, never fetched: best effort
      if (S.open !== key) return;
      if (msgs.length) th = { subject: msgs[0].subject || r.subject, messages: msgs };
    }
  }
  if (S.open !== key) return;
  if (th?.messages?.length) {
    const changed = !shown || threadSig(th) !== threadSig(shown);
    S.thread = th;
    if (changed && !S.comp) renderThread(th);
  } else if (!shown) return paneMsg('This conversation is not available offline.');
  if (r.unseen && !offlineNow()) {
    try {
      await api('/api/flags', { box: S.box, uids: r.uids, seen: true });
      r.unseen = false;
      updateRow(r);
      // keep the cached copies in sync so the next cache-first render folds the same way
      const th2 = S.thread;
      if (th2?.messages?.some((m) => !m.seen)) cacheMessages(th2.messages.map((m) => ({ ...m, seen: true })));
      checkStatus();
    } catch { /* ignore */ }
  }
}

// What visibly matters in a thread (ignores flags and cache bookkeeping).
const threadSig = (th) => (th.subject || '') + '|' + (th.messages || []).map((m) =>
  [m.messageId || m.box + ':' + m.uid, m.date, m.subject, m.text, m.html, m.draft, (m.attachments || []).map((a) => a.part + a.name).join()].join('\u0001')).join('\u0002');

function renderThread(th) {
  const msgs = th.messages || [];
  const wrap = el('div', { class: 'reader' }, backBtn(),
    el('h2', { class: 'subject', text: th.subject || msgs[0]?.subject || '(no subject)' }));
  bodies = [];
  msgs.forEach((m, i) => wrap.append(msgEl(m, i === 0 || !m.seen)));
  paneEl.replaceChildren(wrap);
  paneEl.scrollTop = 0;
  refreshHtmlToggle();
}

// Initials on a soft accent tint.
function avatar(a) {
  const name = (a?.name || (a?.addr || '?').split('@')[0]).replace(/["'()]/g, '').trim();
  const words = name.split(/[\s._-]+/).filter(Boolean);
  const first = (w) => (w ? Array.from(w)[0] : '');
  const ini = (first(words[0]) + (words.length > 1 ? first(words[words.length - 1]) : '')).toUpperCase() || '?';
  return el('div', { class: 'avatar', 'aria-hidden': 'true', text: ini });
}

const fromLine = (a, draft) => el('div', { class: 'msg-from', title: addrFull(a) },
  draft && el('span', { class: 'msg-draft', text: 'Draft' }),
  el('b', { text: a?.name || a?.addr || '(unknown sender)' }), a?.name && el('span', { class: 'addr', text: a.addr }));

function msgEl(m, expanded) {
  const art = el('article', { class: 'msg' });
  const render = (exp) => {
    art.className = 'msg ' + (exp ? 'expanded' : 'collapsed');
    art.replaceChildren(...(exp ? expandedParts(m) : collapsedParts(m)));
  };
  art.addEventListener('click', (e) => {
    if (String(getSelection() || '')) return; // selecting text never folds/unfolds
    if (art.classList.contains('collapsed')) render(true);
    else if (e.target.closest('.msg-head') && !e.target.closest('button, a, .menu, .msg-from, .msg-date, .msg-rcpt')) render(false);
  });
  render(expanded);
  return art;
}

function collapsedParts(m) {
  return [el('div', { class: 'msg-head' }, avatar(m.from),
    el('div', { class: 'msg-meta' },
      fromLine(m.from, m.draft),
      el('div', { class: 'msg-preview', text: m.preview || '' })),
    el('div', { class: 'msg-when', text: fmtShort(m.date), title: fmtFull(m.date) }))];
}

function rcptLine(label, list) {
  if (!list || !list.length) return null;
  const line = el('div', { class: 'msg-rcpt' }, el('span', { class: 'lbl', text: label + ':' }));
  list.forEach((a, i) => line.append(i ? '; ' : '', el('span', { class: 'who' },
    a.name ? [a.name, ' ', el('span', { class: 'addr', text: `<${a.addr}>` })] : a.addr)));
  return line;
}

function expandedParts(m) {
  const body = el('div', { class: 'msg-body' });
  renderBody(m, body);
  // attachments are download-only: fetched with the session token, saved as a file
  const atts = m.attachments?.length ? el('div', { class: 'atts' }, m.attachments.map((a) =>
    el('button', {
      type: 'button', class: 'att', title: 'Download ' + (a.name || 'attachment'),
      onclick: () => download(`/api/attachment?box=${enc(m.box)}&uid=${enc(String(m.uid))}&part=${enc(a.part)}`, a.name)
        .catch((e) => { if (!(e instanceof OfflineError)) toast(e.message, true); }),
    }, icon('clip'), el('span', { class: 'att-name', text: a.name || 'attachment' }), el('span', { class: 'att-size', text: fmtSize(a.size) })))) : null;
  return [el('div', { class: 'msg-head' }, avatar(m.from),
    el('div', { class: 'msg-meta' },
      fromLine(m.from, m.draft),
      el('div', { class: 'msg-date', text: fmtFull(m.date) }),
      rcptLine('To', m.to), rcptLine('Cc', m.cc)),
    m.draft ? editGroup(m) : replyGroup(m)), body, atts].filter(Boolean);
}

// A draft in a conversation is not mail you sent: it gets Edit instead of Reply all.
function editGroup(m) {
  return el('div', { class: 'reply-grp edit' },
    el('button', { type: 'button', class: 'reply-main', onclick: () => { closePops(); editDraft(m); } }, icon('edit'), 'Edit'));
}

function replyGroup(m) {
  const act = (mode) => () => { closePops(); compose(mode, m); };
  const menu = el('div', { class: 'menu', role: 'menu', hidden: true },
    el('button', { type: 'button', role: 'menuitem', onclick: act('replyall') }, icon('replyall'), 'Reply all'),
    el('button', { type: 'button', role: 'menuitem', onclick: act('reply') }, icon('reply'), 'Reply'),
    el('button', { type: 'button', role: 'menuitem', onclick: act('forward') }, icon('forward'), 'Forward'));
  const more = el('button', { type: 'button', class: 'reply-more', 'aria-label': 'More reply options', 'aria-haspopup': 'true', 'aria-expanded': 'false', onclick: (e) => { e.stopPropagation(); togglePop(menu, more); } }, icon('chev'));
  return el('div', { class: 'reply-grp' },
    el('button', { type: 'button', class: 'reply-main', onclick: act('replyall') }, icon('replyall'), 'Reply all'),
    more, menu);
}

// ---------- message bodies ----------

// HTML is never rendered unless the "HTML" toggle in the command bar is on.
// Every rendered body registers here so the toggle can re-render in place.
let bodies = [];
function renderBody(m, c) {
  if (!bodies.some((b) => b.c === c)) bodies.push({ m, c });
  c.replaceChildren(...(S.html && m.html ? [htmlFrame(m.html)] : textParts(m.text || '')));
}
function refreshHtmlToggle() {
  bodies = bodies.filter((b) => b.c.isConnected);
  const has = !!S.thread?.messages?.some((m) => m.html);
  $('#html-toggle').classList.toggle('na', !has);
}
function textParts(text) {
  const [main, quoted] = splitQuote(text.replace(/\s+$/, ''));
  const out = [el('div', { class: 'text' }, linkify(main))];
  if (quoted) {
    const q = el('div', { class: 'text quoted', hidden: true }, linkify(quoted));
    const b = el('button', { type: 'button', class: 'dots', title: 'Show quoted text', 'aria-label': 'Show quoted text', 'aria-expanded': 'false', text: '•••' });
    b.addEventListener('click', () => { q.hidden = !q.hidden; b.setAttribute('aria-expanded', String(!q.hidden)); });
    out.push(b, q);
  }
  return out;
}

const FRAME_HEAD = '<!doctype html><meta charset="utf-8">'
  + '<meta http-equiv="Content-Security-Policy" content="default-src \'none\'; img-src https: data:; style-src \'unsafe-inline\'; font-src data:">'
  + '<base target="_blank">'
  + '<style>html{background:#fff;color:#222;font:15px/1.45 "Segoe UI",system-ui,sans-serif;color-scheme:light}body{margin:0;overflow-wrap:break-word}img{max-width:100%;height:auto}</style>';

// Defense in depth on top of the sandbox: parse inertly (DOMParser runs no scripts and
// loads nothing) and drop elements that could navigate or re-base the frame.
function cleanHTML(html) {
  const doc = new DOMParser().parseFromString(html, 'text/html');
  for (const n of doc.querySelectorAll('meta, base, script, noscript, iframe, frame, frameset, object, embed, form, link[rel~="import"]')) n.remove();
  return doc.documentElement.outerHTML;
}

// HTML email in a sandbox WITHOUT allow-scripts; allow-same-origin only so we can measure height.
function htmlFrame(html) {
  const f = el('iframe', {
    class: 'html-frame', title: 'HTML message',
    sandbox: 'allow-same-origin allow-popups allow-popups-to-escape-sandbox',
    referrerpolicy: 'no-referrer',
  });
  const fit = () => {
    try {
      const de = f.contentDocument?.documentElement;
      if (de) f.style.height = de.scrollHeight + (de.scrollWidth > de.clientWidth ? 18 : 0) + 'px';
    } catch { /* ignore */ }
  };
  f.addEventListener('load', () => {
    fit();
    try { for (const img of f.contentDocument.images) if (!img.complete) img.addEventListener('load', fit); } catch { /* ignore */ }
    setTimeout(fit, 400);
  });
  f.srcdoc = FRAME_HEAD + cleanHTML(html);
  return f;
}

// ---------- composer ----------

const reSubj = (s, p, re) => (re.test((s || '').trim()) ? s : p + (s || ''));

// "Thu, Jan 1, 2026 at 9:00 AM": the form mail clients recognise in "On ... wrote:".
const quoteDate = (d) => (d.toLocaleDateString('en-US', { weekday: 'short', month: 'short', day: 'numeric', year: 'numeric' })
  + ' at ' + d.toLocaleTimeString('en-US', { hour: 'numeric', minute: '2-digit' })).replace(/\s/g, ' ');

function compose(mode, m) {
  if (!m) return openComposer({});
  const date = fmtFull(m.date);
  const text = (m.text || '').replace(/\s+$/, '');
  if (mode === 'forward') {
    return openComposer({
      subject: reSubj(m.subject, 'Fwd: ', /^(fwd?|tr):/i),
      quote: '---------- Forwarded message ---------\n'
        + `From: ${addrFull(m.from)}\nDate: ${date}\nSubject: ${m.subject || ''}\nTo: ${(m.to || []).map(addrFull).join(', ')}\n`
        + (m.cc?.length ? `Cc: ${m.cc.map(addrFull).join(', ')}\n` : '') + '\n' + text,
      atts: serverAtts(m),
    });
  }
  const seen = new Set([(S.config.email || '').toLowerCase()]);
  const take = (list) => (list || []).filter((a) => {
    const k = (a?.addr || '').toLowerCase();
    if (!k || seen.has(k)) return false;
    seen.add(k); return true;
  });
  const all = mode === 'replyall';
  const primary = m.replyTo?.length ? m.replyTo : [m.from];
  let to = take([...primary, ...(all ? m.to || [] : [])]);
  if (!to.length) to = take(m.to);
  const cc = all ? take(m.cc) : [];
  openComposer({
    to: addrList(to), cc: addrList(cc),
    subject: reSubj(m.subject, 'Re: ', /^re:/i),
    quote: `On ${quoteDate(new Date(m.date))} ${addrFull(m.from)} wrote:\n` + text.split('\n').map((l) => '> ' + l).join('\n'),
    inReplyTo: m.messageId || '',
    references: [...(m.references || []), m.messageId].filter(Boolean),
  });
}

// ---------- composer attachments ----------
// Uploaded files are read as base64 once and sent inline in the JSON; files that
// already live on the server (forwarded mail, a reopened draft) are referenced by
// box/uid/part and fetched by the backend.

const ATT_MAX = 25 << 20;
let attSeq = 0;
const serverAtts = (m) => (m.attachments || []).map((a) => ({
  id: ++attSeq, name: a.name || 'attachment', size: a.size || 0, type: a.type || '',
  src: { box: m.box, uid: m.uid, part: a.part }, ready: Promise.resolve(),
}));

const fileB64 = (f) => new Promise((res, rej) => {
  const r = new FileReader();
  r.onload = () => res(String(r.result).slice(String(r.result).indexOf(',') + 1));
  r.onerror = () => rej(r.error);
  r.readAsDataURL(f);
});

function addFiles(c, files) {
  let total = c.atts.reduce((n, a) => n + a.size, 0);
  for (const f of files) {
    if (total + f.size > ATT_MAX) { toast('Attachments are limited to 25 MB in total', true); break; }
    total += f.size;
    const a = { id: ++attSeq, name: f.name || 'attachment', size: f.size, type: f.type, file: f, b64: null };
    a.ready = fileB64(f).then((b) => { a.b64 = b; }, () => {
      c.atts = c.atts.filter((x) => x !== a);
      renderAtts(c);
      toast(`Could not read ${a.name}`, true);
    });
    c.atts.push(a);
  }
  renderAtts(c);
}

function downloadAtt(a) {
  if (a.file) {
    const url = URL.createObjectURL(a.file);
    const link = el('a', { href: url, download: a.name });
    document.body.append(link); link.click(); link.remove();
    setTimeout(() => URL.revokeObjectURL(url), 60000);
    return;
  }
  download(`/api/attachment?box=${enc(a.src.box)}&uid=${enc(String(a.src.uid))}&part=${enc(a.src.part)}`, a.name)
    .catch((e) => { if (!(e instanceof OfflineError)) toast(e.message, true); });
}

function renderAtts(c) {
  c.attsEl.replaceChildren(...c.atts.map((a) => el('div', { class: 'att comp-att', title: `${a.name} (${fmtSize(a.size)})` },
    el('button', { type: 'button', class: 'att-open', 'aria-label': 'Download ' + a.name, onclick: () => downloadAtt(a) },
      icon('clip'), el('span', { class: 'att-name', text: a.name })),
    el('button', {
      type: 'button', class: 'att-x', title: 'Remove attachment', 'aria-label': 'Remove ' + a.name,
      onclick: () => { c.atts = c.atts.filter((x) => x !== a); renderAtts(c); },
    }, icon('close')))));
  c.attsEl.hidden = !c.atts.length;
}

const dragHasFiles = (e) => [...(e.dataTransfer?.types || [])].includes('Files');
// A file dropped anywhere else must not make the browser navigate to it.
window.addEventListener('dragover', (e) => { if (dragHasFiles(e)) e.preventDefault(); });
window.addEventListener('drop', (e) => { if (dragHasFiles(e)) e.preventDefault(); });

function bindDrop(root, c) {
  let depth = 0;
  const off = () => { depth = 0; root.classList.remove('dropping'); };
  root.addEventListener('dragenter', (e) => {
    if (!dragHasFiles(e)) return;
    e.preventDefault();
    if (depth++ === 0) {
      // the hint covers the visible part of the pane, wherever it is scrolled
      root.style.setProperty('--drop-top', paneEl.scrollTop + 'px');
      root.style.setProperty('--drop-h', paneEl.clientHeight + 'px');
      root.classList.add('dropping');
    }
  });
  root.addEventListener('dragover', (e) => { if (!dragHasFiles(e)) return; e.preventDefault(); e.dataTransfer.dropEffect = 'copy'; });
  root.addEventListener('dragleave', (e) => { if (dragHasFiles(e) && --depth <= 0) off(); });
  root.addEventListener('drop', (e) => {
    if (!dragHasFiles(e)) return;
    e.preventDefault(); e.stopPropagation(); off();
    if (e.dataTransfer.files.length) addFiles(c, e.dataTransfer.files);
  });
}

async function openComposer(v) {
  if (!(await leaveComposer())) return;
  const field = (id, label, value, extra) => {
    const input = el('input', { type: 'text', id, value: value || '', autocomplete: 'off', spellcheck: 'false', 'aria-label': label, 'aria-autocomplete': 'list' });
    const row = el('div', { class: 'comp-row' }, el('label', { class: 'comp-lbl', for: id, text: label }), input, extra);
    attachAutocomplete(input, row);
    return [input, row];
  };
  loadContacts();
  const bccBtn = btn('Bcc', () => { bccRow.hidden = false; bccBtn.hidden = true; f.bcc.focus(); }, 'linkbtn comp-bcc');
  const [to, toRow] = field('c-to', 'To', v.to, bccBtn);
  const [cc, ccRow] = field('c-cc', 'Cc', v.cc);
  const [bcc, bccRow] = field('c-bcc', 'Bcc', v.bcc);
  bccRow.hidden = !v.bcc; bccBtn.hidden = !!v.bcc;
  const subject = el('input', { type: 'text', class: 'comp-subject', value: v.subject || '', placeholder: 'Add a subject', 'aria-label': 'Subject' });
  const text = el('textarea', { class: 'comp-text', 'aria-label': 'Message body', spellcheck: 'true' });
  text.value = v.text || '';
  // The editor grows with its content so "•••" sits right under the text.
  // Measuring collapses it for a moment, which clamps the pane's scroll
  // position: put it back, or every keystroke would make the view jump.
  const grow = () => {
    const top = paneEl.scrollTop;
    text.style.height = 'auto';
    text.style.height = text.scrollHeight + 'px';
    paneEl.scrollTop = top;
  };
  text.addEventListener('input', grow);
  const f = { to, cc, bcc, subject, text };
  // Quoted history stays out of the editor behind "•••" (it is still sent).
  // Clicking it moves the history into the editor; clicking again takes it
  // back out. While open, the button stays pinned at the bottom of the pane.
  const quoteB = v.quote ? el('button', { type: 'button', class: 'dots comp-quote', 'aria-expanded': 'false', text: '•••' }) : null;
  const setQuoteB = (open) => {
    const label = open ? 'Hide quoted text' : 'Show quoted text';
    quoteB.title = label; quoteB.setAttribute('aria-label', label); quoteB.setAttribute('aria-expanded', String(open));
  };
  quoteB && setQuoteB(false);
  quoteB?.addEventListener('click', () => {
    const c = S.comp;
    if (!c) return;
    const pos = text.selectionStart, top = paneEl.scrollTop; // the pane does not move
    if (c.quote) {
      text.value = text.value.replace(/\s+$/, '') + '\n\n' + c.quote;
      c.quote = '';
      setQuoteB(true);
      grow();
      text.focus({ preventScroll: true }); text.setSelectionRange(pos, pos);
      paneEl.scrollTop = top;
      return;
    }
    // fold back whatever history the editor now ends with, edited or not.
    // splitQuote wants text above the history, so a placeholder line goes first.
    let [main, quoted] = splitQuote('.\n' + text.value.replace(/\s+$/, ''));
    main = main.slice(2);
    if (!quoted) { setQuoteB(false); quoteB.hidden = true; return; } // history deleted by hand
    text.value = main;
    c.quote = quoted;
    setQuoteB(false);
    grow();
    text.focus({ preventScroll: true }); text.setSelectionRange(Math.min(pos, main.length), Math.min(pos, main.length));
    paneEl.scrollTop = top;
  });
  const sendB = btn('Send', () => sendComp('send'), 'btn primary needs-net');
  const draftB = btn('Save draft', () => sendComp('draft'), 'btn needs-net');
  const fileIn = el('input', { type: 'file', multiple: true, hidden: true });
  fileIn.addEventListener('change', () => { if (fileIn.files.length) addFiles(S.comp, fileIn.files); fileIn.value = ''; });
  const attachB = el('button', { type: 'button', class: 'comp-attach', title: 'Attach files', 'aria-label': 'Attach files', onclick: () => fileIn.click() }, icon('clip', 'ico-l'));
  const attsEl = el('div', { class: 'comp-atts', hidden: true });
  const root = el('div', { class: 'composer' },
    el('div', { class: 'comp-bar' }, backBtn(), sendB, draftB, btn('Discard', () => closeComposer('discard'), 'btn'), el('span', { class: 'comp-spacer' }), attachB, fileIn),
    toRow, ccRow, bccRow, subject, text, quoteB, attsEl);
  root.addEventListener('click', (e) => { if (e.target === root) text.focus(); }); // blank space below the text
  root.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) { e.preventDefault(); sendComp('send'); }
  });
  const snap = () => compBody(S.comp).text + '\0' + [to, cc, bcc, subject].map((x) => x.value).join('\0') + '\0' + S.comp.atts.map((a) => a.id).join();
  S.comp = { f, root, buttons: [sendB, draftB], initial: '', snap, quote: v.quote || '', draftUid: v.draftUid || 0, inReplyTo: v.inReplyTo || '', references: v.references || [], atts: v.atts || [], attsEl };
  S.comp.initial = snap();
  renderAtts(S.comp);
  bindDrop(root, S.comp);
  paneEl.replaceChildren(root);
  grow();
  paneEl.scrollTop = 0;
  showPane();
  if (!to.value) to.focus();
  else { text.focus(); text.setSelectionRange(0, 0); text.scrollTop = 0; }
}

const compDirty = () => S.comp && S.comp.snap() !== S.comp.initial;

// What gets sent / saved: the editor text plus the (possibly hidden) history.
const compBody = (c) => {
  const v = Object.fromEntries(Object.entries(c.f).map(([k, x]) => [k, x.value]));
  if (c.quote) v.text = v.text.replace(/\s+$/, '') + '\n\n' + c.quote;
  const attachments = c.atts.filter((a) => a.src || a.b64 != null)
    .map((a) => (a.src ? { name: a.name, type: a.type, src: a.src } : { name: a.name, type: a.type, data: a.b64 }));
  return { ...v, inReplyTo: c.inReplyTo, references: c.references, draftUid: c.draftUid, attachments, foldQuote: LS.get('foldquote', false) };
};
const attsReady = (c) => Promise.all(c.atts.map((a) => a.ready));

// Leaving the composer (opening another email, a new message, Esc): unsaved
// edits are kept as a draft. Returns false if the composer must stay open.
async function leaveComposer() {
  const c = S.comp;
  if (!c) return true;
  if (!compDirty()) { S.comp = null; return true; }
  if (offlineNow()) {
    if (!confirm('You are offline, so this message cannot be saved as a draft. Discard it?')) return false;
    S.comp = null; return true;
  }
  c.buttons.forEach((b) => { b.disabled = true; });
  try {
    await attsReady(c);
    await api('/api/draft', compBody(c));
  } catch (e) {
    c.buttons.forEach((b) => { b.disabled = false; });
    if (!(e instanceof OfflineError)) toast('Could not save the draft: ' + e.message, true);
    return false;
  }
  if (S.comp === c) S.comp = null;
  toast('Saved to Drafts');
  checkStatus();
  if (!S.q) loadList({ keep: true }); // drafts list, or the [Draft] tag on a conversation
  return true;
}

// mode: 'discard' (Discard button, confirms), 'save' (Esc: keep as draft), 'done' (after send/save)
async function closeComposer(mode) {
  if (!S.comp) return;
  if (mode === 'discard') {
    const c = S.comp;
    if (c.draftUid) {
      // an opened draft: Discard removes it from the Drafts folder too
      if (!confirm('Discard this draft? It will be deleted from Drafts.')) return;
      if (!offlineNow()) {
        c.buttons.forEach((b) => { b.disabled = true; });
        try {
          await api('/api/delete', { box: 'drafts', uids: [c.draftUid] });
        } catch (e) {
          c.buttons.forEach((b) => { b.disabled = false; });
          if (!(e instanceof OfflineError)) { toast('Could not delete the draft: ' + e.message, true); return; }
        }
        if (S.comp !== c) return;
        checkStatus();
        if (!S.q) loadList({ keep: true });
        S.comp = null;
        refreshOpenThread();
      }
    } else if (compDirty() && !confirm('Discard this message?')) return;
    S.comp = null;
  } else if (mode === 'save') {
    if (!(await leaveComposer())) return;
  } else S.comp = null;
  if (S.thread && S.open && rowByKey(S.open)) renderThread(S.thread);
  else showEmpty();
}

// Closing the tab with a dirty composer: best-effort draft save.
// keepalive requests are capped (~64 KB), so large uploaded files are left out.
window.addEventListener('pagehide', () => {
  if (!S.comp || !compDirty() || !navigator.onLine) return;
  const body = compBody(S.comp);
  if (JSON.stringify(body).length > 60000) body.attachments = body.attachments.filter((a) => a.src);
  beacon('/api/draft', body);
});

async function sendComp(kind) {
  const c = S.comp;
  if (!c) return;
  if (!navigator.onLine) return; // offline: buttons are dimmed, no toast
  c.buttons.forEach((b) => { b.disabled = true; });
  await attsReady(c);
  c.buttons.forEach((b) => { b.disabled = false; });
  if (S.comp !== c) return;
  const body = compBody(c);
  if (kind === 'send' && !(body.to + body.cc + body.bcc).trim()) return toast('Add at least one recipient', true);
  c.buttons.forEach((b) => { b.disabled = true; });
  if (kind === 'send') toast('Sending…');
  try {
    await api(kind === 'send' ? '/api/send' : '/api/draft', body);
  } catch (e) {
    if (!(e instanceof OfflineError)) toast(e.message, true);
    c.buttons.forEach((b) => { b.disabled = false; });
    return;
  }
  if (S.comp === c) closeComposer('done');
  if (kind === 'send') rememberRecipients([body.to, body.cc, body.bcc].join(','));
  refreshOpenThread();
  checkStatus();
  if (kind === 'draft') toast('Draft saved');
  if (!S.q) loadList({ keep: true });
}

async function openDraft(r) {
  if (S.comp && S.comp.draftUid === r.uid) return; // already editing this draft
  if (!(await leaveComposer())) return;
  S.open = r.key; S.thread = null;
  showPane();
  paneMsg('Loading…');
  let m = null;
  try {
    m = (await api(`/api/messages?box=drafts&uids=${r.uid}`)).messages?.[0];
  } catch (e) {
    if (!(e instanceof OfflineError)) return paneMsg(e.message);
    m = await idbGet('messages', `drafts:${r.uid}`);
  }
  if (S.open !== r.key) return;
  if (!m) return paneMsg('This draft is not available offline.');
  editDraft({ ...m, box: 'drafts', draftUid: m.uid });
}

function editDraft(m) {
  const [main, quote] = splitQuote((m.text || '').replace(/\s+$/, ''));
  return openComposer({
    to: addrList(m.to), cc: addrList(m.cc), bcc: addrList(m.bcc), subject: m.subject, text: main, quote,
    inReplyTo: m.inReplyTo, references: m.references,
    draftUid: m.draftUid || (m.box === 'drafts' ? m.uid : 0), atts: serverAtts(m),
  });
}

// After a send, save or discard from a conversation: show its current state
// (the draft gone, the sent reply in) instead of the snapshot from before.
async function refreshOpenThread() {
  if (!S.open || S.box === 'drafts' || S.comp || !S.thread) return;
  const r = rowByKey(S.open);
  if (!r) return;
  await idbDel('lists', `thread:${S.box}:${r.uid}`);
  if (S.open === r.key && !S.comp) openRow(r.key);
}

// ---------- address autocomplete ----------
// Contacts are derived locally: cached messages, loaded list rows, the open
// thread, and the people you sent to (kept in localStorage with a count).

let contacts = new Map(); // addr -> { addr, name, n }
const fold = (x) => (x || '').toLowerCase().normalize('NFD').replace(/\p{Diacritic}/gu, '');
const EMAIL_RE = /[^\s<>,;"]+@[^\s<>,;"]+\.[^\s<>,;"]+/g;

function addContact(map, a, w) {
  const addr = (a?.addr || '').trim().toLowerCase();
  if (!addr || !addr.includes('@') || addr === (S.config.email || '').toLowerCase()) return;
  if (/^(no-?reply|do-?not-?reply|mailer-daemon|notifications?)@/.test(addr)) return;
  const c = map.get(addr) || { addr, name: '', n: 0 };
  if (a.name && !c.name) c.name = a.name;
  c.n += w;
  map.set(addr, c);
}

async function loadContacts() {
  const map = new Map();
  for (const [addr, v] of Object.entries(LS.get('contacts', {}))) addContact(map, { addr, name: v.name }, 3 * v.n);
  const me = (S.config.email || '').toLowerCase();
  const fromMsg = (m) => {
    const mine = (m.from?.addr || '').toLowerCase() === me;
    addContact(map, m.from, 1);
    for (const a of [...(m.to || []), ...(m.cc || [])]) addContact(map, a, mine ? 2 : 0.5);
  };
  (S.thread?.messages || []).forEach(fromMsg);
  for (const r of S.rows) for (const a of r.from || []) addContact(map, a, 1);
  (await cachedHeads()).forEach(fromMsg);
  contacts = map;
}

function rememberRecipients(text) {
  const saved = LS.get('contacts', {});
  for (const addr of (text.match(EMAIL_RE) || []).map((x) => x.toLowerCase())) {
    const c = saved[addr] || { n: 0, name: contacts.get(addr)?.name || '' };
    c.n++; c.t = Date.now();
    saved[addr] = c;
  }
  const keep = Object.entries(saved).sort((a, b) => b[1].t - a[1].t).slice(0, 500);
  LS.set('contacts', Object.fromEntries(keep));
}

// Fuzzy score of query q against text s (both folded): prefix > word start >
// substring > in-order subsequence with few gaps. -1 = no match.
function fuzzyScore(q, s) {
  if (!s) return -1;
  const i = s.indexOf(q);
  if (i === 0) return 100;
  if (i > 0) return (/[\s.@_+-]/.test(s[i - 1]) ? 85 : 65) - Math.min(i, 20) * 0.5;
  // subsequence, anchored at a word start ("bbrt" -> "Bob BRandT", not "exAmpLe")
  let best = -1;
  for (let k = 0; k < s.length; k++) {
    if (s[k] !== q[0] || (k > 0 && !/[\s.@_+-]/.test(s[k - 1]))) continue;
    let pos = k, gaps = 0, ok = true;
    for (const ch of q.slice(1)) {
      const j = s.indexOf(ch, pos + 1);
      if (j < 0) { ok = false; break; }
      gaps += j - pos - 1;
      pos = j;
    }
    if (ok) best = Math.max(best, Math.max(1, 45 - gaps * 2));
  }
  return best;
}

function suggest(q, exclude) {
  q = fold(q.trim());
  if (!q) return [];
  const out = [];
  for (const c of contacts.values()) {
    if (exclude.has(c.addr)) continue;
    const sc = Math.max(fuzzyScore(q, c.addr), fuzzyScore(q, fold(c.name)));
    if (sc > 0) out.push([sc + Math.min(15, Math.log2(1 + c.n) * 4), c]);
  }
  return out.sort((a, b) => b[0] - a[0]).slice(0, 5).map((x) => x[1]);
}

function attachAutocomplete(input, row) {
  const list = el('div', { class: 'ac', role: 'listbox', hidden: true });
  row.append(list);
  let items = [], active = 0;
  const token = () => { // the address being typed: between the separators around the caret
    const v = input.value, caret = input.selectionStart ?? v.length;
    const start = Math.max(v.lastIndexOf(',', caret - 1), v.lastIndexOf(';', caret - 1)) + 1;
    let end = v.slice(caret).search(/[,;]/);
    end = end < 0 ? v.length : caret + end;
    return { start, end, text: v.slice(start, caret) };
  };
  const close = () => { list.hidden = true; items = []; };
  const pick = (c) => {
    const { start, end } = token();
    const v = input.value;
    const before = v.slice(0, start).replace(/\s*$/, ''), after = v.slice(end).replace(/^[,;\s]*/, '');
    const head = before ? before + ' ' : '';
    input.value = head + c.addr + ', ' + after;
    const caret = (head + c.addr + ', ').length;
    input.setSelectionRange(caret, caret);
    close();
    input.focus();
  };
  const render = () => {
    list.replaceChildren(...items.map((c, i) => el('div', {
      class: 'ac-item' + (i === active ? ' active' : ''), role: 'option', 'aria-selected': String(i === active),
      onmousedown: (e) => { e.preventDefault(); pick(c); },
    }, el('span', { class: 'ac-addr', text: c.addr }), c.name && el('span', { class: 'ac-name', text: c.name }))));
    list.hidden = !items.length;
  };
  const update = () => {
    const t = token();
    const exclude = new Set((input.value.match(EMAIL_RE) || []).map((x) => x.toLowerCase()));
    items = t.text.trim().length ? suggest(t.text, exclude) : [];
    active = 0;
    render();
  };
  input.addEventListener('input', update);
  input.addEventListener('blur', close);
  input.addEventListener('keydown', (e) => {
    if (list.hidden) return;
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault();
      active = (active + (e.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length;
      render();
    } else if (e.key === 'Enter' || e.key === 'Tab') {
      if (e.ctrlKey || e.metaKey) return; // Ctrl+Enter still sends
      e.preventDefault(); e.stopPropagation();
      pick(items[active]);
    } else if (e.key === 'Escape') {
      e.preventDefault(); e.stopPropagation();
      close();
    }
  });
}

// ---------- delete ----------

async function deleteSelected() {
  const r = rowByKey(S.sel);
  if (!r) return;
  if (!navigator.onLine) return; // offline: buttons are dimmed, no toast
  const what = r.count > 1 ? `these ${r.count} messages` : 'this message';
  const where = S.box === 'trash' || S.box === 'drafts' ? ' permanently' : '';
  if (!confirm(`Delete ${what}${where}?\n\n${r.subject || '(no subject)'}`)) return;
  try {
    await api('/api/delete', { box: S.box, uids: r.uids });
  } catch (e) {
    if (!(e instanceof OfflineError)) toast(e.message, true);
    return;
  }
  const i = S.rows.indexOf(r);
  if (i < 0) return;
  S.rows.splice(i, 1);
  if (i < S.firstPage) S.firstPage--;
  const next = S.rows[i] || S.rows[i - 1];
  S.sel = next?.key || null;
  if (S.comp?.draftUid && r.uids.includes(S.comp.draftUid)) S.comp = null;
  if (S.open === r.key && !S.comp) showEmpty();
  renderList();
  if (S.sel) selectKey(S.sel);
  checkStatus();
}

// ---------- polling, prefetch ----------

// Red dot on folder buttons: unread mail in Inbox/Spam, anything in Drafts.
function applyFolderDots(f) {
  const on = { inbox: f.inbox?.unseen > 0, spam: f.spam?.unseen > 0, drafts: f.drafts?.messages > 0 };
  for (const b of document.querySelectorAll('.folder')) {
    const dot = !!on[b.dataset.box];
    b.classList.toggle('has-dot', dot);
    const n = b.dataset.box === 'drafts' ? f.drafts?.messages : f[b.dataset.box]?.unseen;
    b.title = dot ? (b.dataset.box === 'drafts' ? `${n} draft${n > 1 ? 's' : ''}` : `${n} unread`) : '';
  }
}

let statusBusy = false;
let statusAgain = false;
async function checkStatus() {
  if (statusBusy) { statusAgain = true; return; } // re-run once the current check ends
  statusBusy = true;
  try {
    const st = await api('/api/status');
    const prev = S.status;
    S.status = st;
    setTitle(st.unseen);
    applyFolderDots(st.folders || {});
    if (prev && (st.uidNext > prev.uidNext || st.uidValidity !== prev.uidValidity)) {
      let rows = null;
      if (S.box === 'inbox' && !S.q) {
        await loadList({ keep: true });
        rows = S.rows;
      } else {
        try {
          const d = await api('/api/list?box=inbox');
          idbPut('lists', 'inbox', d);
          rows = d.threads || [];
          prefetch();
        } catch { /* ignore */ }
      }
      if (rows && st.uidValidity === prev.uidValidity && !pageActive()) {
        const fresh = rows.filter((r) => r.unseen && Math.max(...r.uids) >= prev.uidNext);
        if (fresh.length) { setDot(true); notify(fresh); }
      }
    }
  } catch { /* offline: banner handled by api() */ } finally {
    statusBusy = false;
    if (statusAgain) { statusAgain = false; checkStatus(); }
  }
}

// Keeps the latest emails (text and HTML, no attachments) in the browser. The first
// run downloads thousands, newest first; new mail restarts it so it comes first.
let prefetching = false;
let prefetchAgain = false;
async function prefetch() {
  if (prefetching) { prefetchAgain = true; return; }
  prefetching = true;
  const run = async (lock) => {
    if (!lock) return; // another tab is at it
    do {
      prefetchAgain = false;
      const { keys, unseen } = await api(`/api/recent?n=${CACHE_MSGS}`);
      const missing = (await syncCache(keys, unseen)).map((k) => k.split(':'));
      let failed = 0; // in a row: one unreadable email must not block the rest
      while (missing.length && !prefetchAgain) {
        const box = missing[0][0];
        let n = 1;
        while (n < 25 && missing[n]?.[0] === box) n++;
        const uids = missing.splice(0, n).map((k) => k[1]);
        let d;
        try {
          d = await api(`/api/messages?box=${enc(box)}&uids=${uids.join(',')}`);
          failed = 0;
        } catch (e) {
          if (++failed >= 3) throw e;
          continue;
        }
        if (!await cacheMessages(d.messages)) return; // storage full or blocked
      }
    } while (prefetchAgain);
  };
  try {
    await navigator.locks.request('le-prefetch', { ifAvailable: true }, run);
  } catch { /* best effort */ } finally { prefetching = false; }
}

// ---------- keyboard & bindings ----------

function replyAllCurrent() {
  const m = S.thread?.messages?.[0];
  if (m && !S.comp) compose('replyall', m);
}

function newMail() { compose('new'); }

document.addEventListener('keydown', (e) => {
  const t = e.target;
  const typing = t instanceof Element && t.closest('input, textarea, select, [contenteditable]');
  if (e.key === 'Escape') {
    if (closePops()) return;
    if (S.comp) { e.preventDefault(); closeComposer('save'); return; }
    if (typing && t !== searchEl) { t.blur(); return; }
    if (mobile.matches && document.body.classList.contains('pane-open')) { history.state?.pane ? history.back() : hidePane(); return; }
    // back to the inbox, without a search
    searchEl.blur();
    if (S.q || S.box !== 'inbox') switchFolder('inbox');
    else { searchEl.value = ''; $('#search-clear').hidden = true; }
    return;
  }
  // Ctrl+R: reply all instead of reloading the page, when an email is open
  if (e.ctrlKey && !e.shiftKey && !e.altKey && !e.metaKey && e.key.toLowerCase() === 'r' && S.thread?.messages?.length && !S.comp) {
    e.preventDefault();
    replyAllCurrent();
    return;
  }
  if (typing || e.ctrlKey || e.metaKey || e.altKey) return;
  const inPane = paneEl.contains(t);
  switch (e.key) {
    case 'ArrowDown': if (inPane) return; moveSel(1); break;
    case 'ArrowUp': if (inPane) return; moveSel(-1); break;
    case 'j': moveSel(1); break;
    case 'k': moveSel(-1); break;
    case 'Enter':
      if (!S.sel || /^(BUTTON|A)$/.test(t.tagName) || inPane) return;
      openRow(S.sel); break;
    case 'Delete': deleteSelected(); break;
    case 'r': replyAllCurrent(); break;
    case 'n': newMail(); break;
    case '/': searchEl.focus(); searchEl.select(); break;
    default: return;
  }
  e.preventDefault();
});

function clearSearch() {
  searchEl.value = '';
  $('#search-clear').hidden = true;
  if (!S.q) return;
  S.q = ''; S.sel = null;
  listEl.scrollTop = 0;
  loadList();
}

function bindUI() {
  bindSettings();
  listEl.addEventListener('click', (e) => {
    const row = e.target.closest('.row');
    if (row) openRow(row.dataset.key);
  });
  listEl.addEventListener('scroll', () => {
    if (S.cursor && listEl.scrollTop + listEl.clientHeight > listEl.scrollHeight - 300) loadMore();
  }, { passive: true });
  $('#btn-new').addEventListener('click', newMail);
  $('#btn-delete').addEventListener('click', deleteSelected);
  for (const b of document.querySelectorAll('.folder')) b.addEventListener('click', () => switchFolder(b.dataset.box));
  $('#search-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const q = searchEl.value.trim();
    if (!q) return clearSearch();
    S.q = q; S.sel = null;
    $('#search-clear').hidden = false;
    listEl.scrollTop = 0;
    // leave the box so that the arrows move through the results, and open the first
    if (!mobile.matches) searchEl.blur();
    await loadList();
    if (!mobile.matches && !S.comp && S.q === q && S.rows.length && !S.sel) openRow(S.rows[0].key);
  });
  searchEl.addEventListener('input', () => { $('#search-clear').hidden = !searchEl.value && !S.q; });
  $('#search-clear').addEventListener('click', clearSearch);
  window.addEventListener('online', () => { checkStatus(); if (S.fromCache) loadList({ keep: true }); });
  window.addEventListener('offline', () => setOffline(true));
}

async function init() {
  applyTheme();
  applyTitle();
  bindResizer();
  bindUI();
  if ('serviceWorker' in navigator) navigator.serviceWorker.register('/sw.js').catch(() => {});
  try {
    S.config = await api('/api/config');
    LS.set('config', S.config);
  } catch {
    S.config = LS.get('config', S.config);
  }
  const h = location.hash.slice(1);
  if (FOLDERS.includes(h) && S.config.folders?.[h]) S.box = h;
  applyFolders();
  showEmpty();
  await loadList();
  checkStatus();
  new Worker('/tick.js').onmessage = checkStatus; // every 30 s
}

init();
