'use strict';
// Offline local DOM/response fixtures only: no account execution or real networking.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const root = path.resolve(process.argv[2] || process.cwd());
const PRIMARY = new Set(['locked', 'security_lock', 'need_2fa', 'verification_code', 'not_found', 'timeout', 'valid', 'wrong_password']);
const decode = text => String(text).replace(/&quot;/g, '"').replace(/&amp;/g, '&').replace(/&lt;/g, '<').replace(/&gt;/g, '>').replace(/&#39;/g, "'");

function fixture() {
  const ids = new Map();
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
    click() { return this.fire('click'); }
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
  const context = {Intl, Date, console, AbortController, AbortSignal, URL, URLSearchParams, window,
    localStorage: storage, sessionStorage: storage,
    document: {hidden: false, get activeElement() { return activeElement; }, getElementById: get, addEventListener() {}, querySelectorAll: selector => doc.querySelectorAll(selector), querySelector: selector => doc.querySelector(selector), createDocumentFragment: () => new Element('#fragment'), createElement: tag => new Element(tag)},
    setTimeout() { return 1; }, clearTimeout() {}, setInterval() {},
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
  source = source.replace(marker, '  globalThis.observabilityUI = {setSnapshot, filteredTasks, renderTasks, setFormState, loadConfig, redact};\n  return;');
  vm.runInNewContext(source, context, {filename: path.join(root, 'internal/server/web/app.js')});
  const settle = async () => { for (let i = 0; i < 4; i++) await new Promise(resolve => setImmediate(resolve)); };
  return {ui: context.observabilityUI, get, doc, requests, storageWrites,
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
const scenarios = {
  async 'standalone device pool submits target and bounded registration workers'() {
    const f = fixture();
    f.handler(async (url, options) => {
      if (url === '/api/config') return {proxy_configured: true, proxy_saved: true, verifier_available: true};
      if (url === '/api/devices') return {available: 4, idle: 4, registered: 4, in_use: 0, registering: 0, source: 'persistent_store'};
      if (url === '/api/devices/build' && options.method === 'POST') return {available: 4, idle: 4, registered: 4, in_use: 0, registering: 3, source: 'device_build', build_status: 'running', target: 10, completed: 4, failed: 0, workers: 3};
      throw new Error(`unexpected offline fixture request ${url}`);
    });
    await f.ui.loadConfig(); await f.settle();
    f.get('device-pool-target').value = '10'; f.get('register-workers').value = '3';
    await f.click('build-devices');
    const posts = f.requests.filter(item => item.url === '/api/devices/build' && item.method === 'POST');
    assert.equal(posts.length, 1); const payload = JSON.parse(posts[0].body);
    assert.equal(payload.target, 10); assert.equal(payload.register_workers, 3); assert.equal(payload.anisette_proxy, false);
    assert.match(f.get('device-clear-status').textContent, /4 \/ 10/);
    assert.equal(f.get('build-devices').disabled, true); assert.ok(!f.requests.some(item => item.url === '/api/runs'));
  },
  async 'account submit adapts requested 1000 concurrency to 555 accounts'() {
    const f = fixture();
    f.handler(async (url) => {
      if (url === '/api/config') return {proxy_configured: true, proxy_saved: false, verifier_available: true};
      if (url === '/api/devices') return {available: 0, idle: 0, registered: 0, in_use: 0, registering: 0};
      if (url === '/api/runs') return run({id: 'adapted-run', status: 'completed', phase: 'finished', total: 555, concurrency: 555, completed: 555, succeeded: 555, failed: 0, finished_at: '2026-11-28T00:00:01Z'});
      throw new Error(`unexpected offline fixture request ${url}`);
    });
    await f.ui.loadConfig(); await f.settle();
    f.get('proxy-url').value = 'https://proxy-fixture.invalid/pool';
    f.get('accounts-input').value = Array.from({length: 555}, (_, index) => `fixture-${index}@example.test----secret`).join('\n');
    f.get('concurrency').value = '1000';
    await f.get('run-form').fire('submit'); await f.settle();
    const posts = f.requests.filter(item => item.url === '/api/runs' && item.method === 'POST');
    assert.equal(posts.length, 1, 'adapted account run must be submitted once');
    const payload = JSON.parse(posts[0].body);
    assert.equal(payload.accounts.length, 555); assert.equal(payload.concurrency, 555);
    assert.ok(!f.get('form-message').textContent.includes('并发数不能大于账号数'));
  },
  async 'other count expands into raw-code breakdown and collapses'() {
    const f = fixture(); f.ui.setSnapshot(mixed());
    assert.equal(f.get('verdict-other').textContent, '4');
    assert.equal(f.get('other-details').hidden, true);
    await f.click('verdict-other-button'); assert.equal(f.get('other-details').hidden, false);
    const text = f.get('other-breakdown').textContent;
    for (const code of ['error', 'needs_setup', 'future_status']) assert.ok(text.includes(code), `breakdown must retain raw status ${code}`);
    assert.match(text, /2/); assert.match(text, /1/);
    await f.click('verdict-other-button'); assert.equal(f.get('other-details').hidden, true);
    assert.equal(f.requests.length, 0, 'expanding local counts must not start any request');
  },
  async 'other filter includes mixed conclusive errors and unknown without dropping records'() {
    const f = fixture(); f.ui.setSnapshot(mixed()); await f.click('filter-other');
    assert.equal(f.get('status-filter').value, 'verdict:other');
    assert.equal(f.selectedIDs(), '3,4,5,6');
    assert.equal(f.ui.filteredTasks().length, Number(f.get('verdict-other').textContent));
  },
  async 'other filter excludes empty pending statuses and every primary category'() {
    const f = fixture(); const codes = [...PRIMARY, '', undefined, 'future_status'];
    f.ui.setSnapshot(run({tasks: codes.map((code, index) => ({id: index + 1, status: 'queued', verification_status: code})), verification_statuses: {future_status: 1}}));
    await f.click('filter-other'); assert.equal(f.selectedIDs(), String(codes.length));
  },
  async 'other detail selector filters individual raw codes and all restores full group'() {
    const f = fixture(); f.ui.setSnapshot(mixed()); await f.click('filter-other');
    const select = f.get('other-detail-filter');
    select.value = 'needs_setup'; await select.fire('change'); await f.settle(); assert.equal(f.selectedIDs(), '4');
    select.value = 'future_status'; await select.fire('change'); await f.settle(); assert.equal(f.selectedIDs(), '5');
    select.value = 'all'; await select.fire('change'); await f.settle(); assert.equal(f.selectedIDs(), '3,4,5,6');
  },
  async 'count-only polling preserves other select options and category button identities'() {
    const f = fixture(); f.ui.setSnapshot(mixed());
    const select = f.get('other-detail-filter');
    const options = new Map(select.options.map(option => [option.value, option]));
    const button = f.get('other-breakdown').querySelectorAll('button').find(node => node.textContent.includes('error'));
    assert.ok(button, 'error category button missing'); const amount = button.querySelector('strong');
    select.value = 'needs_setup'; await select.fire('change'); select.focus();
    f.ui.setSnapshot({...mixed(), verification_statuses: {valid: 1, timeout: 1, error: 3, needs_setup: 4, future_status: 10}});
    for (const option of select.options) assert.ok(option === options.get(option.value), `count update rebuilt option ${option.value}`);
    assert.ok(f.get('other-breakdown').querySelectorAll('button').find(node => node.textContent.includes('error')) === button, 'count update replaced category button');
    assert.ok(button.querySelector('strong') === amount); assert.equal(amount.textContent, '3');
    assert.equal(select.value, 'needs_setup'); assert.ok(options.get('future_status').textContent.includes('10'));
    assert.equal(f.doc.contains(button), true); assert.equal(f.get('verdict-other').textContent, '17');
  },
  async 'manual top-level other selection clears hidden subtype and opens its controls'() {
    const f = fixture(); f.ui.setSnapshot(mixed()); await f.click('verdict-other-button');
    const select = f.get('other-detail-filter'); select.value = 'needs_setup'; await select.fire('change');
    assert.equal(f.selectedIDs(), '4'); await f.click('verdict-other-button'); assert.equal(f.get('other-details').hidden, true);
    const status = f.get('status-filter'); status.value = 'all'; await status.fire('change');
    status.value = 'verdict:other'; await status.fire('change');
    assert.equal(select.value, 'all', 'hidden subtype leaked into top-level other filter');
    assert.equal(f.selectedIDs(), '3,4,5,6'); assert.equal(f.get('other-details').hidden, false);
  },
  async 'result details expose full text only through disclosure and redact sensitive fields'() {
    const f = fixture(); const tail = 'END_FIXTURE_DETAIL';
    const detail = `https://fixture_user:fixture_password_73@proxy-fixture.invalid/p?token=fixture_token_47 password=fixture_pass_69 ${'diagnostic-item '.repeat(35)}${tail}`;
    f.ui.setSnapshot(run({tasks: [{id: 1, status: 'failed', verification_status: 'error', error_code: 'verification_error', detail, error: 'fixture error'}], verification_statuses: {error: 1}}));
    const body = f.get('task-body'), disclosure = body.querySelector('details');
    assert.ok(disclosure, 'error/detail cell must have details disclosure');
    assert.ok(disclosure.querySelector('summary'), 'details must have an accessible summary');
    assert.ok(disclosure.textContent.includes(tail), 'full detail was truncated before its end');
    assert.ok(disclosure.textContent.includes('verification_error'), 'raw error code missing');
    for (const secret of ['fixture_user', 'fixture_password_73', 'fixture_token_47', 'fixture_pass_69']) assert.ok(!body.textContent.includes(secret), `unredacted fixture secret ${secret}`);
    assert.ok(body.textContent.includes('***'), 'redaction marker missing');
  },
  async 'verification attempts show total time and same endpoint retry without exposing endpoint'() {
    const f = fixture();
    f.ui.setSnapshot(run({tasks: [{
      id: 1, account: 'safe-fixture', status: 'failed', verification_status: 'error',
      verification_kind: 'network', verification_stage: 'init', attempt: 3,
      latency_ms: 818, total_elapsed_ms: 9500, detail: '网络或协议阶段失败',
      verification_attempts: [
        {attempt: 1, status: 'error', kind: 'network', stage: 'init', attempt_ms: 1000, check_ms: 818, proxy_action: 'reacquired', proxy_relation: 'first', decision: 'retry_reacquire_proxy'},
        {attempt: 2, status: 'error', kind: 'protocol', stage: 'complete', attempt_ms: 2100, check_ms: 1531, proxy_action: 'reacquired', proxy_relation: 'same', decision: 'retry_same_proxy', proxy: 'socks5://fixture_user:fixture_secret@192.0.2.9:1080'},
        {attempt: 3, status: 'error', kind: 'network', stage: 'init', attempt_ms: 1300, check_ms: 1262, proxy_action: 'reacquired', proxy_relation: 'changed', decision: 'exhausted'},
      ],
    }], verification_statuses: {error: 1}}));
    assert.equal(f.get('col-duration').textContent, '总耗时');
    const row = f.get('task-body').querySelector('tr');
    assert.ok(row, 'verification row missing');
    assert.ok(row.children[4].textContent.includes('9,500'), `duration cell did not use total: ${row.children[4].textContent}`);
    assert.ok(!row.children[4].textContent.includes('818'), 'duration cell still uses last protocol latency');
    const detail = row.querySelector('.result-detail-body').textContent;
    for (const expected of ['账号总耗时：9,500 ms', '末次协议耗时：818 ms', '尝试 1', '尝试 2', '尝试 3', '与上次端点相同', '同一代理租约继续重试', '与上次端点不同', '不代表公网出口 IP']) assert.ok(detail.includes(expected), `attempt detail missing ${expected}`);
    for (const secret of ['fixture_user', 'fixture_secret', '192.0.2.9', '1080']) assert.ok(!detail.includes(secret), `attempt detail exposed ignored endpoint field ${secret}`);
  },
  async 'canceled verification uses localized task state instead of raw verdict code'() {
    const f = fixture();
    f.ui.setSnapshot(run({status: 'canceled', completed: 1, canceled: 1, tasks: [{id: 1, account: 'safe-fixture', status: 'canceled', verification_status: 'canceled', attempt: 1, total_elapsed_ms: 4}], verification_statuses: {}}));
    const row = f.get('task-body').querySelector('tr');
    assert.equal(row.children[1].textContent, '已取消');
    assert.ok(!row.children[1].textContent.includes('canceled'));
  },
  async 'expanded result survives same-run snapshot refresh but resets for a new run'() {
    const f = fixture(); f.ui.setSnapshot(mixed());
    const first = f.get('task-body').querySelector('details');
    assert.ok(first, 'result disclosure missing');
    first.open = true; await first.fire('toggle');
    f.ui.setSnapshot(mixed());
    assert.equal(f.get('task-body').querySelector('details').open, true, 'poll refresh unexpectedly collapsed an open result');
    f.ui.setSnapshot({...mixed(), id: 'offline-ui-new-run'});
    assert.equal(Boolean(f.get('task-body').querySelector('details').open), false, 'new run inherited an old run disclosure');
  },
  async 'refresh of saved config permits blank proxy and shows save state'() {
    const f = fixture();
    f.handler(async url => url === '/api/config' ? {proxy_configured: true, proxy_saved: true, verifier_available: true} : {available: 0, idle: 0, registered: 0});
    await f.ui.loadConfig(); await f.settle();
    assert.equal(f.get('proxy-url').required, false); assert.equal(f.get('proxy-url').value, '');
    assert.ok(f.get('proxy-save-status').textContent.trim(), 'saved configuration status missing');
    assert.equal(f.get('forget-proxy').disabled, false); assert.equal(f.storageWrites.length, 0);
  },
  async 'save sends only URL to local API then clears browser input without storage'() {
    const f = fixture(); const url = 'https://proxy-fixture.invalid/pool?token=fixture_secret_81';
    f.get('proxy-url').value = url;
    f.handler(async (endpoint, options) => endpoint === '/api/settings/proxy' && options.method === 'PUT' ? {proxy_configured: true, proxy_saved: true} : endpoint === '/api/config' ? {proxy_configured: true, proxy_saved: true, verifier_available: true} : {available: 0, idle: 0, registered: 0});
    await f.click('save-proxy'); const puts = f.requests.filter(item => item.url === '/api/settings/proxy' && item.method === 'PUT');
    assert.equal(puts.length, 1, 'one explicit save must issue exactly one PUT');
    const payload = JSON.parse(puts[0].body); assert.deepEqual(Object.keys(payload), ['proxy_api_url']); assert.equal(payload.proxy_api_url, url);
    assert.equal(f.get('proxy-url').value, ''); assert.equal(f.get('proxy-url').required, false);
    assert.equal(f.storageWrites.length, 0, 'proxy URL must not be saved to browser storage');
    assert.ok(!f.doc.textContent.includes('fixture_secret_81'), 'save confirmation leaked credential');
    assert.ok(!f.requests.some(item => item.url === '/api/runs'), 'saving must not start a task');
  },
  async 'forget uses DELETE and updates blank-input requirement when no fallback exists'() {
    const f = fixture(); let configured = true;
    f.handler(async (url, options) => {
      if (url === '/api/settings/proxy' && options.method === 'DELETE') { configured = false; return {proxy_configured: false, proxy_saved: false}; }
      if (url === '/api/config') return {proxy_configured: configured, proxy_saved: configured, verifier_available: true};
      return {available: 0, idle: 0, registered: 0};
    });
    await f.ui.loadConfig(); await f.settle(); await f.click('forget-proxy');
    const deletes = f.requests.filter(item => item.url === '/api/settings/proxy' && item.method === 'DELETE');
    assert.equal(deletes.length, 1); assert.ok(!deletes[0].body, 'forget must not send secret URL back');
    assert.equal(f.get('proxy-url').value, ''); assert.equal(f.get('proxy-url').required, true);
    assert.equal(f.storageWrites.length, 0);
  },
  async 'forget respects configured server fallback returned by API'() {
    const f = fixture(); let saved = true;
    f.handler(async (url, options) => {
      if (url === '/api/settings/proxy' && options.method === 'DELETE') { saved = false; return {proxy_configured: true, proxy_saved: false}; }
      if (url === '/api/config') return {proxy_configured: true, proxy_saved: saved, verifier_available: true};
      return {available: 0, idle: 0, registered: 0};
    });
    await f.ui.loadConfig(); await f.settle(); await f.click('forget-proxy');
    assert.equal(f.get('proxy-url').required, false); assert.equal(f.storageWrites.length, 0);
  },
  async 'older config response cannot undo a successful explicit save'() {
    const f = fixture(); let resolveConfig;
    f.handler(async (url, options) => {
      if (url === '/api/config') return new Promise(resolve => { resolveConfig = resolve; });
      if (url === '/api/settings/proxy' && options.method === 'PUT') return {proxy_configured: true, proxy_saved: true};
      return {available: 0, idle: 0, registered: 0};
    });
    const pending = f.ui.loadConfig();
    f.get('proxy-url').value = 'https://proxy-fixture.invalid/pool?token=offline_race_fixture';
    await f.click('save-proxy'); assert.equal(f.get('proxy-url').required, false);
    resolveConfig({proxy_configured: false, proxy_saved: false, verifier_available: true}); await pending; await f.settle();
    assert.equal(f.get('proxy-url').required, false, 'older config undid successful save');
    assert.equal(f.get('forget-proxy').hidden, false, 'older config hid saved state');
    assert.ok(!f.get('proxy-save-status').textContent.includes('尚未保存'), 'older config replaced save confirmation');
  },
  async 'older config response cannot resurrect an explicitly forgotten saved proxy'() {
    const f = fixture(); let configCalls = 0, resolveConfig;
    f.handler(async (url, options) => {
      if (url === '/api/config') {
        if (++configCalls === 1) return {proxy_configured: true, proxy_saved: true, verifier_available: true};
        return new Promise(resolve => { resolveConfig = resolve; });
      }
      if (url === '/api/settings/proxy' && options.method === 'DELETE') return {proxy_configured: false, proxy_saved: false};
      return {available: 0, idle: 0, registered: 0};
    });
    await f.ui.loadConfig(); await f.settle(); const pending = f.ui.loadConfig();
    await f.click('forget-proxy'); assert.equal(f.get('proxy-url').required, true);
    resolveConfig({proxy_configured: true, proxy_saved: true, verifier_available: true}); await pending; await f.settle();
    assert.equal(f.get('proxy-url').required, true, 'older config resurrected forgotten state');
    assert.equal(f.get('forget-proxy').hidden, true);
  },
  async 'save failure is visible and redacted without any task execution'() {
    const f = fixture(); f.get('proxy-url').value = 'https://proxy-fixture.invalid/pool?token=fixture_secret_82';
    f.handler(async () => ({fixtureStatus: 400, body: {error: 'rejected token=fixture_secret_82'}}));
    await f.click('save-proxy');
    const messages = [f.get('form-message'), f.get('proxy-save-status')];
    assert.ok(messages.some(node => !node.hidden && node.textContent.trim()), 'save failure must be visible');
    const text = messages.map(node => node.textContent).join(' ');
    assert.ok(!text.includes('fixture_secret_82')); assert.match(text, /\*\*\*/);
    assert.equal(f.storageWrites.length, 0); assert.ok(!f.requests.some(item => item.url === '/api/runs'));
  },
};
(async () => {
  let failed = 0;
  for (const [name, test] of Object.entries(scenarios)) {
    try { await test(); console.log(`PASS ${name}`); }
    catch (error) { failed++; console.log(`FAIL ${name}: ${error.message}`); }
  }
  console.log(`RESULT ${Object.keys(scenarios).length - failed}/${Object.keys(scenarios).length} passed (offline local fixtures; no real networking)`);
  process.exitCode = failed ? 1 : 0;
})();
