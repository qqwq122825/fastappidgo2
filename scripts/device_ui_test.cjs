'use strict';
// Offline DOM/response fixtures only. No service, accounts, proxies or network.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const root = path.resolve(process.argv[2] || path.join(__dirname, '..'));

function element(attrs = {}) {
  return {hidden: Boolean(attrs.hidden), value: '', textContent: '', style: {},
    className: attrs.class || '', disabled: false, listeners: {},
    addEventListener(name, fn) { this.listeners[name] = fn; },
    async fire(name) { if (this.listeners[name]) await this.listeners[name]({target: this}); },
    setAttribute(name, value) { this[name] = value; },
    append() {}, replaceChildren() {},
    querySelector() { return element(); },
  };
}
function fixture() {
  const html = fs.readFileSync(path.join(root, 'internal/server/web/index.html'), 'utf8');
  const nodes = [], ids = new Map();
  for (const match of html.matchAll(/<[a-z][^>]*>/gi)) {
    const attrs = {};
    for (const attr of match[0].matchAll(/([\w-]+)="([^"]*)"/g)) attrs[attr[1]] = attr[2];
    attrs.hidden = /\shidden(?:\s|>)/.test(match[0]);
    const node = element(attrs); nodes.push(node);
    if (attrs.id) ids.set(attrs.id, node);
  }
  const get = id => { assert.ok(ids.has(id), `missing DOM id ${id}`); return ids.get(id); };
  get('run-mode').value = 'account_verification'; get('status-filter').value = 'all';
  get('total').value = '1'; get('accounts-input').value = '';
  let fetchHandler = async () => ({available: 7, idle: 7, registered: 7, in_use: 0, registering: 0, source: 'persistent_store'});
  let confirmResult = true, confirmations = 0;
  const requests = [];
  const context = {Intl, Date, console, AbortController, AbortSignal,
    document: {hidden: false, getElementById: get, addEventListener() {},
      querySelectorAll(selector) { return nodes.filter(n => n.className.split(/\s+/).includes(selector.slice(1))); },
      createDocumentFragment: element, createElement: element},
    window: {addEventListener() {}, confirm() { confirmations++; return confirmResult; }}, setTimeout() { return 1; }, clearTimeout() {}, setInterval() {},
    fetch: async (url, options = {}) => {
      requests.push({url: String(url), ...options});
      const value = await fetchHandler(String(url), options);
      if (value && Object.hasOwn(value, 'fixtureStatus')) return {ok: value.fixtureStatus >= 200 && value.fixtureStatus < 300, status: value.fixtureStatus, json: async () => value.body};
      return {ok: true, status: 200, json: async () => value};
    },
  };
  const marker = '  renderTasks();\n  void loadConfig();';
  let source = fs.readFileSync(path.join(root, 'internal/server/web/app.js'), 'utf8');
  assert.ok(source.includes(marker), 'test bootstrap marker missing');
  source = source.replace(marker, '  globalThis.deviceUI = {setSnapshot, setFormState, refreshDeviceInventory, clearDevices};\n  return;');
  vm.runInNewContext(source, context, {filename: 'app.js'});
  return {ui: context.deviceUI, get, strip: nodes.find(n => n.className.split(/\s+/).includes('device-strip')), requests,
    handler(fn) { fetchHandler = fn; }, setConfirm(value) { confirmResult = value; }, confirmations: () => confirmations,
    calls: () => requests.length, async click(id) { await get(id).fire('click'); }};
}
function run(overrides = {}) {
  return {id: 'fixture-run', mode: 'account_verification', status: 'running', tasks: [], total: 1,
    started_at: '2026-11-28T00:00:00Z', device_available: 3, device_idle: 1,
    device_registered: 3, device_in_use: 2, device_registering: 0, ...overrides};
}
const scenarios = {
  async 'configuration shows inventory only'() {
    const f = fixture(); f.ui.setFormState(); await f.ui.refreshDeviceInventory();
    assert.equal(f.get('config-device-inventory').hidden, false);
    assert.equal(f.strip.hidden, true);
    assert.equal(f.get('config-device-available').textContent, '7');
  },
  async 'running shows one live panel'() {
    const f = fixture(); f.ui.setSnapshot(run());
    assert.equal(f.get('config-device-inventory').hidden, true);
    assert.equal(f.strip.hidden, false);
    for (const field of ['available', 'idle', 'registered', 'in-use', 'registering'])
      assert.equal(f.get(`config-device-${field}`).textContent, f.get(`device-${field}`).textContent);
    await f.ui.refreshDeviceInventory(); assert.equal(f.calls(), 0);
  },
  async 'late inventory cannot overwrite live snapshot'() {
    const f = fixture(); let resolve;
    f.handler(() => new Promise(done => { resolve = done; }));
    const pending = f.ui.refreshDeviceInventory();
    f.ui.setSnapshot(run());
    resolve({available: 99, idle: 99, registered: 99, source: 'persistent_store'});
    await pending;
    assert.equal(f.get('config-device-available').textContent, '3');
    assert.equal(f.get('device-available').textContent, '3');
  },
  async 'available zero is preserved'() {
    const f = fixture(); f.ui.setSnapshot(run({device_available: 0, device_registered: 5}));
    assert.equal(f.get('device-available').textContent, '0');
  },
  async 'late inventory failure cannot replace live source label'() {
    const f = fixture(); let reject;
    f.handler(() => new Promise((_, fail) => { reject = fail; }));
    const pending = f.ui.refreshDeviceInventory(); f.ui.setSnapshot(run());
    reject(new Error('offline fixture failure')); await pending;
    assert.equal(f.get('config-device-source').textContent, '当前任务实时状态');
  },
  async 'legacy missing available field falls back to registered'() {
    const f = fixture(); f.ui.setSnapshot(run({device_available: undefined, device_registered: 5}));
    assert.equal(f.get('device-available').textContent, '5');
  },
  async 'completion returns to current inventory'() {
    const f = fixture(); f.ui.setSnapshot(run()); f.ui.setSnapshot(run({status: 'completed'}));
    await new Promise(resolve => setImmediate(resolve));
    assert.equal(f.strip.hidden, true);
    assert.equal(f.get('config-device-inventory').hidden, false);
    assert.equal(f.get('config-device-available').textContent, '7');
    assert.equal(f.get('config-device-source').textContent, '本地持久化设备');
  },
  async 'proxy mode hides both device panels'() {
    const f = fixture(); f.get('run-mode').value = 'proxy_test'; f.ui.setFormState();
    assert.equal(f.strip.hidden, true);
    assert.equal(f.get('config-device-inventory').hidden, true);
  },
  async 'cancellation and mode switch restore configuration view'() {
    const f = fixture(); f.ui.setSnapshot(run()); f.ui.setSnapshot(run({status: 'canceled'}));
    await new Promise(resolve => setImmediate(resolve));
    f.get('run-mode').value = 'proxy_test'; f.ui.setFormState();
    assert.equal(f.strip.hidden, true); assert.equal(f.get('config-device-inventory').hidden, true);
    f.get('run-mode').value = 'account_verification'; f.ui.setFormState();
    assert.equal(f.strip.hidden, true); assert.equal(f.get('config-device-inventory').hidden, false);
    assert.equal(f.get('config-device-available').textContent, '7');
  },
  async 'active run disables clear without a delete request'() {
    const f = fixture(); f.ui.setSnapshot(run());
    assert.equal(f.get('clear-devices').disabled, true);
    await f.click('clear-devices');
    assert.equal(f.requests.some(item => item.url === '/api/devices' && item.method === 'DELETE'), false);
    assert.equal(f.confirmations(), 0);
  },
  async 'canceling confirmation sends no request'() {
    const f = fixture(); f.ui.setFormState(); f.setConfirm(false);
    await f.click('clear-devices');
    assert.equal(f.confirmations(), 1);
    assert.equal(f.requests.length, 0);
  },
  async 'successful clear immediately zeros inventory and reports count'() {
    const f = fixture(); f.ui.setFormState();
    f.handler(async (url, options) => {
      if (url === '/api/devices' && options.method === 'DELETE') return {cleared: 7, available: 0, idle: 0, registered: 0, in_use: 0, registering: 0, source: 'persistent_store'};
      throw new Error(`unexpected ${options.method || 'GET'} ${url}`);
    });
    await f.click('clear-devices');
    const deletes = f.requests.filter(item => item.url === '/api/devices' && item.method === 'DELETE');
    assert.equal(deletes.length, 1);
    for (const field of ['available', 'idle', 'registered', 'in-use', 'registering']) assert.equal(f.get(`config-device-${field}`).textContent, '0');
    assert.match(f.get('device-clear-status').textContent, /已清空 7 个设备/);
    assert.match(f.get('device-clear-status').textContent, /重新注册/);
    assert.ok(f.get('device-clear-status').className.includes('success'));
    assert.equal(f.requests.some(item => item.url === '/api/runs'), false);
  },
  async 'clear failure preserves inventory and shows server error'() {
    const f = fixture(); f.ui.setFormState(); await f.ui.refreshDeviceInventory();
    f.handler(async (url, options) => options.method === 'DELETE' ? {fixtureStatus: 409, body: {error: '已有任务运行中，无法清空设备'}} : {available: 7, idle: 7, registered: 7, in_use: 0, registering: 0, source: 'persistent_store'});
    await f.click('clear-devices');
    assert.equal(f.get('config-device-registered').textContent, '7');
    assert.match(f.get('device-clear-status').textContent, /清空失败/);
    assert.match(f.get('device-clear-status').textContent, /已有任务运行中/);
    assert.ok(f.get('device-clear-status').className.includes('error'));
  },
  async 'late pre-clear inventory cannot overwrite cleared zeros'() {
    const f = fixture(); f.ui.setFormState(); let resolveInventory;
    f.handler((url, options) => options.method === 'DELETE'
      ? Promise.resolve({cleared: 4, available: 0, idle: 0, registered: 0, in_use: 0, registering: 0, source: 'persistent_store'})
      : new Promise(resolve => { resolveInventory = resolve; }));
    const pending = f.ui.refreshDeviceInventory();
    await f.click('clear-devices');
    resolveInventory({available: 99, idle: 99, registered: 99, in_use: 0, registering: 0, source: 'persistent_store'});
    await pending;
    assert.equal(f.get('config-device-registered').textContent, '0');
    assert.equal(f.get('config-device-source').textContent, '本地持久化设备');
  },
};
(async () => {
  let failed = 0;
  for (const [name, test] of Object.entries(scenarios)) {
    try { await test(); console.log(`PASS ${name}`); }
    catch (error) { failed++; console.log(`FAIL ${name}: ${error.message}`); }
  }
  console.log(`RESULT ${Object.keys(scenarios).length - failed}/${Object.keys(scenarios).length} passed (offline fixtures)`);
  process.exitCode = failed ? 1 : 0;
})();
