package httpapi

const fallbackDashboardHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8" />
<meta name="viewport" content="width=device-width,initial-scale=1" />
<title>Kazusa Go — World Sandbox</title>
<style>
  body { font-family: system-ui, sans-serif; background: #0f1117; color: #e5e7eb; margin: 0; padding: 20px; }
  .wrap { max-width: 980px; margin: 0 auto; display: grid; gap: 16px; }
  .card { background: #181c25; border: 1px solid #2b3242; border-radius: 10px; padding: 16px; }
  .row { display: flex; gap: 12px; flex-wrap: wrap; align-items: center; }
  .pill { background: #232a38; padding: 4px 10px; border-radius: 999px; font-size: 13px; }
  button, input { background: #232a38; color: #e5e7eb; border: 1px solid #374151; border-radius: 6px; padding: 6px 10px; }
  button { cursor: pointer; }
  pre { background: #0b0d12; padding: 10px; border-radius: 8px; overflow: auto; max-height: 240px; font-size: 12px; }
</style>
</head>
<body>
<div class="wrap">
  <div class="card row" style="justify-content:space-between">
    <div>
      <h2 style="margin:0">Kazusa Go Runtime</h2>
      <small style="color:#9ca3af">Pure Go backend (&lt;259 MB RAM target)</small>
    </div>
    <div class="row">
      <span class="pill" id="mem">RAM: ...</span>
      <span class="pill" id="clock">Clock: ...</span>
      <button onclick="toggleClock()">Play / Pause</button>
    </div>
  </div>
  <div class="card">
    <h3 style="margin-top:0">Characters &amp; Places</h3>
    <div id="entities">Loading...</div>
  </div>
  <div class="card">
    <h3 style="margin-top:0">Live Events (SSE)</h3>
    <pre id="events"></pre>
  </div>
</div>
<script>
let running = true;
async function refresh() {
  const [h, w, c, p] = await Promise.all([
    fetch('/healthz').then(r => r.json()),
    fetch('/api/world').then(r => r.json()),
    fetch('/api/characters').then(r => r.json()),
    fetch('/api/places').then(r => r.json()),
  ]);
  running = w.running;
  document.getElementById('mem').textContent =
    'Alloc ' + h.allocMB.toFixed(2) + ' MB / Sys ' + h.sysMB.toFixed(1) + ' MB';
  document.getElementById('clock').textContent =
    (w.running ? 'RUNNING' : 'PAUSED') + ' | simTime=' + w.simTime;
  const chars = (c.characters || []).map(x => x.name + ' @ ' + x.location + ' (' + x.mood + ')').join(', ');
  const places = (p.places || []).map(x => x.name + ' [' + x.id + ']').join(', ');
  document.getElementById('entities').innerHTML =
    '<p><b>Places:</b> ' + (places || '-') + '</p><p><b>Characters:</b> ' + (chars || '-') + '</p>';
}
async function toggleClock() {
  await fetch('/api/clock', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ running: !running }) });
  refresh();
}
const es = new EventSource('/api/events');
es.onmessage = (e) => {
  const el = document.getElementById('events');
  el.textContent = e.data + '\n' + el.textContent.slice(0, 4000);
};
refresh();
setInterval(refresh, 5000);
</script>
</body>
</html>`
