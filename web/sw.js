// Service worker: app shell only. /api/* is never intercepted or cached (app.js keeps
// offline data in IndexedDB). Network-first so updates apply immediately when online.
const CACHE = 'le-shell-v40';
const SHELL = ['/', '/index.html', '/style.css', '/app.js', '/lib.js', '/tick.js', '/manifest.webmanifest', '/icon.svg', '/icon-192.png', '/icon-512.png'];

self.addEventListener('install', (e) => {
  e.waitUntil(caches.open(CACHE).then((c) => Promise.all(SHELL.map((u) => c.add(u).catch(() => {})))).then(() => self.skipWaiting()));
});

self.addEventListener('activate', (e) => {
  e.waitUntil(caches.keys()
    .then((keys) => Promise.all(keys.filter((k) => k !== CACHE).map((k) => caches.delete(k))))
    .then(() => self.clients.claim()));
});

self.addEventListener('fetch', (e) => {
  const req = e.request;
  const url = new URL(req.url);
  if (req.method !== 'GET' || url.origin !== self.location.origin || url.pathname.startsWith('/api/')) return;
  const nav = req.mode === 'navigate';
  if (!nav && !SHELL.includes(url.pathname)) return;
  const key = nav ? '/' : url.pathname;
  e.respondWith(fetch(req).then((res) => {
    if (res.ok && !res.redirected && res.type === 'basic') {
      const copy = res.clone();
      caches.open(CACHE).then((c) => c.put(key, copy));
    }
    return res;
  }).catch(() => caches.match(key).then((r) => r || (nav && caches.match('/index.html'))).then((r) => r || Response.error())));
});
