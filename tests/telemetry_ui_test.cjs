'use strict';
// Offline local DOM/response fixtures only: no account execution or real networking.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const root = path.resolve(process.argv[2] || path.join(__dirname, '..'));
const PRIMARY = new Set(['locked', 'security_lock', 'need_2fa', 'verification_code', 'not_found', 'need_mac', 'timeout', 'valid', 'wrong_password']);
const decode = text => String(text).replace(/&quot;/g, '"').replace(/&amp;/g, '&').replace(/&lt;/g, '<').replace(/&gt;/g, '>').replace(/&#39;/g, "'");

function fixture(options = {}) {
  const ids = new Map();
  let wall = Date.parse('2026-11-28T00:00:00.000Z'), mono = 0;
  const blobs = [], revoked = [], downloads = [];
  class ClockDate extends Date { constructor(...args) { super(...(args.length ? args : [wall])); } static now() { return wall; } }
  class FixtureURL extends URL {
    static createObjectURL(blob) { blobs.push(blob); return `blob:offline-fixture-${blobs.length}`; }
    static revokeObjectURL(url) { revoked.push(url); }
  }
  let activeElement = null;
  class Element {
    constructor(tag = 'div', attrs = {}) {
      this.tagName = String(tag).toUpperCase(); this.children = []; this.parentNode = null;
      this.attrs = {}; this.listeners = {}; this.style = {}; this.dataset = {};
      this._text = ''; this.value = ''; this.hidden = false; this.disabled = false; this.required = false;
      this.checked = false; this.className = ''; this.type = ''; this.placeholder = '';
      Object.entries(attrs).forEach(([key, value]) => this.setAttribute(key, value));
      this.classList = {
        contains: name => this.className.split(/\s+/).includes(name),
        add: (...names) => { this.className = [...new Set([...this.className.split(/\s+/).filter(Boolean), ...names])].join(' '); },
        remove: (...names) => { this.className = this.className.split(/\s+/).filter(name => !names.includes(name)).join(' '); },
        toggle: (name, force) => { const yes = force === undefined ? !this.classList.contains(name) : Boolean(force); if (yes) this.classList.add(name); else this.classList.remove(name); return yes; },
      };
    }
    setAttribute(name, value = '') {
      const text = String(value); this.attrs[name] = text;
      if (name === 'id') { this.id = text; ids.set(text, this); }
      if (name === 'class') this.className = text;
      if (['value', 'type', 'placeholder', 'name', 'title'].includes(name)) this[name] = text;
      if (['hidden', 'disabled', 'required', 'checked', 'open'].includes(name)) this[name] = true;
      if (name.startsWith('data-')) this.dataset[name.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase())] = text;
    }
    getAttribute(name) { return Object.hasOwn(this.attrs, name) ? this.attrs[name] : null; }
    removeAttribute(name) { delete this.attrs[name]; if (['hidden', 'disabled', 'required', 'checked', 'open'].includes(name)) this[name] = false; }
    addEventListener(name, fn) { (this.listeners[name] ||= []).push(fn); }
    async fire(name, extra = {}) {
      const event = {target: this, currentTarget: this, preventDefault() {}, stopPropagation() {}, ...extra};
      for (const fn of this.listeners[name] || []) await fn(event);
    }
    click() { if (this.tagName === 'A') downloads.push({href: this.href, filename: this.download}); return this.fire('click'); }
    focus() { this.focused = true; activeElement = this; }
    contains(node) { return this === node || this.children.some(child => child.contains(node)); }
    closest(selector) { for (let node = this; node; node = node.parentNode) if (node.matches(selector)) return node; return null; }
    scrollIntoView() { this.scrolled = true; }
    reportValidity() { return true; }
    append(...children) {
      for (let child of children) {
        if (child === null || child === undefined) continue;
        if (typeof child !== 'object') { const text = new Element('#text'); text._text = String(child); child = text; }
        if (child.tagName === '#FRAGMENT') { this.append(...child.children); continue; }
        child.parentNode = this; this.children.push(child);
      }
    }
    appendChild(child) { this.append(child); return child; }
    replaceChildren(...children) { this.children = []; this._text = ''; this.append(...children); }
    remove() { if (this.parentNode) this.parentNode.children = this.parentNode.children.filter(child => child !== this); }
    get textContent() { return this._text + this.children.map(child => child.textContent).join(''); }
    set textContent(value) { this._text = String(value ?? ''); this.children = []; }
    get innerHTML() { return this.textContent; }
    set innerHTML(value) { this.children = []; this._text = ''; parse(String(value), this); }
    get options() { return this.children.filter(child => child.tagName === 'OPTION'); }
    matches(selector) {
      if (selector.includes(',')) return selector.split(',').some(part => this.matches(part.trim()));
      if (selector.startsWith('#')) return this.id === selector.slice(1);
      if (selector.startsWith('.')) return this.className.split(/\s+/).includes(selector.slice(1));
      const match = selector.match(/^([\w-]+)?(?:\[([\w-]+)(?:=["']?([^"'\]]+)["']?)?\])?$/);
      if (!match) return false;
      return (!match[1] || this.tagName.toLowerCase() === match[1].toLowerCase()) && (!match[2] || (Object.hasOwn(this.attrs, match[2]) && (match[3] === undefined || this.attrs[match[2]] === match[3])));
    }
    querySelectorAll(selector) {
      const result = [];
      for (const child of this.children) { if (child.matches(selector)) result.push(child); result.push(...child.querySelectorAll(selector)); }
      return result;
    }
    querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
  }
  function parse(html, host) {
    const stack = [host], voidTags = new Set(['meta', 'link', 'input', 'br', 'hr', 'img', 'source', 'area', 'base', 'embed', 'wbr']);
    for (const match of html.matchAll(/<!--[\s\S]*?-->|<![^>]*>|<\/?[\w-]+\b[^>]*>|[^<]+/g)) {
      const token = match[0]; if (token.startsWith('<!')) continue;
      if (token.startsWith('</')) { const tag = token.match(/^<\/([\w-]+)/)[1].toUpperCase(); while (stack.length > 1) { const last = stack.pop(); if (last.tagName === tag) break; } continue; }
      if (token.startsWith('<')) {
        const tag = token.match(/^<([\w-]+)/)[1], attrs = {};
        for (const attr of token.slice(tag.length + 1, -1).matchAll(/([\w-]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+)))?/g)) attrs[attr[1]] = decode(attr[2] ?? attr[3] ?? attr[4] ?? '');
        const node = new Element(tag, attrs); stack.at(-1).append(node);
        if (!voidTags.has(tag.toLowerCase()) && !token.endsWith('/>')) stack.push(node);
      } else { const node = new Element('#text'); node._text = decode(token); stack.at(-1).append(node); }
    }
  }
  const doc = new Element('#document');
  parse(fs.readFileSync(path.join(root, 'internal/server/web/index.html'), 'utf8'), doc);
  for (const select of doc.querySelectorAll('select')) { const option = select.options.find(node => Object.hasOwn(node.attrs, 'selected')) || select.options[0]; if (option) select.value = option.value; }
  const get = id => { assert.ok(ids.has(id), `missing DOM id ${id}`); return ids.get(id); };
  get('run-mode').value = 'account_verification'; get('status-filter').value = 'all';
  get('total').value = '1'; get('accounts-input').value = '';
  const requests = [], storageWrites = [];
  let handler = async (url) => {
    if (url === '/api/config') return {proxy_configured: false, proxy_saved: false, verifier_available: true};
    if (url === '/api/devices') return {available: 0, idle: 0, registered: 0, in_use: 0, registering: 0, source: 'persistent_store'};
    throw new Error(`unexpected offline fixture request ${url}`);
  };
  const storage = {getItem() { return null; }, setItem(key, value) { storageWrites.push([key, value]); }, removeItem() {}, clear() {}};
  const window = {addEventListener() {}, localStorage: storage, sessionStorage: storage, scrollTo() {}};
  const context = {Intl, Date: ClockDate, console, AbortController, AbortSignal, URL: FixtureURL, URLSearchParams, Blob, window,
    ...(options.monotonic === false ? {} : {performance: {now: () => mono}}),
    localStorage: storage, sessionStorage: storage,
    document: {hidden: false, body: doc.querySelector('body'), get activeElement() { return activeElement; }, getElementById: get, addEventListener() {}, querySelectorAll: selector => doc.querySelectorAll(selector), querySelector: selector => doc.querySelector(selector), createDocumentFragment: () => new Element('#fragment'), createElement: tag => new Element(tag)},
    setTimeout(fn, ms) { if (ms === 0) queueMicrotask(fn); return 1; }, clearTimeout() {}, setInterval() {},
    fetch: async (url, options = {}) => {
      requests.push({url: String(url), ...options});
      const response = await handler(String(url), options);
      if (response && Object.hasOwn(response, 'fixtureStatus')) return {ok: response.fixtureStatus >= 200 && response.fixtureStatus < 300, status: response.fixtureStatus, json: async () => response.body};
      return {ok: true, status: 200, json: async () => response};
    },
  };
  context.Option = function(text, value) { const option = new Element('option', {value}); option.textContent = text; return option; };
  const marker = '  renderTasks();\n  void loadConfig();';
  let source = fs.readFileSync(path.join(root, 'internal/server/web/app.js'), 'utf8');
  assert.ok(source.includes(marker), 'test bootstrap marker missing');
  source = source.replace(marker, '  globalThis.observabilityUI = {setSnapshot, filteredTasks, renderTasks, setFormState, loadConfig, redact, getResultTelemetry: typeof getResultTelemetry === "function" ? getResultTelemetry : null, debugDiagnostics: typeof debugDiagnostics === "function" ? debugDiagnostics : null, recordDebugSnapshot: typeof recordDebugSnapshot === "function" ? recordDebugSnapshot : null};\n  return;');
  vm.runInNewContext(source, context, {filename: path.join(root, 'internal/server/web/app.js')});
  const settle = async () => { for (let i = 0; i < 4; i++) await new Promise(resolve => setImmediate(resolve)); };
  return {ui: context.observabilityUI, get, doc, requests, storageWrites, blobs, revoked, downloads,
    clock({wallMS, monoMS} = {}) { if (wallMS !== undefined) wall = Date.parse("2026-11-28T00:00:00.000Z") + wallMS; if (monoMS !== undefined) mono = monoMS; },
    handler(fn) { handler = fn; }, async click(id) { await get(id).fire('click'); await settle(); }, settle,
    selectedIDs() { return Array.from(context.observabilityUI.filteredTasks(), task => task.id).join(','); }};
}
function run(overrides = {}) {
  return {id: 'offline-ui-run', mode: 'account_verification', status: 'running', phase: 'verifying_accounts',
    tasks: [], total: 7, concurrency: 1, completed: 6, succeeded: 3, failed: 3, canceled: 0,
    started_at: '2026-11-28T00:00:00Z', verification_statuses: {}, ...overrides};
}
function mixed() {
  const statuses = ['valid', 'timeout', 'error', 'needs_setup', 'future_status', 'error', ''];
  return run({verification_statuses: {valid: 1, timeout: 1, error: 2, needs_setup: 1, future_status: 1},
    tasks: statuses.map((code, index) => ({id: index + 1, account: `fixture-${index + 1}`, status: index === 6 ? 'queued' : ['valid', 'needs_setup', 'future_status'].includes(code) ? 'succeeded' : 'failed', verification_status: code, detail: code, attempt: 1}))});
}

const EPOCH = '2026-11-28T00:00:00.000Z';
function snapshot(overrides = {}) { return run({id: 'fixture-run-a', status: 'running', total: 100064, completed: 0, succeeded: 0, failed: 0, canceled: 0, started_at: EPOCH, tasks: [], ...overrides}); }
function numeric(node) { return Number(node.textContent.replace(/,/g, '')); }
function diagnostics(f) { assert.equal(typeof f.ui.debugDiagnostics, 'function', 'local diagnostic exporter missing'); return f.ui.debugDiagnostics(); }
const scenarios = {
  async 'mass cancellation is excluded from result rate and result count'() {
    const f = fixture(); f.clock({monoMS: 10000, wallMS: 10000});
    f.ui.setSnapshot(snapshot({completed:13910,succeeded:12392,failed:1518}));
    f.clock({monoMS:14800,wallMS:14800});
    f.ui.setSnapshot(snapshot({completed:100064,succeeded:12392,failed:1518,canceled:86154}));
    assert.equal(numeric(f.get('hourly-speed')), 0, 'cancellation was counted as throughput');
    assert.equal(numeric(f.get('processed-count')), 13910);
    assert.equal(numeric(f.get('completed-count')), 100064);
    assert.ok(f.get('completion-percent').textContent.includes('已结束'));
  },
  async 'current result rate waits for at least one second of valid samples'() {
    const f = fixture(); f.clock({monoMS:0,wallMS:0}); f.ui.setSnapshot(snapshot({completed:1000,succeeded:1000}));
    assert.equal(f.get('hourly-speed').textContent, '采样中');
    f.clock({monoMS:999,wallMS:999}); f.ui.setSnapshot(snapshot({completed:1010,succeeded:1010}));
    assert.equal(f.get('hourly-speed').textContent, '采样中');
    f.clock({monoMS:1000,wallMS:1000}); f.ui.setSnapshot(snapshot({completed:1020,succeeded:1020}));
    assert.equal(numeric(f.get('hourly-speed')), 72000);
  },
  async 'terminal rate is zero and first finished-time average remains frozen on refresh'() {
    const f = fixture(); const final=snapshot({status:'canceled',completed:100064,succeeded:12392,failed:1518,canceled:86154,finished_at:'2026-11-28T00:01:40.000Z'});
    f.clock({monoMS:100000,wallMS:100000}); f.ui.setSnapshot(final);
    assert.equal(numeric(f.get('hourly-speed')),0); assert.match(f.get('hourly-speed-note').textContent,/已停止/);
    assert.equal(numeric(f.get('average-result-speed')),500760);
    assert.match(f.get('average-result-speed-label').textContent,/截至结束/);
    f.clock({monoMS:500000,wallMS:500000}); f.ui.setSnapshot({...final,finished_at:'2026-11-28T00:05:00.000Z'});
    assert.equal(numeric(f.get('average-result-speed')),500760,'terminal refresh recalculated final average');
  },
  async 'same-millisecond updates do not divide by zero or extrapolate a frame'() {
    const f=fixture(); f.clock({monoMS:10,wallMS:10});
    for(let i=0;i<20;i++) f.ui.setSnapshot(snapshot({completed:i,succeeded:i}));
    assert.equal(f.get('hourly-speed').textContent,'采样中');
    assert.ok(!/Infinity|NaN/.test(f.doc.textContent));
  },
  async 'Date fallback resets after wall-clock rollback instead of retaining future samples'() {
    const f=fixture({monotonic:false}); f.clock({wallMS:10000}); f.ui.setSnapshot(snapshot({completed:100,succeeded:100}));
    f.clock({wallMS:11000}); f.ui.setSnapshot(snapshot({completed:110,succeeded:110})); assert.equal(numeric(f.get('hourly-speed')),36000);
    f.clock({wallMS:9000}); f.ui.setSnapshot(snapshot({completed:111,succeeded:111})); assert.equal(f.get('hourly-speed').textContent,'采样中');
    f.clock({wallMS:9999}); f.ui.setSnapshot(snapshot({completed:120,succeeded:120})); assert.equal(f.get('hourly-speed').textContent,'采样中');
    f.clock({wallMS:10000}); f.ui.setSnapshot(snapshot({completed:121,succeeded:121})); assert.equal(numeric(f.get('hourly-speed')),36000);
  },
  async 'monotonic sampling ignores a client wall-clock jump'() {
    const f=fixture(); f.clock({monoMS:10000,wallMS:10000}); f.ui.setSnapshot(snapshot({completed:100,succeeded:100}));
    f.clock({monoMS:11000,wallMS:-100000}); f.ui.setSnapshot(snapshot({completed:200,succeeded:200}));
    assert.equal(numeric(f.get('hourly-speed')),360000);
  },
  async 'new run and regressed result counter both reset rate samples'() {
    const f=fixture(); f.clock({monoMS:0,wallMS:0}); f.ui.setSnapshot(snapshot({completed:1000,succeeded:1000}));
    f.clock({monoMS:2000,wallMS:2000}); f.ui.setSnapshot(snapshot({completed:1100,succeeded:1100})); assert.equal(numeric(f.get('hourly-speed')),180000);
    f.clock({monoMS:2010,wallMS:2010}); f.ui.setSnapshot(snapshot({id:'fixture-run-b',completed:90000,succeeded:90000})); assert.equal(f.get('hourly-speed').textContent,'采样中');
    f.clock({monoMS:3010,wallMS:3010}); f.ui.setSnapshot(snapshot({id:'fixture-run-b',completed:90010,succeeded:90010})); assert.equal(numeric(f.get('hourly-speed')),36000);
    f.clock({monoMS:4010,wallMS:4010}); f.ui.setSnapshot(snapshot({id:'fixture-run-b',completed:5,succeeded:5})); assert.equal(f.get('hourly-speed').textContent,'采样中');
  },
  async 'a polling gap over five seconds waits for a new valid window'() {
    const f=fixture(); f.clock({monoMS:0,wallMS:0}); f.ui.setSnapshot(snapshot({completed:100,succeeded:100}));
    f.clock({monoMS:6000,wallMS:6000}); f.ui.setSnapshot(snapshot({completed:200,succeeded:200})); assert.equal(f.get('hourly-speed').textContent,'采样中');
    f.clock({monoMS:7000,wallMS:7000}); f.ui.setSnapshot(snapshot({completed:300,succeeded:300})); assert.equal(numeric(f.get('hourly-speed')),360000);
  },
  async 'unknown provisional state does not poison later running and final average'() {
    const f=fixture(); f.ui.setSnapshot(snapshot({status:'future_status',completed:5,succeeded:5}));
    assert.equal(numeric(f.get('hourly-speed')),0);
    f.clock({monoMS:5000,wallMS:5000}); f.ui.setSnapshot(snapshot({completed:10,succeeded:10}));
    f.clock({monoMS:10000,wallMS:10000}); f.ui.setSnapshot(snapshot({status:'completed',completed:10,succeeded:10,finished_at:'2026-11-28T00:00:10.000Z'}));
    assert.equal(numeric(f.get('average-result-speed')),3600);
  },
  async 'missing or invalid terminal duration is unavailable rather than wall-time extrapolated'() {
    const f=fixture(); f.clock({monoMS:100000,wallMS:100000}); f.ui.setSnapshot(snapshot({status:'canceled',completed:10,succeeded:10}));
    assert.equal(numeric(f.get('hourly-speed')),0); assert.match(f.get('average-result-speed').textContent,/不可用|—/);
    f.clock({monoMS:200000,wallMS:200000}); f.ui.setSnapshot(snapshot({status:'canceled',completed:10,succeeded:10}));
    assert.match(f.get('average-result-speed').textContent,/不可用|—/);
  },
  async 'diagnostic snapshot ring is capped at 200 and identical terminal refresh is deduplicated'() {
    const f=fixture();
    for(let i=0;i<255;i++){f.clock({monoMS:i*1000,wallMS:i*1000});f.ui.setSnapshot(snapshot({completed:i,succeeded:i}));}
    assert.equal(diagnostics(f).snapshots.length,200);
    const g=fixture(); const final=snapshot({status:'canceled',completed:100064,succeeded:12392,failed:1518,canceled:86154,finished_at:'2026-11-28T00:01:40.000Z'});
    g.ui.setSnapshot(final); const length=diagnostics(g).snapshots.length;
    for(let i=0;i<30;i++){g.clock({monoMS:i*1000,wallMS:i*1000});g.ui.setSnapshot(final);}
    assert.equal(diagnostics(g).snapshots.length,length,'repeated terminal refresh appended duplicate diagnostic entries');
  },
  async 'diagnostic export uses only safe aggregate allowlist and never touches forbidden fields'() {
    const f=fixture(); assert.equal(typeof f.ui.getResultTelemetry,'function','result metric function missing'); assert.equal(typeof f.ui.recordDebugSnapshot,'function','safe ring recorder missing');
    const canary='CANARY_PRIVATE_EMAIL_PASSWORD_PROXY_HEADER_718';
    const candidate={id:canary,status:canary,started_at:EPOCH,finished_at:'2026-11-28T00:01:40.000Z',completed:10,succeeded:2,failed:1,canceled:7,verification_statuses:JSON.parse('{"valid":2,"'+canary+'":7,"constructor":3,"__proto__":4}')};
    for(const key of ['tasks','account','accounts','password','url','proxy','proxy_api_url','device_id','headers','token','detail']) Object.defineProperty(candidate,key,{enumerable:true,get(){throw Error('forbidden field accessed: '+key);}});
    const metric=f.ui.getResultTelemetry(candidate); f.ui.recordDebugSnapshot(candidate,metric);
    const payload=diagnostics(f), text=JSON.stringify(payload); assert.ok(!text.includes(canary));
    const entry=payload.snapshots[0]; assert.deepEqual(Object.keys(entry).sort(),['timestamp','runId','status','elapsed_ms','processed','terminal','canceled','rate','status_counts'].sort());
    assert.match(entry.runId,/^run-\d+$/); assert.equal(entry.status,'unknown'); assert.equal(entry.status_counts.unknown,14);
    assert.ok(!Object.hasOwn(entry.status_counts,'constructor')); assert.ok(!Object.hasOwn(entry.status_counts,'__proto__'));
    assert.equal(entry.processed,3); assert.equal(entry.canceled,7); assert.equal(f.storageWrites.length,0);
  },
  async 'explicit debug download is local JSON with cleanup and no API task request'() {
    const f=fixture(); f.ui.setSnapshot(snapshot({completed:1,succeeded:1})); const before=f.requests.length;
    await f.click('download-debug'); assert.equal(f.blobs.length,1); assert.equal(f.downloads.length,1);
    const payload=JSON.parse(await f.blobs[0].text()); assert.ok(Array.isArray(payload.snapshots));
    assert.ok(f.downloads[0].filename.endsWith('.json')); assert.equal(f.revoked.length,1);
    assert.equal(f.requests.length,before,'download made an API request'); assert.equal(f.storageWrites.length,0);
    assert.ok(!f.requests.some(item=>item.url==='/api/runs'));
  },
};
(async()=>{let failed=0;for(const[name,test]of Object.entries(scenarios)){try{await test();console.log(`PASS ${name}`);}catch(error){failed++;console.log(`FAIL ${name}: ${error.message}`);}}console.log(`RESULT ${Object.keys(scenarios).length-failed}/${Object.keys(scenarios).length} passed (offline telemetry fixtures; no real networking)`);process.exitCode=failed?1:0;})();
