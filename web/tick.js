// Poll timer. Browsers slow page timers down to one per minute in background
// tabs; timers in a worker keep their pace.
setInterval(() => postMessage(0), 30000);
