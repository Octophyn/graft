(() => {
'use strict';
const params = new URLSearchParams(location.search);
if (params.get('token')) sessionStorage.setItem('graft-token', params.get('token'));
const token = sessionStorage.getItem('graft-token');
const $ = (s, el = document) => el.querySelector(s);
const esc = s => String(s ?? '').replace(/[&<>"]/g, c => ({'&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;'}[c]));
const api = async (path) => {
  const r = await fetch(path, token ? {headers: {Authorization: 'Bearer ' + token}} : {});
  if (!r.ok) throw new Error(path + ' answered ' + r.status);
  return (await r.json()).data; // every JSON answer is an envelope: the value is its data
};
const ms = v => v < 1 ? v.toFixed(2) + ' ms' : v < 100 ? v.toFixed(1) + ' ms' : v < 1000 ? Math.round(v) + ' ms' : (v / 1000).toFixed(2) + ' s';
const clock = t => new Date(t).toTimeString().slice(0, 8) + '.' + String(new Date(t).getMilliseconds()).padStart(3, '0');
const stClass = s => 's' + String(s)[0];
const SLOW_SQL = 50; // ms

// ---- state, kept across tabs and polls
const state = {requests: [], queries: [], calls: [], after: {requests: 0, queries: 0, calls: 0}, cleared: {requests: 0, queries: 0, calls: 0}, selected: null, filter: '', tab: 'requests'};

async function poll() {
  for (const kind of ['requests', 'queries', 'calls']) {
    try {
      const fresh = await api(`/_graft/${kind}?after=${state.after[kind]}`);
      if (fresh.length) {
        state.after[kind] = fresh[0].id;
        state[kind] = fresh.concat(state[kind]).slice(0, 500);
      }
    } catch (e) { /* the app may be restarting: keep what we have */ }
  }
  try {
    const h = await fetch('/readyz');
    const el = $('#health');
    el.textContent = h.ok ? 'ready' : 'not ready';
    el.className = 'chip ' + (h.ok ? 'ok' : 'bad');
  } catch (e) { $('#health').textContent = 'restarting...'; $('#health').className = 'chip warn'; }
  renderCounts();
  if (['requests', 'queries', 'calls'].includes(state.tab)) render();
}

const normalise = q => q.replace(/'[^']*'/g, '?').replace(/\b\d+\b/g, '?').replace(/\s+/g, ' ').trim();
const visible = kind => state[kind].filter(e => e.id > state.cleared[kind]);

// ---- views
const tabs = [
  ['requests', 'Requests'], ['queries', 'Queries'], ['calls', 'Outbound & jobs'],
  ['routes', 'Routes'], ['beans', 'Beans'], ['config', 'Config'], ['loggers', 'Logging'], ['info', 'Info'],
];
function renderTabs() {
  $('#tabs').innerHTML = tabs.map(([id, label]) =>
    `<button data-tab="${id}" class="${state.tab === id ? 'active' : ''}">${label}<span class="n" id="n-${id}"></span></button>`).join('');
  $('#tabs').onclick = e => { const b = e.target.closest('button'); if (b) { state.tab = b.dataset.tab; state.selected = null; location.hash = b.dataset.tab; renderTabs(); renderCounts(); render(); } };
}
function renderCounts() {
  for (const k of ['requests', 'queries', 'calls']) { const el = $('#n-' + k); if (el) el.textContent = visible(k).length; }
}

function toolbar(kind, extra = '') {
  return `<div class="toolbar"><input type="search" id="filter" placeholder="filter..." value="${esc(state.filter)}">${extra}
    <button class="btn sec" id="clear">Clear</button><span class="muted">${visible(kind).length} shown, newest first, refreshed every second</span></div>`;
}
function bindToolbar(kind) {
  const f = $('#filter');
  if (f) f.oninput = () => { state.filter = f.value; render(true); };
  const c = $('#clear');
  if (c) c.onclick = () => { state.cleared[kind] = state.after[kind]; render(); renderCounts(); };
}

function viewRequests() {
  const q = state.filter.toLowerCase();
  const rows = visible('requests').filter(r => !q || (r.method + ' ' + r.path + ' ' + r.status + ' ' + r.route).toLowerCase().includes(q));
  const max = Math.max(1, ...rows.map(r => r.duration_ms));
  let html = toolbar('requests');
  if (!rows.length) return html + '<div class="empty">No requests yet. Call your API and they appear here.</div>';
  html += '<table><tr><th>Time</th><th></th><th>Path</th><th>Status</th><th>Time taken</th><th>SQL</th><th></th></tr>';
  for (const r of rows.slice(0, 200)) {
    const sql = state.queries.filter(x => x.request_id && x.request_id === r.request_id);
    const sqlMs = sql.reduce((a, x) => a + x.duration_ms, 0);
    html += `<tr class="row" data-id="${r.id}"><td class="mono muted">${clock(r.time)}</td><td><span class="m ${r.method}">${r.method}</span></td>
      <td class="mono">${esc(r.path)} <span class="muted">${r.route !== r.path ? esc(r.route) : ''}</span></td>
      <td class="${stClass(r.status)} mono">${r.status}</td>
      <td><div class="mono">${ms(r.duration_ms)}</div><div class="bar" style="width:${Math.max(2, 120 * r.duration_ms / max)}px"></div></td>
      <td class="mono ${sqlMs > SLOW_SQL ? 'slow' : 'muted'}">${sql.length ? sql.length + ' / ' + ms(sqlMs) : ''}</td>
      <td>${nPlusOne(sql) ? '<span class="chip warn" title="the same query ran many times in one request">N+1?</span>' : ''}</td></tr>`;
  }
  return html + '</table>';
}
function nPlusOne(sql) {
  const seen = {};
  for (const s of sql) { const k = normalise(s.query || s.name); seen[k] = (seen[k] || 0) + 1; if (seen[k] >= 5) return true; }
  return false;
}
function detail(id) {
  const r = state.requests.find(x => x.id === id);
  if (!r) return '';
  const sql = state.queries.filter(x => x.request_id && x.request_id === r.request_id).reverse();
  const calls = state.calls.filter(x => x.request_id && x.request_id === r.request_id).reverse();
  const total = sql.reduce((a, x) => a + x.duration_ms, 0);
  let h = `<div class="panel"><b><span class="m ${r.method}">${r.method}</span> ${esc(r.path)}</b> <span class="${stClass(r.status)}">${r.status}</span> in ${ms(r.duration_ms)}
    <div class="kv" style="margin-top:8px"><div>Route</div><div class="mono">${esc(r.route)}</div><div>Request id</div><div class="mono">${esc(r.request_id)}</div>
    ${r.trace_id ? `<div>Trace id</div><div class="mono">${esc(r.trace_id)}</div>` : ''}<div>Response</div><div>${r.bytes} bytes</div></div>`;
  if (nPlusOne(sql)) h += '<div class="warnbox">The same query ran 5 or more times in this request: look for a query inside a loop (N+1).</div>';
  if (sql.length) {
    h += `<h2>SQL (${sql.length} statements, ${ms(total)})</h2><table>` + sql.map(s =>
      `<tr><td class="mono ${s.duration_ms > SLOW_SQL ? 'slow' : ''}" style="width:90px">${ms(s.duration_ms)}</td><td class="mono">${esc(s.query || s.name)}${s.error ? `<div class="err">${esc(s.error)}</div>` : ''}</td></tr>`).join('') + '</table>';
  }
  if (calls.length) {
    h += `<h2>Outbound calls and jobs (${calls.length})</h2><table>` + calls.map(c =>
      `<tr><td class="mono" style="width:90px">${ms(c.duration_ms)}</td><td><span class="chip">${esc(c.kind)}</span> ${esc(c.name)}${c.error ? `<div class="err">${esc(c.error)}</div>` : ''}</td></tr>`).join('') + '</table>';
  }
  if (!sql.length && !calls.length) h += '<p class="muted">No SQL or outbound calls recorded for this request.</p>';
  return h + '</div>';
}

function viewQueries() {
  const q = state.filter.toLowerCase();
  const rows = visible('queries').filter(r => !q || ((r.query || r.name) + ' ' + (r.request_id || '')).toLowerCase().includes(q));
  let html = toolbar('queries');
  if (!rows.length) return html + '<div class="empty">No queries yet.</div>';
  const groups = {};
  for (const r of rows) { const k = normalise(r.query || r.name); (groups[k] ||= {n: 0, total: 0, max: 0}); const g = groups[k]; g.n++; g.total += r.duration_ms; g.max = Math.max(g.max, r.duration_ms); }
  const top = Object.entries(groups).sort((a, b) => b[1].total - a[1].total).slice(0, 5);
  html += '<h2>Where the time goes</h2><table><tr><th>Query</th><th>Runs</th><th>Total</th><th>Slowest</th></tr>' + top.map(([k, g]) =>
    `<tr><td class="mono">${esc(k.slice(0, 160))}</td><td>${g.n}</td><td class="mono">${ms(g.total)}</td><td class="mono ${g.max > SLOW_SQL ? 'slow' : ''}">${ms(g.max)}</td></tr>`).join('') + '</table>';
  html += '<h2>Recent</h2><table><tr><th>Time</th><th>Duration</th><th>Statement</th><th>Request</th></tr>' + rows.slice(0, 200).map(r =>
    `<tr><td class="mono muted">${clock(r.time)}</td><td class="mono ${r.duration_ms > SLOW_SQL ? 'slow' : ''}">${ms(r.duration_ms)}</td>
     <td class="mono">${esc(r.query || r.name)}${r.error ? `<div class="err">${esc(r.error)}</div>` : ''}</td><td class="mono muted">${esc((r.request_id || '').slice(0, 8))}</td></tr>`).join('') + '</table>';
  return html;
}

function viewCalls() {
  const q = state.filter.toLowerCase();
  const rows = visible('calls').filter(r => !q || (r.name + ' ' + r.kind).toLowerCase().includes(q));
  let html = toolbar('calls');
  if (!rows.length) return html + '<div class="empty">Nothing yet: outbound HTTP calls, jobs and messages appear here.</div>';
  return html + '<table><tr><th>Time</th><th>Kind</th><th>Name</th><th>Duration</th><th>Detail</th></tr>' + rows.slice(0, 200).map(r =>
    `<tr><td class="mono muted">${clock(r.time)}</td><td><span class="chip">${esc(r.kind)}</span></td><td class="mono">${esc(r.name)}${r.error ? `<div class="err">${esc(r.error)}</div>` : ''}</td>
     <td class="mono">${ms(r.duration_ms)}</td><td class="mono muted">${esc(Object.entries(r.attrs || {}).filter(([k]) => /status|url|messaging|job|route/.test(k)).map(([k, v]) => k + '=' + v).join('  ')).slice(0, 140)}</td></tr>`).join('') + '</table>';
}

async function viewRoutes() {
  const routes = await api('/_graft/routes');
  const q = state.filter.toLowerCase();
  const rows = routes.filter(r => !q || (r.method + r.path + (r.name || '')).toLowerCase().includes(q));
  return `<div class="toolbar"><input type="search" id="filter" placeholder="filter routes..." value="${esc(state.filter)}"><span class="muted">${rows.length} routes</span></div>
    <table><tr><th></th><th>Path</th><th>Name</th></tr>${rows.map(r => `<tr><td><span class="m ${r.method || 'ANY'}">${r.method || 'ANY'}</span></td><td class="mono">${esc(r.path)}</td><td class="muted">${esc(r.name || '')}</td></tr>`).join('')}</table>`;
}
async function viewBeans() {
  const b = await api('/_graft/beans');
  return `<h2>Startup order</h2><ol class="mono">${b.startup.map(s => `<li>${esc(s)}</li>`).join('')}</ol>
    <h2>Dependency graph (${b.graph.length})</h2><table>${b.graph.map(g => { const [t, d] = g.split(': '); return `<tr><td class="mono">${esc(t)}</td><td class="mono muted">${esc(d || '')}</td></tr>`; }).join('')}</table>
    <h2>Modules</h2><p class="mono">${b.modules.map(esc).join(', ')}</p>`;
}
async function viewConfig() {
  const c = await api('/_graft/config');
  const q = state.filter.toLowerCase();
  const rows = c.entries.filter(e => !q || (e.key + e.value + e.source).toLowerCase().includes(q));
  return `<div class="toolbar"><input type="search" id="filter" placeholder="filter keys, values, sources..." value="${esc(state.filter)}"><span class="muted">profile <b>${esc(c.profile)}</b>; secrets are masked</span></div>
    <table><tr><th>Key</th><th>Value</th><th>Source</th></tr>${rows.map(e => `<tr><td class="mono">${esc(e.key)}</td><td class="mono">${esc(e.value)}</td><td class="muted">${esc(e.source)}</td></tr>`).join('')}</table>`;
}
async function viewLoggers() {
  const l = await api('/_graft/loggers');
  return `<p>Log level: <b>${esc(l.level)}</b> ${l.managed ? '' : '<span class="chip warn">custom logger: cannot be changed</span>'}</p>
    ${l.managed ? `<div class="toolbar"><select id="lvl">${['debug', 'info', 'warn', 'error'].map(x => `<option ${x === l.level.toLowerCase() ? 'selected' : ''}>${x}</option>`).join('')}</select><button class="btn" id="setlvl">Change</button><span id="lvlmsg" class="muted"></span></div>` : ''}`;
}
async function viewInfo() {
  const i = await api('/_graft/info');
  const rows = [['App', i.app.name + ' ' + i.app.version], ['Profile', i.app.profile], ['State', i.state], ['Uptime', Math.round(i.uptime_seconds) + ' s'],
    ['Go', i.build.go_version], ['Module', i.build.module], ['Revision', i.build.revision], ['Dependencies', i.build.dependencies]];
  return `<div class="kv">${rows.filter(r => r[1] !== undefined && r[1] !== '').map(r => `<div>${r[0]}</div><div class="mono">${esc(r[1])}</div>`).join('')}</div>`;
}

const views = {requests: viewRequests, queries: viewQueries, calls: viewCalls, routes: viewRoutes, beans: viewBeans, config: viewConfig, loggers: viewLoggers, info: viewInfo};

let rendering = 0;
async function render(keepFocus) {
  const my = ++rendering;
  const view = $('#view');
  const focused = keepFocus && document.activeElement && document.activeElement.id === 'filter';
  let html;
  try { html = await views[state.tab](); } catch (e) { html = `<div class="empty err">${esc(e.message)}${token ? '' : '<br>If the actuator has a token, open this page with ?token=...'}</div>`; }
  if (my !== rendering) return;
  const sel = state.tab === 'requests' && state.selected;
  view.innerHTML = html;
  if (sel) {
    const row = view.querySelector(`tr.row[data-id="${sel}"]`);
    const d = detail(sel);
    if (row && d) { const tr = document.createElement('tr'); tr.innerHTML = `<td colspan="7">${d}</td>`; row.after(tr); }
  }
  bindToolbar(state.tab);
  view.onclick = e => {
    const tr = e.target.closest('tr.row');
    if (tr) { const id = +tr.dataset.id; state.selected = state.selected === id ? null : id; render(); }
  };
  const set = $('#setlvl');
  if (set) set.onclick = async () => {
    const r = await fetch('/_graft/loggers', {method: 'PUT', headers: Object.assign({'Content-Type': 'application/json'}, token ? {Authorization: 'Bearer ' + token} : {}), body: JSON.stringify({level: $('#lvl').value})});
    $('#lvlmsg').textContent = r.ok ? 'changed' : 'failed (' + r.status + ')';
    if (r.ok) render();
  };
  if (focused) { const f = $('#filter'); f.focus(); f.setSelectionRange(f.value.length, f.value.length); }
}

(async () => {
  const hash = location.hash.slice(1);
  if (views[hash]) state.tab = hash;
  renderTabs();
  try { const i = await api('/_graft/info'); $('#app').textContent = i.app.name + ' ' + i.app.version + ' (' + i.app.profile + ')'; document.title = 'Graft Dev: ' + i.app.name; } catch (e) { /* shown by the first view */ }
  await poll();
  render();
  setInterval(poll, 1000);
})();
})();
