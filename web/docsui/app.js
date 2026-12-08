// Graft Docs: renders graft.api.json. No dependencies, no external requests.
// All text goes through textContent (never innerHTML), so API data cannot inject markup.
(function () {
  'use strict';
  var D = null;
  var STATIC = !!window.__GRAFT_API__;
  var UI = { try_it: false, collection: false, secure: false, csrf: '' };

  function h(tag, attrs) {
    var el = document.createElement(tag);
    if (attrs) for (var k in attrs) {
      if (k === 'class') el.className = attrs[k];
      else if (k.slice(0, 2) === 'on') el.addEventListener(k.slice(2), attrs[k]);
      else if (attrs[k] !== undefined && attrs[k] !== null && attrs[k] !== false) el.setAttribute(k, attrs[k]);
    }
    for (var i = 2; i < arguments.length; i++) add(el, arguments[i]);
    return el;
  }
  // add appends any number of children (strings, numbers, nodes, arrays of those); null and false are skipped.
  function add(el) {
    for (var i = 1; i < arguments.length; i++) {
      var c = arguments[i];
      if (c === null || c === undefined || c === false) continue;
      if (Array.isArray(c)) c.forEach(function (x) { add(el, x); });
      else el.appendChild(typeof c === 'string' || typeof c === 'number' ? document.createTextNode(String(c)) : c);
    }
  }
  function clear(el) { while (el.firstChild) el.removeChild(el.firstChild); }

  function method(m) { return h('span', { class: 'm ' + (m || 'ANY') }, m || 'ANY'); }
  function epId(e) { return e.name || ((e.method || 'ANY') + ' ' + e.path); }
  function epHash(e) { return '#/endpoint/' + encodeURIComponent(epId(e)); }

  // Turn a type expression ("[]User", "map[string]Order") into text with links to named types.
  function typeEl(t) {
    var span = h('code');
    var re = /[A-Za-z_][A-Za-z0-9_.<>,]*/g, last = 0, m;
    while ((m = re.exec(t))) {
      add(span, t.slice(last, m.index));
      if (D.types[m[0]]) add(span, h('a', { href: '#/type/' + encodeURIComponent(m[0]) }, m[0]));
      else add(span, m[0]);
      last = m.index + m[0].length;
    }
    add(span, t.slice(last));
    return span;
  }

  function fieldTable(fields, showIn) {
    if (!fields || !fields.length) return h('p', { class: 'muted' }, 'None.');
    return h('table', null,
      h('thead', null, h('tr', null,
        h('th', null, 'Name'), showIn ? h('th', null, 'In') : null, h('th', null, 'Type'),
        h('th', null, 'Constraints'), h('th', null, 'Description'))),
      h('tbody', null, fields.map(function (f) {
        var cons = [];
        if (f.required) cons.push(h('span', { class: 'req' }, 'required'));
        if (f.nullable) cons.push('nullable');
        if (f.default !== undefined && f.default !== '') cons.push('default ' + f.default);
        if (f.enum) cons.push('one of: ' + f.enum.join(', '));
        (f.rules || []).forEach(function (r) { cons.push(r); });
        var joined = [];
        cons.forEach(function (c, i) { if (i) joined.push(', '); joined.push(c); });
        return h('tr', null,
          h('td', null, h('code', null, f.name)),
          showIn ? h('td', null, f.in) : null,
          h('td', null, typeEl(f.type)),
          h('td', null, joined),
          h('td', null, f.doc || '', f.example ? h('div', { class: 'muted' }, 'e.g. ' + f.example) : null));
      })));
  }

  // ---- sample payloads for the try-it console
  function sample(t, depth, field) {
    depth = depth || 0;
    if (field && field.example) { var n = Number(field.example); return isNaN(n) || /[a-z]/i.test(field.example) ? field.example : n; }
    if (field && field.enum && field.enum.length) return field.enum[0];
    if (t.indexOf('[]') === 0) return depth > 3 ? [] : [sample(t.slice(2), depth + 1)];
    if (t.indexOf('map[') === 0) return {};
    switch (t) {
      case 'string': return 'string';
      case 'bool': return false;
      case 'time': return '2026-01-01T00:00:00Z';
      case 'duration': return '1s';
      case 'bytes': return '';
      case 'any': return null;
    }
    if (/^(u?int\d*|float\d*)$/.test(t)) return 0;
    var td = D.types[t];
    if (td && depth < 4) {
      var o = {};
      td.fields.forEach(function (f) { o[f.name] = sample(f.type, depth + 1, f); });
      return o;
    }
    return null;
  }


  // ---- copy support
  function copyText(text, btn) {
    var done = function () { var o = btn.getAttribute('data-label') || btn.textContent; btn.setAttribute('data-label', o); btn.textContent = 'Copied!'; setTimeout(function () { btn.textContent = o; }, 1300); };
    var fallback = function () {
      var ta = document.createElement('textarea');
      ta.value = text; ta.setAttribute('readonly', ''); ta.style.cssText = 'position:fixed;opacity:0;top:0;left:0';
      document.body.appendChild(ta); ta.select();
      try { document.execCommand('copy'); } catch (_) {}
      document.body.removeChild(ta); done();
    };
    if (navigator.clipboard && window.isSecureContext) navigator.clipboard.writeText(text).then(done, fallback); else fallback();
  }
  function copyBtn(label, getText) {
    return h('button', { class: 'btn sm', type: 'button', onclick: function (ev) { copyText(getText(), ev.currentTarget); } }, label);
  }

  // ---- JSON Schema (draft 2020-12) built from the descriptor, for "Copy schema"
  function schemaOf(t, defs, f) {
    var s;
    if (t.indexOf('[]') === 0) s = { type: 'array', items: schemaOf(t.slice(2), defs) };
    else if (t.indexOf('map[') === 0) s = { type: 'object', additionalProperties: schemaOf(t.slice(t.indexOf(']') + 1), defs) };
    else if (t === 'string') s = { type: 'string' };
    else if (t === 'bool') s = { type: 'boolean' };
    else if (t === 'time') s = { type: 'string', format: 'date-time' };
    else if (t === 'duration') s = { type: 'string', description: 'duration, e.g. 1h30m' };
    else if (t === 'bytes') s = { type: 'string', contentEncoding: 'base64' };
    else if (t === 'any') s = {};
    else if (/^float/.test(t)) s = { type: 'number' };
    else if (/^u?int/.test(t)) s = { type: 'integer' };
    else if (D.types[t]) {
      if (!defs[t]) { defs[t] = {}; defs[t] = objectSchema(D.types[t].fields, defs, D.types[t].doc); }
      return { $ref: '#/$defs/' + t };
    } else s = {};
    return decorate(s, f);
  }
  function decorate(s, f) {
    if (!f) return s;
    if (f.doc) s.description = f.doc;
    if (f.enum && f.enum.length) s.enum = f.enum;
    if (f.default !== undefined && f.default !== '') s.default = f.default;
    if (f.example) s.examples = [f.example];
    if (f.nullable && typeof s.type === 'string') s.type = [s.type, 'null'];
    if (f.rules && f.rules.length) s['x-rules'] = f.rules;
    return s;
  }
  function objectSchema(fields, defs, doc) {
    var o = { type: 'object', properties: {} }, req = [];
    if (doc) o.description = doc;
    (fields || []).forEach(function (f) { o.properties[f.name] = schemaOf(f.type, defs, f); if (f.required) req.push(f.name); });
    if (req.length) o.required = req;
    return o;
  }
  // schemaText: the complete schema document for a type expression (or an inline field list).
  function schemaText(typeExpr, fields) {
    var defs = {};
    var root = (!D.types[typeExpr] && fields && fields.length) ? objectSchema(fields, defs) : schemaOf(typeExpr, defs);
    var doc = { $schema: 'https://json-schema.org/draft/2020-12/schema' };
    Object.keys(root).forEach(function (k) { doc[k] = root[k]; });
    if (Object.keys(defs).length) doc.$defs = defs;
    return JSON.stringify(doc, null, 2);
  }
  function baseType(t) { var m = t; for (;;) { if (m.indexOf('[]') === 0) m = m.slice(2); else if (m.indexOf('map[') === 0) m = m.slice(m.indexOf(']') + 1); else return m; } }
  function bodySample(e) {
    var o = D.types[e.body.type] ? sample(e.body.type, 0) : (e.body.fields || []).reduce(function (acc, f) { acc[f.name] = sample(f.type, 0, f); return acc; }, {});
    if (!D.types[e.body.type] && !(e.body.fields || []).length) o = sample(e.body.type, 0);
    return o;
  }

  // ---- cURL
  function shq(v) { return "'" + String(v).replace(/'/g, "'\\''") + "'"; }
  function curlFor(e) {
    var base = (D.servers && D.servers[0]) || (STATIC ? 'http://localhost:8080' : location.origin);
    base = base.replace(/\/+$/, '');
    var path = e.path, qs = [], lines = [];
    var val = function (p) { return p.example || (p.default !== undefined && p.default !== '' ? p.default : '') ; };
    (e.params || []).forEach(function (p) {
      var v = val(p);
      if (p.in === 'path') path = path.replace('{' + p.name + '}', v ? encodeURIComponent(v) : '<' + p.name + '>').replace('{' + p.name + '...}', v || '<' + p.name + '>');
      else if (p.in === 'query' && (p.required || v)) qs.push(encodeURIComponent(p.name) + '=' + (v ? encodeURIComponent(v) : '<' + p.name + '>'));
    });
    var url = base + path + (qs.length ? '?' + qs.join('&') : '');
    var m = e.method || 'GET';
    lines.push('curl' + (e.stream && e.stream.kind === 'sse' ? ' -N' : '') + (m !== 'GET' ? ' -X ' + m : '') + ' ' + shq(url));
    if (e.stream && e.stream.kind === 'sse') lines.push('-H ' + shq('Accept: text/event-stream'));
    if (e.auth && !e.public) lines.push('-H ' + shq('Authorization: Bearer <token>'));
    (e.params || []).forEach(function (p) {
      if (p.in === 'header' && (p.required || val(p))) lines.push('-H ' + shq(p.name + ': ' + (val(p) || '<' + p.name + '>')));
      if (p.in === 'cookie' && (p.required || val(p))) lines.push('--cookie ' + shq(p.name + '=' + (val(p) || '<' + p.name + '>')));
    });
    if (e.body) {
      var ct = e.body.content_type || 'application/json';
      if (/json/.test(ct)) { lines.push('-H ' + shq('Content-Type: ' + ct)); lines.push('-d ' + shq(JSON.stringify(bodySample(e), null, 2))); }
      else if (/urlencoded/.test(ct)) { lines.push('-H ' + shq('Content-Type: ' + ct)); lines.push('-d ' + shq((e.body.fields || []).map(function (f) { return f.name + '=<' + f.name + '>'; }).join('&'))); }
      else if (/multipart/.test(ct)) (e.body.fields || []).forEach(function (f) { lines.push('-F ' + shq(f.name + '=<' + f.name + '>')); });
    }
    return lines.join(' \\\n  ');
  }

  // ---- views
  function overview() {
    var main = h('div', null,
      h('h1', null, D.app.title || D.app.name || 'API'),
      D.app.description ? h('p', null, D.app.description) : null,
      h('p', { class: 'muted' }, 'Version ' + (D.app.version || '-') + (D.app.profile ? ' · profile ' + D.app.profile : '')),
      h('div', null,
        h('span', { class: 'chip' }, D.endpoints.length + ' endpoints'),
        h('span', { class: 'chip' }, Object.keys(D.types).length + ' types'),
        h('span', { class: 'chip' }, D.errors.length + ' error codes'),
        (D.rpc || []).length ? h('span', { class: 'chip' }, D.rpc.length + ' gRPC methods') : null,
        (D.topics || []).length ? h('span', { class: 'chip' }, D.topics.length + ' topics') : null,
        (D.jobs || []).length ? h('span', { class: 'chip' }, D.jobs.length + ' jobs') : null,
        (D.events || []).length ? h('span', { class: 'chip' }, D.events.length + ' events') : null),
      D.servers && D.servers.length ? h('div', null, h('h2', null, 'Servers'), D.servers.map(function (u) { return h('div', null, h('code', null, u)); })) : null,
      D.tags && D.tags.length ? h('div', null, h('h2', null, 'Tags'), h('table', null, h('tbody', null, D.tags.map(function (t) { return h('tr', null, h('td', null, h('code', null, t.name)), h('td', null, t.description || '')); })))) : null);
    return main;
  }

  // authText renders the declared requirement: scopes and roles combine with
  // AND, the *_any lists are OR groups, sources are the allowed authenticators.
  function authText(a) {
    var any = function (l, w) { var p = l.map(function (x) { return w ? w + '(' + x + ')' : x; }); return p.length > 1 ? '(' + p.join(' OR ') + ')' : p[0]; };
    var t = (a.scopes || []).slice();
    if (a.scopes_any && a.scopes_any.length) t.push(any(a.scopes_any));
    (a.roles || []).forEach(function (r) { t.push('role(' + r + ')'); });
    if (a.roles_any && a.roles_any.length) t.push(any(a.roles_any, 'role'));
    var out = t.length ? t.join(' AND ') : 'authenticated';
    return a.sources && a.sources.length ? out + ' via ' + a.sources.join('|') : out;
  }

  // envelope wraps an example in the response envelope every JSON response uses.
  function envelope(status, data, code, msg) {
    var ok = status < 400;
    return { status: ok ? 'success' : 'failure', msg: msg || '', code: code || (ok ? 'OK' : 'ERROR'),
      request_id: '7f3c9a1e2b4d6f80', trace_id: '4bf92f3577b34da6a3ce929d0e0e4736', data: data === undefined ? null : data };
  }

  // schemaBlock: an example payload and the JSON Schema, each with a copy button.
  function schemaBlock(label, typeExpr, fields, getSample) {
    var example = JSON.stringify(getSample(), null, 2);
    return h('div', { class: 'codebox' },
      h('div', { class: 'bar' }, h('span', { class: 'muted' }, 'Example'),
        copyBtn('Copy example', function () { return example; }),
        copyBtn('Copy schema', function () { return schemaText(typeExpr, fields); })),
      h('pre', null, example));
  }

  function endpointView(e) {
    var v = h('div', null,
      h('div', { class: 'title' }, method(e.method), h('h1', { class: 'mono' }, e.path),
        e.deprecated ? h('span', { class: 'chip warn' }, 'deprecated') : null,
        e.auth ? h('span', { class: 'chip' }, 'auth: ' + authText(e.auth)) : null,
        e.since ? h('span', { class: 'chip' }, 'since ' + e.since) : null,
        e.version ? h('span', { class: 'chip' }, 'version ' + e.version) : null,
        e.public ? h('span', { class: 'chip' }, 'public') : null,
        e.tenant ? h('span', { class: 'chip' }, 'tenant: ' + e.tenant) : null,
        e.stream ? h('span', { class: 'chip' }, e.stream.kind === 'sse' ? 'server-sent events' : 'websocket') : null),
      e.name ? h('div', { class: 'muted mono' }, e.name) : null,
      e.tags && e.tags.length ? h('div', null, e.tags.map(function (t) { return h('span', { class: 'chip' }, '#' + t); })) : null,
      e.summary ? h('p', null, h('strong', null, e.summary)) : null,
      e.description ? h('p', null, e.description) : null);
    if (e.deprecated) add(v, h('p', { class: 'chip warn' },
      'Deprecated' + (e.deprecated.sunset ? ', sunset ' + e.deprecated.sunset : '') +
      (e.deprecated.replacement ? ', use ' + e.deprecated.replacement : '')));
    if (e.behaviour) add(v, h('div', null,
      e.behaviour.timeout ? h('span', { class: 'chip' }, 'timeout ' + e.behaviour.timeout) : null,
      e.behaviour.idempotent ? h('span', { class: 'chip' }, 'idempotent') : null,
      e.behaviour.body_limit ? h('span', { class: 'chip' }, 'body limit ' + e.behaviour.body_limit + ' bytes') : null));
    if (e.request_type) add(v, h('div', { class: 'muted' }, 'Request type ', typeEl(e.request_type)));
    add(v, h('h2', null, 'Parameters'), fieldTable(e.params, true));
    if (e.stream) add(v, streamView(e));
    if (e.body) add(v, h('h2', null, 'Request body'), h('p', { class: 'muted' }, e.body.content_type + ' · ', typeEl(e.body.type)),
      fieldTable(e.body.fields && e.body.fields.length ? e.body.fields : (D.types[baseType(e.body.type)] ? D.types[baseType(e.body.type)].fields : []), false),
      schemaBlock('Request', e.body.type, e.body.fields, function () { return bodySample(e); }),
      e.body.formats && e.body.formats.length ? h('div', { class: 'muted' }, 'Also accepted as ', e.body.formats.map(function (f) { return h('span', { class: 'chip' }, f); })) : null);
    add(v, h('h2', null, 'Responses'), h('table', null, h('thead', null, h('tr', null, h('th', null, 'Status'), h('th', null, 'Body'), h('th', null, 'Notes'))),
      h('tbody', null, e.responses.map(function (r) {
        return h('tr', null, h('td', null, h('span', { class: 'st ' + (r.status < 400 ? 'ok' : 'bad') }, r.status)),
          h('td', null, r.content_type ? (r.type ? typeEl(r.type) : h('span', { class: 'muted' }, 'no body')) : h('span', null, h('span', { class: 'muted' }, 'envelope · data: '), r.type ? typeEl(r.type) : h('span', { class: 'muted' }, 'null')), r.content_type ? h('span', { class: 'chip' }, r.content_type) : null),
          h('td', null, r.description || (r.kind === 'success' ? 'success' : '')));
      }))));
    e.responses.forEach(function (r) {
      if (!r.type) return;
      var fields = D.types[baseType(r.type)] ? D.types[baseType(r.type)].fields : null;
      add(v, h('details', { class: 'resp', open: r.kind === 'success' ? 'open' : null },
        h('summary', null, h('span', { class: 'st ' + (r.status < 400 ? 'ok' : 'bad') }, r.status), ' response body · ', typeEl(r.type)),
        fields ? fieldTable(fields, false) : null,
        schemaBlock('Response ' + r.status, r.type, null, function () { return r.content_type ? sample(r.type, 0) : envelope(r.status, sample(r.type, 0)); }),
        r.formats && r.formats.length ? h('div', { class: 'muted' }, 'Also offered as ', r.formats.map(function (f) { return h('span', { class: 'chip' }, f); }), ' (by the Accept header)') : null));
    });
    if (e.errors && e.errors.length) add(v, h('h2', null, 'Errors'), h('div', null, e.errors.map(function (c) {
      var d = D.errors.find(function (x) { return x.code === c; });
      return h('a', { class: 'err-link', href: '#/error/' + encodeURIComponent(c) }, h('code', null, c + (d ? ' (' + d.status + ')' : '')));
    })));
    add(v, h('h2', null, 'cURL'), h('div', { class: 'codebox' },
      h('div', { class: 'bar' }, copyBtn('Copy cURL', function () { return curlFor(e); })),
      h('pre', null, curlFor(e))));
    if (!STATIC && UI.try_it && !e.stream) add(v, tryIt(e));
    return v;
  }

  // streamView explains a long-lived endpoint: what flows each way, and how to try it
  // (the try-it console is for request/response calls, which a stream never completes).
  function streamView(e) {
    var s = e.stream, url = location.origin + e.path.replace(/\{[^}]+\}/g, function (m) { return '<' + m.slice(1, -1) + '>'; });
    if (s.kind === 'sse') {
      return h('div', null, h('h2', null, 'Event stream'),
        h('p', { class: 'muted' }, 'The server pushes events of type ', typeEl(s.event), ' (text/event-stream). Each data field is one response envelope whose data is the event; a failure is a final "error" event carrying a failure envelope. The stream ends when the server or the client closes it.'),
        h('pre', null, 'curl -N ' + url + '\n\n// browser\nconst es = new EventSource("' + e.path + '");\nes.onmessage = (ev) => console.log(JSON.parse(ev.data).data);'));
    }
    return h('div', null, h('h2', null, 'WebSocket messages'),
      h('table', null, h('thead', null, h('tr', null, h('th', null, 'Direction'), h('th', null, 'Message'))),
        h('tbody', null,
          h('tr', null, h('td', null, 'client to server'), h('td', null, s.receive ? typeEl(s.receive) : h('span', { class: 'muted' }, 'none'))),
          h('tr', null, h('td', null, 'server to client'), h('td', null, s.send ? typeEl(s.send) : h('span', { class: 'muted' }, 'none'))))),
      h('p', { class: 'muted' }, 'Each server message is a response envelope (a JSON text frame) whose data is the message; byte slices are sent as binary frames. A session that fails sends a failure envelope, then closes. Authentication and parameters are checked on the upgrade request; a failure there is a normal HTTP error.'),
      h('pre', null, 'websocat ' + url.replace(/^http/, 'ws') + '\n\n// browser\nconst ws = new WebSocket("' + e.path.replace(/^/, location.origin.replace(/^http/, 'ws')) + '");\nws.onmessage = (ev) => console.log(JSON.parse(ev.data).data);'));
  }

  function tryIt(e) {
    var inputs = {};
    var panel = h('div', { class: 'panel try' });
    (e.params || []).forEach(function (p) {
      var inp = h('input', { placeholder: p.example || p.default || p.type, value: p.example && p.in === 'path' ? p.example : '' });
      inputs[p.in + ':' + p.name] = inp;
      add(panel, h('label', null, p.name + ' (' + p.in + ')' + (p.required ? ' *' : '')), inp);
    });
    var auth = h('input', { placeholder: 'Authorization header, e.g. Bearer <token>' });
    add(panel, h('label', null, 'Authorization'), auth);
    var body = null;
    if (e.body) {
      var o = bodySample(e);
      body = h('textarea', { spellcheck: 'false' });
      body.value = JSON.stringify(o, null, 2);
      add(panel, h('label', null, 'JSON body'), body);
    }
    var out = h('div');
    add(panel, h('button', { onclick: send }, 'Send request'), out);

    function send() {
      var path = e.path, qs = [], headers = {};
      (e.params || []).forEach(function (p) {
        var val = inputs[p.in + ':' + p.name].value;
        if (val === '') return;
        if (p.in === 'path') path = path.replace('{' + p.name + '}', encodeURIComponent(val)).replace('{' + p.name + '...}', val);
        else if (p.in === 'query') qs.push(encodeURIComponent(p.name) + '=' + encodeURIComponent(val));
        else if (p.in === 'header') headers[p.name] = val;
      });
      if (auth.value) headers['Authorization'] = auth.value;
      var init = { method: e.method || 'GET', headers: headers };
      if (body) { headers['Content-Type'] = 'application/json'; init.body = body.value; }
      var url = path + (qs.length ? '?' + qs.join('&') : '');
      var t0 = performance.now();
      clear(out);
      add(out, h('p', { class: 'muted' }, 'Sending ' + init.method + ' ' + url + ' …'));
      fetch(url, init).then(function (res) {
        return res.text().then(function (txt) {
          var pretty = txt;
          try { pretty = JSON.stringify(JSON.parse(txt), null, 2); } catch (_) {}
          clear(out);
          add(out, h('p', null, h('span', { class: 'st ' + (res.ok ? 'ok' : 'bad') }, res.status + ' ' + res.statusText),
            h('span', { class: 'muted' }, '  ' + Math.round(performance.now() - t0) + ' ms  ·  request id ' + (res.headers.get('X-Request-Id') || '-'))),
            h('pre', null, pretty || '(empty body)'));
        });
      }).catch(function (err) { clear(out); add(out, h('p', { class: 'st bad' }, 'Request failed: ' + err.message)); });
    }
    return h('div', null, h('h2', null, 'Try it'), panel);
  }

  // ---- contracts other than HTTP: gRPC methods, topics, jobs, events
  function rpcId(m) { return m.service + '/' + m.method; }
  function rpcHash(m) { return '#/rpc/' + encodeURIComponent(m.service) + '/' + encodeURIComponent(m.method); }
  function topicHash(t) { return '#/topic/' + encodeURIComponent(t.name); }
  function jobHash(j) { return '#/job/' + encodeURIComponent(j.name); }
  function eventHash(e) { return '#/event/' + encodeURIComponent(e.type); }
  function badge(kind) { return h('span', { class: 'm ' + kind }, kind); }
  function messageBlock(label, t) {
    return h('div', null, h('div', { class: 'muted' }, label + ' ', typeEl(t)),
      D.types[baseType(t)] ? fieldTable(D.types[baseType(t)].fields, false) : null,
      schemaBlock(label, t, null, function () { return sample(t, 0); }));
  }
  function errorList(codes) {
    if (!codes || !codes.length) return null;
    return h('div', null, h('h2', null, 'Errors'), codes.map(function (c) {
      var d = D.errors.find(function (x) { return x.code === c; });
      return h('div', null, h('a', { class: 'err-link', href: '#/error/' + encodeURIComponent(c) }, h('code', null, c)), d ? ' ' + d.status + ' ' + (d.message || '') : '');
    }));
  }
  var streamNames = { unary: 'unary', server: 'server streaming', client: 'client streaming', bidi: 'bidirectional streaming' };
  function rpcView(m) {
    return h('div', null,
      h('div', { class: 'title' }, badge('RPC'), h('h1', { class: 'mono' }, rpcId(m)),
        h('span', { class: 'chip' }, streamNames[m.stream] || m.stream),
        m.auth ? h('span', { class: 'chip' }, 'auth: ' + authText(m.auth)) : null,
        m.public ? h('span', { class: 'chip' }, 'public') : null,
        m.tenant ? h('span', { class: 'chip' }, 'tenant: ' + m.tenant) : null,
        m.timeout ? h('span', { class: 'chip' }, 'timeout ' + m.timeout) : null),
      h('div', { class: 'muted mono' }, '/' + rpcId(m)),
      m.summary ? h('p', null, h('strong', null, m.summary)) : null,
      h('h2', null, 'Request'), messageBlock(m.stream === 'client' || m.stream === 'bidi' ? 'Stream of' : 'Message', m.request),
      h('h2', null, 'Response'), messageBlock(m.stream === 'server' || m.stream === 'bidi' ? 'Stream of' : 'Message', m.response),
      errorList(m.errors));
  }
  function topicView(t) {
    return h('div', null,
      h('div', { class: 'title' }, badge('TOPIC'), h('h1', { class: 'mono' }, t.name),
        t.content_type ? h('span', { class: 'chip' }, t.content_type) : null,
        t.version ? h('span', { class: 'chip' }, 'schema version ' + t.version) : null),
      t.dead_letter ? h('p', { class: 'muted' }, 'Messages that keep failing go to ', h('code', null, t.dead_letter), '.') : null,
      h('h2', null, 'Message'), messageBlock('Payload', t.message),
      h('p', { class: 'muted' }, 'Every message carries the Graft envelope headers: graft-message-id (deduplicate on it), graft-request-id, graft-tenant, graft-published-at, graft-content-type, graft-schema-version, graft-payload-type and the W3C traceparent.'),
      h('h2', null, 'Consumers in this service'),
      t.consumers && t.consumers.length ? h('table', null,
        h('thead', null, h('tr', null, h('th', null, 'Group'), h('th', null, 'Concurrency'), h('th', null, 'Attempts'), h('th', null, 'Timeout'), h('th', null, 'Dead letter'))),
        h('tbody', null, t.consumers.map(function (c) {
          return h('tr', null, h('td', null, h('code', null, c.group)), h('td', null, c.concurrency || '-'), h('td', null, c.max_attempts || '-'),
            h('td', null, c.timeout || '-'), h('td', null, c.dead_letter ? 'yes' : 'no'));
        }))) : h('p', { class: 'muted' }, 'None: this service publishes it.'));
  }
  function jobView(j) {
    return h('div', null,
      h('div', { class: 'title' }, badge('JOB'), h('h1', { class: 'mono' }, j.name),
        j.queue ? h('span', { class: 'chip' }, 'queue ' + j.queue) : null,
        j.priority ? h('span', { class: 'chip' }, 'priority ' + j.priority) : null,
        j.max_attempts ? h('span', { class: 'chip' }, j.max_attempts + ' attempts') : null,
        j.handled ? h('span', { class: 'chip' }, 'handled here' + (j.timeout ? ', timeout ' + j.timeout : '')) : h('span', { class: 'chip warn' }, 'enqueued only')),
      h('h2', null, 'Payload'), messageBlock('Payload', j.payload),
      h('p', { class: 'muted' }, 'Jobs are stored with their payload until they run: a change to it must still read the jobs already queued.'),
      j.schedules && j.schedules.length ? h('div', null, h('h2', null, 'Schedules'), h('table', null,
        h('thead', null, h('tr', null, h('th', null, 'Name'), h('th', null, 'When'), h('th', null, 'Missed ticks'), h('th', null, 'Overlap'))),
        h('tbody', null, j.schedules.map(function (sc) {
          return h('tr', null, h('td', null, h('code', null, sc.name)), h('td', null, h('code', null, sc.schedule)),
            h('td', null, sc.catch_up ? 'run ' + sc.catch_up : 'skipped'), h('td', null, sc.overlap ? 'allowed' : 'no'));
        })))) : null);
  }
  function eventView(e) {
    return h('div', null,
      h('div', { class: 'title' }, badge('EVENT'), h('h1', { class: 'mono' }, e.type)),
      h('p', { class: 'muted' }, 'An in-process event, published with events.Publish.'),
      h('h2', null, 'Event'), messageBlock('Type', e.type),
      h('h2', null, 'Subscribers'), h('table', null,
        h('thead', null, h('tr', null, h('th', null, 'Name'), h('th', null, 'Runs'))),
        h('tbody', null, (e.subscribers || []).map(function (sub) {
          var how = [sub.async ? 'asynchronously' : 'synchronously, before Publish returns'];
          if (sub.after_commit) how.push('after the transaction commits');
          return h('tr', null, h('td', null, h('code', null, sub.name)), h('td', null, how.join(', ')));
        }))));
  }
  // usedBy lists everything that refers to type name, across protocols.
  function usedBy(name) {
    var has = function (v) { return JSON.stringify(v || '').indexOf(name) >= 0; };
    var out = D.endpoints.filter(function (e) { return has(e.responses) || has(e.body) || has(e.params); })
      .map(function (e) { return h('div', null, method(e.method), ' ', h('a', { href: epHash(e) }, e.path)); });
    (D.rpc || []).filter(function (m) { return has(m.request) || has(m.response); })
      .forEach(function (m) { out.push(h('div', null, badge('RPC'), ' ', h('a', { href: rpcHash(m) }, rpcId(m)))); });
    (D.topics || []).filter(function (t) { return has(t.message); })
      .forEach(function (t) { out.push(h('div', null, badge('TOPIC'), ' ', h('a', { href: topicHash(t) }, t.name))); });
    (D.jobs || []).filter(function (j) { return has(j.payload); })
      .forEach(function (j) { out.push(h('div', null, badge('JOB'), ' ', h('a', { href: jobHash(j) }, j.name))); });
    (D.events || []).filter(function (e) { return has(e.type); })
      .forEach(function (e) { out.push(h('div', null, badge('EVENT'), ' ', h('a', { href: eventHash(e) }, e.type))); });
    return out;
  }

  function typeView(name) {
    var t = D.types[name];
    if (!t) return h('p', null, 'Unknown type.');
    return h('div', null, h('h1', { class: 'mono' }, t.name), h('div', { class: 'muted mono' }, t.go),
      t.doc ? h('p', null, t.doc) : null, h('h2', null, 'Fields'), fieldTable(t.fields, false),
      h('h2', null, 'Example'), schemaBlock('Type', name, null, function () { return sample(name, 0); }),
      h('h2', null, 'Used by'), h('div', null, usedBy(name)));
  }

  function errorsView(code) {
    var list = code ? D.errors.filter(function (e) { return e.code === code; }) : D.errors;
    return h('div', null, h('h1', null, code || 'Error catalog'),
      h('p', { class: 'muted' }, 'Every error is returned as a failure envelope (application/json) with this stable code; validation errors carry the list of violations in data.'),
      h('pre', null, JSON.stringify(envelope(422, [{ field: 'email', in: 'body', rule: 'email', message: 'must be a valid email address' }], 'VALIDATION_FAILED', 'request validation failed'), null, 2)),
      h('table', null, h('thead', null, h('tr', null, h('th', null, 'Code'), h('th', null, 'Status'), h('th', null, 'Message'), h('th', null, 'Endpoints'))),
        h('tbody', null, list.map(function (e) {
          return h('tr', null, h('td', null, h('code', null, e.code), e.standard ? h('span', { class: 'chip' }, 'framework') : null, e.retryable ? h('span', { class: 'chip' }, 'retryable') : null),
            h('td', null, e.status), h('td', null, e.message || ''),
            h('td', null, (e.endpoints || []).map(function (id) {
              var ep = D.endpoints.find(function (x) { return epId(x) === id; });
              if (ep) return h('div', null, h('a', { href: epHash(ep) }, id));
              var m = id.indexOf('rpc:') === 0 && (D.rpc || []).find(function (x) { return 'rpc:' + rpcId(x) === id; });
              return m ? h('div', null, badge('RPC'), ' ', h('a', { href: rpcHash(m) }, rpcId(m))) : h('div', null, id);
            })));
        }))));
  }

  // ---- navigation / routing
  function buildNav(filter) {
    var nav = document.getElementById('nav'); clear(nav);
    var q = (filter || '').toLowerCase();
    function hit() { for (var i = 0; i < arguments.length; i++) if (arguments[i] && String(arguments[i]).toLowerCase().indexOf(q) >= 0) return true; return false; }
    var groups = {};
    D.endpoints.forEach(function (e) {
      if (q && !hit(e.path, e.name, e.summary, e.method, (e.tags || []).join(' '))) return;
      var tag = (e.tags && e.tags[0]) || 'other';
      (groups[tag] = groups[tag] || []).push(e);
    });
    add(nav, h('a', { href: '#/' }, 'Overview'));
    Object.keys(groups).sort().forEach(function (tag) {
      add(nav, h('h4', null, tag));
      groups[tag].forEach(function (e) {
        add(nav, h('a', { href: epHash(e), 'data-h': epHash(e) }, method(e.method), h('span', { class: 'path' }, e.path)));
      });
    });
    var section = function (title, items, href, label, kind) {
      if (!items.length) return;
      add(nav, h('h4', null, title));
      items.forEach(function (x) { add(nav, h('a', { href: href(x), 'data-h': href(x) }, badge(kind), h('span', { class: 'path' }, label(x)))); });
    };
    section('gRPC', (D.rpc || []).filter(function (m) { return !q || hit(m.service, m.method, m.summary); }), rpcHash, rpcId, 'RPC');
    section('Topics', (D.topics || []).filter(function (t) { return !q || hit(t.name, t.message); }), topicHash, function (t) { return t.name; }, 'TOPIC');
    section('Jobs', (D.jobs || []).filter(function (j) { return !q || hit(j.name, j.payload); }), jobHash, function (j) { return j.name; }, 'JOB');
    section('Events', (D.events || []).filter(function (e) { return !q || hit(e.type); }), eventHash, function (e) { return e.type; }, 'EVENT');
    var types = Object.keys(D.types).filter(function (t) { return !q || hit(t); }).sort();
    if (types.length) { add(nav, h('h4', null, 'Types')); types.forEach(function (t) { add(nav, h('a', { href: '#/type/' + encodeURIComponent(t), 'data-h': '#/type/' + encodeURIComponent(t) }, t)); }); }
    var errs = D.errors.filter(function (e) { return !q || hit(e.code, e.message); });
    if (errs.length) { add(nav, h('h4', null, 'Errors'), h('a', { href: '#/errors' }, 'All error codes')); }
    markActive();
  }
  function markActive() {
    var cur = location.hash;
    document.querySelectorAll('#nav a').forEach(function (a) { a.classList.toggle('active', a.getAttribute('href') === cur); });
  }
  function route() {
    var main = document.getElementById('main'); clear(main);
    var parts = location.hash.replace(/^#\/?/, '').split('/').map(decodeURIComponent);
    var view;
    if (parts[0] === 'endpoint') {
      var e = D.endpoints.find(function (x) { return epId(x) === parts.slice(1).join('/'); });
      view = e ? endpointView(e) : h('p', null, 'Unknown endpoint.');
    } else if (parts[0] === 'rpc') {
      var m = (D.rpc || []).find(function (x) { return x.service === parts[1] && x.method === parts[2]; });
      view = m ? rpcView(m) : h('p', null, 'Unknown gRPC method.');
    } else if (parts[0] === 'topic') {
      var t = (D.topics || []).find(function (x) { return x.name === parts.slice(1).join('/'); });
      view = t ? topicView(t) : h('p', null, 'Unknown topic.');
    } else if (parts[0] === 'job') {
      var j = (D.jobs || []).find(function (x) { return x.name === parts.slice(1).join('/'); });
      view = j ? jobView(j) : h('p', null, 'Unknown job.');
    } else if (parts[0] === 'event') {
      var ev = (D.events || []).find(function (x) { return x.type === parts.slice(1).join('/'); });
      view = ev ? eventView(ev) : h('p', null, 'Unknown event.');
    } else if (parts[0] === 'type') view = typeView(parts[1]);
    else if (parts[0] === 'errors') view = errorsView();
    else if (parts[0] === 'error') view = errorsView(parts[1]);
    else view = overview();
    add(main, view); window.scrollTo(0, 0); markActive();
  }

  // actions: the collection download and, when the docs are protected, sign out.
  function actions() {
    var box = document.getElementById('actions'); clear(box);
    if (UI.collection) add(box, h('a', { class: 'btn', href: 'openapi.json', download: UI.collection_file || ((D.app.name || 'apicollection') + '.json'), title: 'OpenAPI 3 collection: import it into Postman, Insomnia, Bruno and most API tools' }, 'Download collection'));
    if (UI.secure) add(box, h('button', { class: 'btn', onclick: function () {
      fetch('logout', { method: 'POST', headers: { 'X-CSRF-Token': UI.csrf } }).then(function () { location.href = 'login'; });
    } }, 'Sign out'));
  }

  function load() {
    if (STATIC) { if (window.__GRAFT_UI__) UI = Object.assign(UI, window.__GRAFT_UI__); return Promise.resolve(window.__GRAFT_API__); }
    return fetch('ui-config.json').then(function (r) { return r.ok ? r.json().then(function (env) { return env.data || {}; }) : {}; }).then(function (u) {
      UI = Object.assign(UI, u);
      return fetch('api.json').then(function (r) { return r.json(); });
    });
  }
  load().then(function (d) {
    D = d;
    actions();
    document.getElementById('app-meta').textContent = (d.app.name || '') + ' ' + (d.app.version || '') + ' · ' + d.schema;
    document.title = (d.app.name || 'API') + ' · Graft Docs';
    buildNav(''); route();
    window.addEventListener('hashchange', route);
    var s = document.getElementById('search');
    s.addEventListener('input', function () { buildNav(s.value); });
    document.addEventListener('keydown', function (ev) {
      if (ev.key === '/' && document.activeElement.tagName !== 'INPUT' && document.activeElement.tagName !== 'TEXTAREA') { ev.preventDefault(); s.focus(); }
    });
  }).catch(function (err) {
    var m = document.getElementById('main'); clear(m); add(m, h('p', { class: 'st bad' }, 'Failed to load api.json: ' + err.message));
  });
})();
