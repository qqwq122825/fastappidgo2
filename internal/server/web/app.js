'use strict';

(() => {
  const $ = (id) => document.getElementById(id);
  const PAGE_SIZE = 50;
  const POLL_INTERVAL = 1000;
  const RATE_WINDOW_MS = 5000;
  const RATE_MIN_WINDOW_MS = 1000;
  const DEBUG_SNAPSHOT_LIMIT = 200;
  const ACTIVE_STATES = new Set(['fetching_proxy', 'connecting', 'requesting', 'retrying']);
  const STATUS_LABELS = {
    queued: '排队中', fetching_proxy: '从代理池取用', connecting: '连接代理',
    requesting: '请求目标', retrying: '等待重试', succeeded: '成功', failed: '失败', canceled: '已取消',
  };
  const VERIFICATION_LABELS = {
    valid: '有效', wrong_password: '密码错误', locked: '已锁定', security_lock: '安全锁定',
    not_found: '账号不存在', need_2fa: '双重验证', need_mac: '需要真机（旧状态）', needs_setup: '需要设置',
    verification_code: '验证码', security_repair: '安全修复', repair_unspecified: '待细分',
    timeout: '超时', error: '错误', web_error: 'Web 复核错误',
  };
  const PRIMARY_VERDICTS = new Set(['locked', 'security_lock', 'need_2fa', 'verification_code', 'not_found', 'timeout', 'valid', 'wrong_password']);
  const DEBUG_STATUSES = new Set(['running', 'completed', 'canceled']);
  const DEBUG_VERDICTS = new Set(Object.keys(VERIFICATION_LABELS));
  const RUN_LABELS = {importing: '正在导入', running: '进行中', completed: '已完成', canceled: '已取消', failed: '已失败'};
  const form = $('run-form');
  const commonFields = ['run-mode', 'proxy-url', 'concurrency', 'timeout', 'attempts'];
  const proxyFields = ['target-url', 'total', 'proxy-count-input', 'response-mode', 'proxy-ttl'];
  const verificationFields = ['saved-accounts-file', 'accounts-file', 'accounts-input', 'device-max-uses', 'header-max-uses', 'register-workers', 'verify-web', 'anisette-proxy'];
  const numberFormat = new Intl.NumberFormat('zh-CN');
  let currentRun = null;
  let page = 1;
  let pollTimer = null;
  let pollController = null;
  let requestGeneration = 0;
  let submitting = false;
  let canceling = false;
  let serverConfigured = false;
  let verifierAvailable = false;
  let selectedAccountFile = null;
  let updatingAccountPreview = false;
  let speedSamples = [];
  let speedRunID = null;
  let speedClockKind = null;
  let terminalTelemetry = null;
  const debugSnapshots = [];
  let debugRunSource = null;
  let debugRunSequence = 0;
  let debugRunLabel = '';
  let lastDebugSignature = '';
  let deviceInventoryBusy = false;
  let deviceClearing = false;
  let deviceBuilding = false;
  let deviceInventoryRevision = 0;
  let otherExpanded = false;
  let proxySaving = false;
  let proxySettingsRevision = 0;
  let serverSaved = false;
  let otherBreakdownSignature = '';
  const otherCategoryNodes = new Map();
  const expandedTaskDetails = new Set();

  function count(value) { return Number.isFinite(Number(value)) ? Math.max(0, Number(value)) : 0; }
  function format(value) { return numberFormat.format(count(value)); }
  function verificationMode() { return $('run-mode').value === 'account_verification'; }
  function savedAccountFileID() { return $('saved-accounts-file').value; }
  function savedAccountCount() {
    const option = $('saved-accounts-file').selectedOptions[0];
    return option ? Number(option.dataset.accounts || 0) : 0;
  }
  function isOtherVerdict(code) { return typeof code === 'string' && code.length > 0 && !PRIMARY_VERDICTS.has(code); }
  function renderOtherDetails() {
    const verifying = currentRun && currentRun.mode === 'account_verification';
    const entries = Object.entries(verifying ? currentRun.verification_statuses || {} : {})
      .filter(([key, value]) => isOtherVerdict(key) && count(value) > 0)
      .sort((a, b) => count(b[1]) - count(a[1]) || a[0].localeCompare(b[0]));
    // Counts change on each poll; keep controls and their native focus/popup
    // state intact unless the run or the set of categories actually changes.
    const signature = JSON.stringify([currentRun && currentRun.id, entries.map(([key]) => key).sort()]);
    if (signature !== otherBreakdownSignature) {
      const previous = $('other-detail-filter').value;
      otherCategoryNodes.clear();
      const all = document.createElement('option');
      all.value = 'all'; all.textContent = '全部其他类别';
      $('other-detail-filter').replaceChildren(all);
      const fragment = document.createDocumentFragment();
      entries.forEach(([key]) => {
        const name = VERIFICATION_LABELS[key] || '未识别状态';
        const code = redact(key).slice(0, 120);
        const button = document.createElement('button');
        button.type = 'button'; button.className = 'other-category';
        const label = document.createElement('span'); label.textContent = `${name} · ${code}`;
        const amount = document.createElement('strong');
        button.append(label, amount);
        button.addEventListener('click', () => { $('other-detail-filter').value = key; filterOtherResults(); });
        fragment.append(button);
        const option = document.createElement('option'); option.value = key;
        $('other-detail-filter').append(option);
        otherCategoryNodes.set(key, {amount, option, name, code});
      });
      if (!entries.length) {
        const empty = document.createElement('p'); empty.textContent = '当前没有“其他”结果。'; fragment.append(empty);
      }
      $('other-breakdown').replaceChildren(fragment);
      $('other-detail-filter').value = entries.some(([key]) => key === previous) ? previous : 'all';
      otherBreakdownSignature = signature;
    }
    entries.forEach(([key, value]) => {
      const nodes = otherCategoryNodes.get(key);
      nodes.amount.textContent = format(value);
      nodes.option.textContent = `${nodes.name} (${nodes.code}) · ${format(value)}`;
    });
    const visible = verifying ? currentRun.tasks.filter(task => isOtherVerdict(task.verification_status)).length : 0;
    const total = entries.reduce((sum, [, value]) => sum + count(value), 0);
    $('other-count-note').textContent = `本轮汇总 ${format(total)} 条；当前快照可查看 ${format(visible)} 条。具体说明在下方记录中展开，数量不同表示快照明细不完整，不会补造记录。`;
    $('other-details').hidden = !verifying || !otherExpanded;
    $('verdict-other-button').setAttribute('aria-expanded', String(!$('other-details').hidden));
  }
  function filterOtherResults() {
    $('status-filter').value = 'verdict:other'; page = 1; refreshTaskPage();
    $('results-title').scrollIntoView?.({behavior: 'smooth', block: 'start'});
  }
  function resultClock() {
    if (typeof performance !== 'undefined' && typeof performance.now === 'function') {
      const at = performance.now();
      if (Number.isFinite(at)) return {at, kind: 'monotonic'};
    }
    return {at: Date.now(), kind: 'wall'};
  }
  function resultElapsedMS(run, stopped) {
    const started = new Date(run.started_at).getTime();
    const ended = stopped ? new Date(run.finished_at).getTime() : Date.now();
    return Number.isFinite(started) && Number.isFinite(ended) && ended >= started ? ended - started : null;
  }
  function getResultTelemetry(run) {
    const processed = count(run.succeeded) + count(run.failed);
    const terminal = count(run.completed);
    const canceled = count(run.canceled);
    if (speedRunID !== run.id) {
      speedRunID = run.id; speedClockKind = null; speedSamples = []; terminalTelemetry = null;
    }
    if (!runActive(run)) {
      speedSamples = [];
      if (!terminalTelemetry) {
        const elapsedMS = resultElapsedMS(run, true);
        const average = elapsedMS > 0 ? processed * 3600000 / elapsedMS : null;
        terminalTelemetry = {elapsedMS, averagePerHour: Number.isFinite(average) ? average : null};
      }
      return {processed, terminal, canceled, currentPerHour: 0, averagePerHour: terminalTelemetry.averagePerHour, elapsedMS: terminalTelemetry.elapsedMS, state: 'stopped'};
    }
    // A future/unknown state may precede running. Do not let that provisional
    // stopped view poison the eventual, confirmed terminal average.
    terminalTelemetry = null;
    const clock = resultClock();
    const previous = speedSamples[speedSamples.length - 1];
    if (speedClockKind !== clock.kind || (previous && (clock.at < previous.at || processed < previous.processed))) speedSamples = [];
    speedClockKind = clock.kind;
    speedSamples = speedSamples.filter(sample => clock.at - sample.at >= 0 && clock.at - sample.at <= RATE_WINDOW_MS);
    const latest = speedSamples[speedSamples.length - 1];
    if (latest && latest.at === clock.at) latest.processed = processed;
    else speedSamples.push({at: clock.at, processed});
    // Polls normally arrive once a second; also bound manual-refresh bursts.
    if (speedSamples.length > DEBUG_SNAPSHOT_LIMIT) speedSamples.splice(0, speedSamples.length - DEBUG_SNAPSHOT_LIMIT);
    const oldest = speedSamples[0];
    const windowMS = clock.at - oldest.at;
    const rate = windowMS >= RATE_MIN_WINDOW_MS ? (processed - oldest.processed) * 3600000 / windowMS : null;
    const currentPerHour = Number.isFinite(rate) && rate >= 0 ? rate : null;
    return {processed, terminal, canceled, currentPerHour, averagePerHour: null, elapsedMS: resultElapsedMS(run, false), state: currentPerHour === null ? 'sampling' : 'running'};
  }
  function debugCounter(value) {
    return typeof value === 'number' && Number.isFinite(value) ? Math.min(Number.MAX_SAFE_INTEGER, Math.max(0, Math.floor(value))) : 0;
  }
  function recordDebugSnapshot(run, telemetry) {
    // Deliberately read only aggregate fields. Never enumerate a run, its tasks,
    // accounts, request text, proxy URLs, headers, or device identities.
    if (debugRunSource !== run.id) {
      debugRunSource = run.id; debugRunLabel = `run-${++debugRunSequence}`;
    }
    const status_counts = {};
    DEBUG_VERDICTS.forEach(key => { status_counts[key] = 0; });
    status_counts.unknown = 0;
    const verdicts = run.verification_statuses;
    if (verdicts && typeof verdicts === 'object' && !Array.isArray(verdicts)) {
      Object.keys(verdicts).forEach(key => {
        const value = debugCounter(verdicts[key]);
        if (DEBUG_VERDICTS.has(key)) status_counts[key] = value;
        else status_counts.unknown = Math.min(Number.MAX_SAFE_INTEGER, status_counts.unknown + value);
      });
    }
    const safeRate = value => typeof value === 'number' && Number.isFinite(value) && value >= 0 ? value : null;
    const summary = {
      runId: debugRunLabel,
      status: DEBUG_STATUSES.has(run.status) ? run.status : 'unknown',
      elapsed_ms: telemetry.elapsedMS === null ? null : debugCounter(telemetry.elapsedMS),
      processed: debugCounter(telemetry.processed), terminal: debugCounter(telemetry.terminal), canceled: debugCounter(telemetry.canceled),
      rate: {state: telemetry.state, current_per_hour: safeRate(telemetry.currentPerHour), average_per_hour: safeRate(telemetry.averagePerHour)},
      status_counts,
    };
    const signature = JSON.stringify(summary);
    if (signature === lastDebugSignature) return;
    lastDebugSignature = signature;
    debugSnapshots.push({timestamp: new Date().toISOString(), ...summary});
    if (debugSnapshots.length > DEBUG_SNAPSHOT_LIMIT) debugSnapshots.splice(0, debugSnapshots.length - DEBUG_SNAPSHOT_LIMIT);
    $('download-debug').disabled = debugSnapshots.length === 0;
  }
  function debugDiagnostics() {
    return {
      schema: 'proxyflow-ui-aggregate-v1',
      scope: '仅记录本页面打开期间的聚合统计；不能补回历史请求/超时阶段，不包含逐账号协议日志。',
      notes: ['结果速度只统计成功加失败的非取消终态，不是实际请求速率。', '不含请求原文、账号、密码、代理、设备标识或请求头；运行编号为本页面本地别名。', '只读导出，不改变超时、代理分配或重试策略；刷新页面后本地记录清空。'],
      snapshots: JSON.parse(JSON.stringify(debugSnapshots)),
    };
  }
  function downloadDebugDiagnostics() {
    if (!debugSnapshots.length) return;
    const blob = new Blob([JSON.stringify(debugDiagnostics(), null, 2)], {type: 'application/json;charset=utf-8'});
    const url = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = url; link.download = 'proxyflow-ui-diagnostics.json';
    document.body.append(link);
    try { link.click(); }
    finally { link.remove(); setTimeout(() => URL.revokeObjectURL(url), 0); }
  }
  function normalizeAccountLines(value) { return value.split(/\r?\n/).map((line) => line.trim()).filter(Boolean); }
  function runningVerification() {
    return Boolean(currentRun && currentRun.mode === 'account_verification' && runActive(currentRun));
  }
  function renderDeviceStats(value, source) {
    const fields = {available: 'available', idle: 'idle', registered: 'registered', 'in-use': 'in_use', registering: 'registering'};
    Object.entries(fields).forEach(([id, field]) => {
      const text = format(value[field]);
      $(`config-device-${id}`).textContent = text;
      $(`device-${id}`).textContent = text;
    });
    const wasBuilding = deviceBuilding;
    deviceBuilding = source === 'device_build' && value.build_status === 'running';
    $('config-device-source').textContent = source === 'active_run' ? '当前任务实时状态' : deviceBuilding ? `正在初始化 ${format(value.completed)} / ${format(value.target)}` : '本地持久化设备';
    if (source === 'device_build') {
      const status = $('device-clear-status');
      status.className = `device-clear-status ${value.build_status === 'completed' ? 'success' : value.build_status === 'failed' ? 'error' : ''}`.trim();
      status.textContent = value.build_status === 'running' ? `正在按 ${format(value.workers)} 路并发补足设备：${format(value.completed)} / ${format(value.target)}，失败 ${format(value.failed)}。` : `${value.message || '设备池任务结束'}：已注册 ${format(value.registered)} / ${format(value.target)}。`;
    }
    if (wasBuilding !== deviceBuilding) setFormState();
  }
  async function refreshDeviceInventory() {
    if (deviceInventoryBusy || deviceClearing || document.hidden || !verificationMode() || runningVerification()) return;
    deviceInventoryBusy = true;
    const inventoryRevision = deviceInventoryRevision;
    const generation = requestGeneration;
    const runId = currentRun && currentRun.id;
    const runStatus = currentRun && currentRun.status;
    const stillCurrent = () => inventoryRevision === deviceInventoryRevision && generation === requestGeneration && runId === (currentRun && currentRun.id) && runStatus === (currentRun && currentRun.status) && verificationMode() && !runningVerification();
    try {
      const value = await request('/api/devices');
      if (stillCurrent()) renderDeviceStats(value, value.source);
    }
    catch (_) { if (stillCurrent()) $('config-device-source').textContent = '设备库存暂不可用'; }
    finally { deviceInventoryBusy = false; }
  }
  function accountLines() { return normalizeAccountLines($('accounts-input').value); }
  function runActive(run = currentRun) { return Boolean(run && (run.status === 'importing' || run.status === 'running')); }
  function redact(value) {
    return String(value || '')
      .replace(/([a-z][a-z0-9+.-]*:\/\/)([^\s/@]+)@/gi, '$1***@')
      .replace(/([?&](?:token|key|api[_-]?key|password|passwd|secret|authorization)=)[^&#\s]*/gi, '$1***')
      .replace(/(\b(?:password|passwd|token|secret)\s*[:=]\s*)[^\s,;]+/gi, '$1***');
  }
  function showError(message) {
    const element = $('form-message');
    element.textContent = redact(message);
    element.hidden = !message;
  }
  function serviceStatus(online, label) {
    $('service-status').className = `service-status ${online ? 'online' : 'offline'}`;
    $('service-label').textContent = label || (online ? 'Go 服务已连接' : '服务连接异常');
  }
  async function request(path, options = {}) {
    const {timeoutMs = 15000, ...fetchOptions} = options;
    const timeout = timeoutMs > 0 ? new AbortController() : null;
    const timer = timeout ? setTimeout(() => timeout.abort(), timeoutMs) : null;
    const signal = timeout ? (fetchOptions.signal ? AbortSignal.any([fetchOptions.signal, timeout.signal]) : timeout.signal) : fetchOptions.signal;
    try {
      const response = await fetch(path, {...fetchOptions, signal, cache: 'no-store'});
      const data = await response.json().catch(() => null);
      if (!response.ok) {
        const detail = data && (data.error || data.message);
        throw new Error(typeof detail === 'string' ? detail : `请求失败（HTTP ${response.status}）`);
      }
      if (!data || typeof data !== 'object') throw new Error('服务响应格式无效，请检查 Go 服务。');
      serviceStatus(true);
      return data;
    } finally {
      if (timer !== null) clearTimeout(timer);
    }
  }
  function stopPolling() {
    if (pollTimer !== null) clearTimeout(pollTimer);
    pollTimer = null;
    if (pollController) pollController.abort();
    pollController = null;
  }
  function setFormState() {
    const running = runActive();
    const busy = Boolean(running || submitting || proxySaving || deviceClearing || deviceBuilding);
    const verifying = verificationMode();
    document.querySelectorAll('.proxy-only').forEach((element) => { element.hidden = verifying; });
    document.querySelectorAll('.verification-only').forEach((element) => { element.hidden = !verifying; });
    document.querySelectorAll('.verification-dashboard-only').forEach((element) => { element.hidden = !verifying; });
    // Configuration and live progress are two views, not two independent pools.
    // Never show their device counters simultaneously.
    $('config-device-inventory').hidden = !verifying || runningVerification();
    $('run-device-stats').hidden = !verifying || !runningVerification();
    commonFields.forEach((id) => { $(id).disabled = busy; });
    proxyFields.forEach((id) => { $(id).disabled = busy || verifying; });
    verificationFields.forEach((id) => { $(id).disabled = busy || !verifying; });
    $('target-url').required = !verifying;
    $('total').required = !verifying;
    $('proxy-url').required = !serverConfigured;
    $('proxy-url').placeholder = serverConfigured ? '已配置代理来源，留空即可使用；可填新值替换' : '代理 API URL 或 socks5://…';
    $('save-proxy').disabled = busy || !$('proxy-url').value.trim();
    $('save-proxy').textContent = proxySaving ? '正在处理…' : '保存到本机';
    $('forget-proxy').hidden = !serverSaved;
    $('forget-proxy').disabled = busy;
    $('clear-devices').disabled = busy || !verifying;
    $('clear-devices').textContent = deviceClearing ? '正在清空…' : '清空设备';
    $('device-pool-target').disabled = busy || !verifying;
    $('build-devices').disabled = busy || !verifying;
    $('build-devices').textContent = deviceBuilding ? '正在初始化…' : '初始化设备池';
    $('accounts-input').required = verifying && !selectedAccountFile && !savedAccountFileID();
    $('toggle-secret').disabled = busy;
    $('start-button').disabled = busy;
    const amount = verifying ? (selectedAccountFile ? 0 : savedAccountFileID() ? savedAccountCount() : accountLines().length) : $('total').value;
    $('start-label').textContent = submitting ? (selectedAccountFile || savedAccountFileID() ? '正在流式导入…' : '正在创建任务…') : running ? '任务执行中' : verifying && selectedAccountFile ? '保存文件并开始验证' : verifying && savedAccountFileID() ? `复用文件验证 ${format(amount)} 条` : verifying ? `开始验证 ${format(amount)} 条账号` : `开始 ${format(amount)} 路测试`;
    $('mode-help').textContent = verifying ? (verifierAvailable ? '纯 Go：先复用或注册持久化设备，再执行 GSA SRP 验证；原代理测试路径不变。' : '纯 Go 验证运行时不可用。') : '代理测试模式保持现有 Go 核心逻辑不变。';
    $('mode-chip').textContent = verifying ? '校验模型' : '代理测试';
    $('proxy-help').textContent = `${serverConfigured ? '已有代理配置，输入框可留空。' : ''}${verifying ? '此模式需要 HTTP(S) 代理领取接口；设备注册与公共头默认直连。' : '支持代理 API 或 SOCKS5 地址。'} 点击“保存到本机”后刷新或重启服务仍可使用；配置保存在本机权限受限文件，不写浏览器存储。`;
    $('other-details').hidden = !verifying || !currentRun || currentRun.mode !== 'account_verification' || !otherExpanded;
    $('verdict-other-button').setAttribute('aria-expanded', String(!$('other-details').hidden));
    if (!currentRun) {
      $('success-title').textContent = verifying ? '明确结论' : '成功';
      $('failure-title').textContent = verifying ? '未明确 / 错误' : '失败';
      $('active-title').textContent = verifying ? '使用中设备' : '正在访问';
      $('success-description').textContent = verifying ? '有效、密码错误、锁定等终态' : 'HTTP 2xx，仅状态';
      $('failure-description').textContent = verifying ? '超时、链路或运行时错误' : '已用尽重试或不可重试';
      $('completion-note').textContent = verifying ? '设备会优先复用；达到使用上限后自动退役并注册新设备。' : '默认仅检查 HTTP 状态，不保证正文完整。';
      $('results-title').textContent = verifying ? '最近结果' : '请求明细';
      $('col-item').textContent = verifying ? '账号' : '请求';
      $('col-status').textContent = verifying ? '验证结论' : '状态';
      $('col-resource').textContent = verifying ? '设备 / 次数' : '代理端点';
    }
    $('cancel-button').disabled = !running || canceling;
    $('cancel-button').textContent = canceling ? '正在取消…' : '取消任务';
    $('quick-cancel').hidden = !running && !canceling;
    $('quick-cancel').disabled = !running || canceling;
    $('quick-cancel').textContent = canceling ? '正在取消…' : '立即取消';
    $('refresh-button').disabled = !currentRun;
    $('download-debug').disabled = debugSnapshots.length === 0;
  }
  function setSnapshot(snapshot) {
    if (typeof snapshot.id !== 'string' || !Array.isArray(snapshot.tasks)) {
      throw new Error('任务响应缺少 id 或 tasks，请检查服务版本。');
    }
    const wasRunningVerification = runningVerification();
    if (!currentRun || currentRun.id !== snapshot.id) { otherExpanded = false; otherBreakdownSignature = ''; expandedTaskDetails.clear(); $('other-detail-filter').value = 'all'; }
    currentRun = snapshot;
    if (!runActive(snapshot)) canceling = false;
    renderOverview();
    renderResources();
    renderTasks();
    setFormState();
    if (wasRunningVerification && !runningVerification()) {
      ['available', 'idle', 'registered', 'in-use', 'registering'].forEach((field) => { $(`config-device-${field}`).textContent = '—'; });
      $('config-device-source').textContent = '正在刷新本地库存';
      void refreshDeviceInventory();
    }
  }
  function renderOverview() {
    const run = currentRun;
    const verifying = run.mode === 'account_verification';
    const mode = run.response_mode;
    const registeredDevices = count(run.device_registered);
    const inUseDevices = count(run.device_in_use);
    const availableDevices = count(run.device_available ?? registeredDevices);
    const idleDevices = count(run.device_idle);
    if (verifying && runningVerification()) renderDeviceStats({available: availableDevices, idle: idleDevices, registered: registeredDevices, in_use: inUseDevices, registering: run.device_registering}, 'active_run');
    $('success-title').textContent = verifying ? '明确结论' : '成功';
    $('failure-title').textContent = verifying ? '未明确 / 错误' : '失败';
    $('active-title').textContent = verifying ? '使用中设备' : '正在访问';
    $('failure-description').textContent = verifying ? '超时、链路或运行时错误' : '已用尽重试或不可重试';
    $('success-description').textContent = verifying ? '有效、密码错误、锁定等终态' : mode === 'status_only' ? 'HTTP 2xx，仅状态' : mode === 'sample_body' ? 'HTTP 2xx + 响应采样' : '按历史完成条件';
    $('completion-note').textContent = verifying ? `本轮设备：健康可用 ${format(availableDevices)} · 空闲 ${format(idleDevices)} · 已注册 ${format(registeredDevices)} · 使用中 ${format(inUseDevices)} · 注册中 ${format(run.device_registering)} · 已退役 ${format(run.device_retired)} · 注册错误 ${format(run.register_errors)}` : mode === 'status_only' ? '本轮：收到 HTTP 状态即完成，不读取最终正文，不保证正文完整。' : mode === 'sample_body' ? '本轮：读取最多64KiB响应；正文读取错误仍计失败，采样不保证整份正文完整。' : '历史记录未标明完成条件，保留原始结果，不重新判定成功或失败。';
    const verdicts = run.verification_statuses || {};
    if (verifying && !runActive(run)) $('completion-note').textContent = '本轮任务已结束；当前设备库存见任务设置，不再混用结束快照。';
    const verdict = (...keys) => keys.reduce((sum, key) => sum + count(verdicts[key]), 0);
    $('verdict-valid').textContent = format(verdict('valid'));
    $('verdict-wrong').textContent = format(verdict('wrong_password'));
    $('verdict-locked').textContent = format(verdict('locked', 'security_lock'));
    $('verdict-2fa').textContent = format(verdict('need_2fa', 'verification_code'));
    $('verdict-missing').textContent = format(verdict('not_found'));
    $('verdict-timeout').textContent = format(verdict('timeout'));
    $('verdict-other').textContent = format(Object.entries(verdicts).reduce((sum, [key, value]) => sum + (isOtherVerdict(key) ? count(value) : 0), 0));
    renderOtherDetails();
    const total = count(run.total);
    const succeeded = count(run.succeeded);
    const failed = count(run.failed);
    const canceled = count(run.canceled);
    const completed = count(run.completed);
    const telemetry = getResultTelemetry(run);
    recordDebugSnapshot(run, telemetry);
    const active = count(run.active);
    const requesting = count(run.requesting);
    const peakRequesting = count(run.peak_requesting);
    const queued = Math.max(0, total - succeeded - failed - canceled - active);
    $('completed-count').textContent = format(completed);
    $('processed-count').textContent = format(telemetry.processed);
    $('total-count').textContent = `/ ${format(total)}`;
    $('success-count').textContent = format(succeeded);
    $('failure-count').textContent = format(failed);
    $('active-count').textContent = format(requesting);
    $('hourly-speed').textContent = telemetry.currentPerHour === null ? '采样中' : format(Math.round(telemetry.currentPerHour));
    $('hourly-speed-note').textContent = telemetry.state === 'stopped' ? '已停止 · 即时结果速度为 0' : telemetry.state === 'sampling' ? '采样中 · 至少需要 1 秒有效窗口' : '结果条/小时 · 最近 5 秒；不是请求速率';
    $('average-result-speed').textContent = telemetry.state !== 'stopped' ? '—' : telemetry.averagePerHour === null ? '不可用' : format(Math.round(telemetry.averagePerHour));
    $('average-result-speed').title = telemetry.state === 'stopped' && telemetry.averagePerHour === null ? '缺少有效的开始/结束时间，不使用当前时间外推。' : '仅用成功加失败的非取消终态数除以本轮开始至结束时间；不是实际请求速率。';
    $('queued-count').textContent = `峰值 ${format(peakRequesting)} · 已取消 ${format(canceled)}`;
    const phaseLabels = {importing_accounts: '正在将账号流式写入数据库', prefetching: '正在分批获取代理', running: '正在经代理访问目标', fetching_proxies: '正在分批获取代理', registering_devices: '正在复用或注册设备', verifying_accounts: '正在验证账号', finished: '本次任务结束'};
    $('phase-label').textContent = phaseLabels[run.phase] || RUN_LABELS[run.status] || '正在执行';
    $('proxy-count').textContent = verifying ? `IP池 去重端点 ${format(run.unique_proxy_endpoints)} · 空闲 ${format(run.proxy_idle)} · 使用中 ${format(run.proxy_in_use)} · 租约 ${format(run.proxy_leases)} · 重复已丢弃 ${format(run.proxy_duplicates)} · 失败已隔离 ${format(run.proxy_rejected)} · 补充中 ${format(run.proxy_fetching)} · 获取 ${format(run.proxy_fetches)} 次` : `代理池 ${format(run.proxy_count)} 个 · 获取 ${format(run.proxy_fetches)} 次`;
    $('proxy-count').title = verifying ? '唯一端点按代理主机和端口去重，不等于独立出口 IP；设备身份持久化保存在服务端配置目录。' : `已获取 ${format(run.proxy_count)} 个代理；唯一端点 ${format(run.unique_proxy_endpoints)} 个（不等于独立出口 IP）`;
    const percent = total ? Math.min(100, completed / total * 100) : 0;
    $('completion-percent').textContent = `${percent.toFixed(1)}% 已结束（含取消）`;
    $('progress').setAttribute('aria-valuenow', percent.toFixed(1));
    $('progress-success').style.width = `${total ? succeeded / total * 100 : 0}%`;
    $('progress-failure').style.width = `${total ? failed / total * 100 : 0}%`;
    $('progress-canceled').style.width = `${total ? canceled / total * 100 : 0}%`;
    $('run-badge').textContent = RUN_LABELS[run.status] || run.status;
    $('run-badge').className = `run-badge ${runActive(run) ? 'running' : run.status === 'completed' ? 'completed' : 'canceled'}`;
    const start = new Date(run.started_at);
    const end = run.finished_at ? new Date(run.finished_at) : new Date();
    const elapsed = Number.isFinite(start.getTime()) && Number.isFinite(end.getTime()) ? Math.max(0, (end - start) / 1000) : 0;
    const diagnostics = Object.entries(run.verification_diagnostics || {}).sort((a, b) => Number(b[1]) - Number(a[1])).slice(0, 5).map(([key, value]) => `${key} ${format(value)}`).join(' / ');
    $('run-summary').textContent = verifying ? `${run.status === 'running' ? '执行中' : RUN_LABELS[run.status] || '已更新'} · 已用时 ${elapsed.toFixed(1)} 秒 · 验证并发 ${format(run.concurrency)} · 排队 ${format(queued)} · 结论分布 ${Object.entries(run.verification_statuses || {}).map(([key, value]) => `${VERIFICATION_LABELS[key] || key} ${format(value)}`).join(' / ') || '等待结果'}${diagnostics ? ` · 诊断埋点 ${diagnostics}` : ''}` : `${run.status === 'running' ? '执行中' : RUN_LABELS[run.status] || '已更新'} · 已用时 ${elapsed.toFixed(1)} 秒 · 并发上限 ${format(run.concurrency)} · 排队 ${format(queued)} · 代理准备 ${format(run.prefetch_ms)} ms · 执行 ${format(run.execution_ms)} ms · 首波启动跨度 ${Number(run.start_spread_ms || 0).toFixed(2)} ms`;
    $('run-id').textContent = `运行 ${run.id}${Number.isFinite(start.getTime()) ? ` · ${start.toLocaleString('zh-CN', {hour12: false})}` : ''}`;
    $('result-count').textContent = `${format(run.task_paged ? run.task_count : run.tasks.length)} 条`;
  }
  function renderResources() {
    const resources = currentRun && currentRun.resources;
    const sampled = resources && count(resources.samples) > 0;
    const percent = (value) => Number.isFinite(Number(value)) && Number(value) >= 0 ? `${Number(value).toFixed(2)}%` : '—';
    const memory = (value) => Number.isFinite(Number(value)) && Number(value) >= 0 ? `${(Number(value) / 1024 / 1024).toFixed(2)} MB` : '—';
    const integer = (value) => Number.isFinite(Number(value)) && Number(value) >= 0 ? format(value) : '—';
    $('resource-samples').textContent = sampled ? `${format(resources.samples)} 次采样` : '等待采样';
    $('cpu-current').textContent = sampled ? percent(resources.cpu_percent) : '—';
    $('cpu-average').textContent = sampled ? percent(resources.cpu_average_percent) : '—';
    $('cpu-peak').textContent = sampled ? percent(resources.cpu_peak_percent) : '—';
    $('memory-rss').textContent = sampled ? Number(resources.rss_bytes) > 0 ? memory(resources.rss_bytes) : '不可用' : '—';
    $('memory-peak').textContent = `进程峰值 ${sampled ? Number(resources.rss_peak_bytes) > 0 ? memory(resources.rss_peak_bytes) : '不可用' : '—'}`;
    $('goroutine-count').textContent = sampled ? integer(resources.goroutines) : '—';
    $('goroutine-peak').textContent = `峰值 ${sampled ? integer(resources.goroutines_peak) : '—'}`;
    $('fd-count').textContent = sampled ? integer(resources.open_fds) : '—';
    $('heap-size').textContent = `Go 堆 ${sampled ? memory(resources.heap_bytes) : '—'}`;
    const base = currentRun && currentRun.mode === 'account_verification' ? '设备注册、公共头与 GSA SRP 验证均在当前 Go 服务进程内运行。' : 'Go 服务进程实测 · 单核满载 = 100%，多核可超过 100%。瞬时/峰值最小采样窗口250ms，避免结束短窗口尖峰。';
    const cores = (value) => Number.isFinite(Number(value)) && Number(value) >= 0 ? Number(value).toFixed(2) : '—';
    const registration = currentRun && currentRun.mode === 'account_verification' ? ` 设备注册有界并发 ${format(currentRun.device_register_workers || 0)}，当前/峰值 ${format(currentRun.device_registering || 0)} / ${format(currentRun.peak_device_registering || 0)}。` : '';
    $('resource-note').textContent = sampled ? `${base}${registration} 调度上限 GOMAXPROCS=${format(resources.gomaxprocs)}，当前/平均/峰值使用 ${cores(resources.cpu_used_cores)} / ${cores(resources.cpu_average_cores)} / ${cores(resources.cpu_peak_cores)} 核；整机 ${format(resources.cpu_cores)} 个逻辑核占比 ${percent(resources.cpu_machine_percent)}。不包含浏览器、代理和目标服务器。` : `${base} 不包含浏览器、代理和目标服务器。`;
  }
  function filteredTasks() {
    if (!currentRun) return [];
    if (currentRun.task_paged) return currentRun.tasks;
    const filter = $('status-filter').value;
    if (filter === 'all') return currentRun.tasks;
    if (filter === 'verdict:other') {
      const category = $('other-detail-filter').value || 'all';
      return currentRun.mode === 'account_verification' ? currentRun.tasks.filter(task => isOtherVerdict(task.verification_status) && (category === 'all' || task.verification_status === category)) : [];
    }
    return currentRun.tasks.filter((task) => filter === 'active' ? ACTIVE_STATES.has(task.status) : task.status === filter);
  }
  function cell(text, className) {
    const td = document.createElement('td');
    td.textContent = text;
    if (className) td.className = className;
    return td;
  }
  function verificationAttemptText(item) {
    const action = {reused: '复用现有代理租约', acquire_attempted: '尝试取得代理租约', reacquired: '重新取得代理租约'}[item?.proxy_action] || item?.proxy_action || '未知';
    const relation = {first: '首次端点', same: '与上次端点相同', changed: '与上次端点不同', unavailable: '未取得代理端点'}[item?.proxy_relation] || item?.proxy_relation || '未知';
    const decision = {retry_same_proxy: '同一代理租约继续重试', retry_reacquire_proxy: '重新取租约后重试', conclusive: '已得到明确结论', exhausted: '已用尽尝试次数', canceled: '已取消'}[item?.decision] || item?.decision || '未知';
    const protocol = [item?.kind || '未分类', item?.stage || '未标阶段'].join('/');
    const http = Number(item?.http_status) > 0 ? item.http_status : '无';
    const ec = item?.apple_ec === undefined || item?.apple_ec === null ? '无' : item.apple_ec;
    const diagnostic = item?.diagnostic_code || '无';
    return `尝试 ${format(item?.attempt || 0)}：${protocol} · 诊断 ${diagnostic} · 代理 ${action}，${relation} · ${decision} · 本轮 ${format(item?.attempt_ms || 0)} ms（协议 ${format(item?.check_ms || 0)} ms）· HTTP ${http} · Apple EC ${ec}`;
  }
  function renderTasks() {
    const focusedDetailKey = document.activeElement?.closest?.('details[data-detail-key]')?.getAttribute('data-detail-key');
    let restoreDetailFocus;
    const verifying = currentRun && currentRun.mode === 'account_verification';
    $('col-item').textContent = verifying ? '账号' : '请求';
    $('col-status').textContent = verifying ? '验证结论' : '状态';
    $('col-duration').textContent = verifying ? '总耗时' : '耗时';
    $('col-resource').textContent = verifying ? '设备 / 次数' : '代理端点';
    $('results-title').textContent = verifying ? '最近结果' : '请求明细';
    const tasks = filteredTasks();
    const resultTotal = currentRun && currentRun.task_paged ? count(currentRun.task_count) : tasks.length;
    const pages = Math.ceil(resultTotal / PAGE_SIZE);
    page = Math.min(Math.max(1, page), Math.max(1, pages));
    const offset = currentRun && currentRun.task_paged ? count(currentRun.task_offset) : (page - 1) * PAGE_SIZE;
    const visible = currentRun && currentRun.task_paged ? tasks : tasks.slice(offset, offset + PAGE_SIZE);
    const fragment = document.createDocumentFragment();
    visible.forEach((task) => {
      const row = document.createElement('tr');
      row.append(cell(verifying ? task.account || `#${task.id}` : `#${task.id}`, 'task-id'));
      const statusCell = document.createElement('td');
      const status = document.createElement('span');
      const knownStatus = Object.hasOwn(STATUS_LABELS, task.status) ? task.status : 'queued';
      status.className = `task-status ${knownStatus}`;
      status.textContent = verifying && task.status === 'canceled' ? STATUS_LABELS.canceled : verifying && task.verification_status ? VERIFICATION_LABELS[task.verification_status] || task.verification_status : STATUS_LABELS[task.status] || '未知状态';
      statusCell.append(status);
      row.append(statusCell);
      row.append(cell(task.attempt ? `${format(task.attempt)} 次` : '—'));
      row.append(cell(task.http_status ? String(task.http_status) : '—'));
      const duration = verifying ? task.total_elapsed_ms : task.latency_ms;
      row.append(cell(duration !== undefined && duration !== null && task.status !== 'queued' ? `${format(duration)} ms` : '—'));
      const resource = verifying ? [task.device_id || '—', task.device_uses ? `${format(task.device_uses)}${task.device_limit ? `/${format(task.device_limit)}` : ''}` : ''].filter(Boolean).join(' · ') : redact(task.proxy);
      const proxyCell = cell(resource || '—', 'proxy-cell');
      proxyCell.title = resource;
      row.append(proxyCell);
      const successDetail = currentRun.response_mode === 'status_only' ? 'HTTP 状态成功，未验证正文完整' : currentRun.response_mode === 'sample_body' ? '响应采样完成（最多64KiB）' : '请求已完成（历史条件）';
      const detail = redact(verifying ? task.detail || task.error || '' : task.error || (task.status === 'succeeded' ? successDetail : ''));
      const code = redact(task.error_code);
      const error = cell('', `error-cell${task.error ? ' has-error' : ''}`);
      const disclosure = document.createElement('details'); disclosure.className = 'result-detail';
      const detailKey = `${currentRun.id}:${task.id}`;
      disclosure.setAttribute('data-detail-key', detailKey);
      disclosure.open = expandedTaskDetails.has(detailKey);
      disclosure.addEventListener('toggle', () => {
        if (disclosure.open) expandedTaskDetails.add(detailKey); else expandedTaskDetails.delete(detailKey);
      });
      const summary = document.createElement('summary');
      if (focusedDetailKey === detailKey) restoreDetailFocus = summary;
      const explanation = `${code ? `[${code}] ` : ''}${detail || '未提供详细说明'}`;
      summary.textContent = `${explanation.slice(0, 90)}${explanation.length > 90 ? '…' : ''} · 展开`;
      const body = document.createElement('div'); body.className = 'result-detail-body';
      const attemptLines = verifying && Array.isArray(task.verification_attempts) ? task.verification_attempts.map(verificationAttemptText) : [];
      body.textContent = [verifying ? `原始结果：${redact(task.verification_status || '未提供')}` : '', verifying ? `分类 / 阶段：${redact(task.verification_kind || '未分类')} / ${redact(task.verification_stage || '未标阶段')}` : '', verifying ? `账号总耗时：${format(task.total_elapsed_ms || 0)} ms；末次协议耗时：${format(task.latency_ms || 0)} ms` : '', `HTTP：${task.http_status || '无响应状态'}`, `错误码：${code || '未提供'}`, `说明：${detail || '服务端未提供更详细说明，不能据此推断具体原因。'}`, attemptLines.length ? `逐次尝试（同/不同仅按代理端点判断，不代表公网出口 IP；不显示代理地址）：\n${attemptLines.join('\n')}` : ''].filter(Boolean).join('\n');
      disclosure.append(summary, body); error.append(disclosure);
      const timing=verifying ? null : task.timing;
      const timingText=timing ? `SOCKS5建连 ${Number(timing.connect_ms||0).toFixed(1)} ms · TLS ${Number(timing.tls_ms||0).toFixed(1)} ms · 首字节等待 ${Number(timing.ttfb_ms||0).toFixed(1)} ms（无首字节时为0） · 完整响应头 ${timing.headers_ms === undefined ? '—' : Number(timing.headers_ms).toFixed(1)} ms · 正文读取 ${timing.body_read_ms === undefined ? '—' : Number(timing.body_read_ms).toFixed(1)} ms · 正文样本 ${timing.body_bytes === undefined ? '—' : format(timing.body_bytes)} 字节` : '';
      error.title = `${error.textContent}${timingText ? ' | '+timingText : ''}`;
      row.append(error);
      fragment.append(row);
    });
    $('task-body').replaceChildren(fragment);
    restoreDetailFocus?.focus?.({preventScroll: true});
    $('empty-state').hidden = visible.length > 0;
    const emptyTitle = $('empty-state').querySelector('h3');
    const emptyDescription = $('empty-state').querySelector('p');
    emptyTitle.textContent = currentRun ? '没有符合筛选条件的记录' : '等待第一次运行';
    emptyDescription.textContent = currentRun ? '切换状态筛选，查看其他记录。' : '选择运行模式并提交任务，真实结果会出现在这里。';
    $('page-description').textContent = resultTotal ? `第 ${format(offset + 1)}–${format(offset + visible.length)} 条，共 ${format(resultTotal)} 条` : '每页 50 条';
    $('page-number').textContent = `${pages ? page : 0} / ${pages}`;
    $('previous-page').disabled = page <= 1;
    $('next-page').disabled = page >= pages;
  }
  function schedulePoll(generation) {
    if (generation !== requestGeneration || !runActive()) return;
    pollTimer = setTimeout(() => poll(generation), document.hidden ? POLL_INTERVAL * 2 : POLL_INTERVAL);
  }
  function refreshTaskPage() {
    if (!currentRun || !currentRun.task_paged) { renderTasks(); return; }
    stopPolling();
    const generation = ++requestGeneration;
    void poll(generation);
  }
  async function poll(generation) {
    if (generation !== requestGeneration || !currentRun) return;
    if (pollController) pollController.abort();
    const controller = new AbortController();
    pollController = controller;
    const id = currentRun.id;
    try {
      const filter = $('status-filter').value;
      const verdict = filter === 'verdict:other' ? ($('other-detail-filter').value || 'all') : '';
      const query = new URLSearchParams({offset: String((page - 1) * PAGE_SIZE), limit: String(PAGE_SIZE), filter, verdict});
      const snapshot = await request(`/api/runs/${encodeURIComponent(id)}?${query}`, {signal: controller.signal});
      if (generation !== requestGeneration || controller.signal.aborted) return;
      setSnapshot(snapshot);
      showError('');
    } catch (error) {
      if (generation !== requestGeneration || controller.signal.aborted) return;
      serviceStatus(false, '状态更新暂时中断');
      showError(`更新失败，将自动重试：${error.message}`);
    } finally {
      if (pollController === controller) pollController = null;
      schedulePoll(generation);
    }
  }

  form.addEventListener('submit', async (event) => {
    event.preventDefault();
    if (proxySaving || submitting || deviceBuilding || runActive()) return;
    if (!form.reportValidity()) return;
    const proxySource = $('proxy-url').value.trim();
    if (!proxySource && !serverConfigured) { showError('请填写代理 API URL 或 SOCKS5 地址。'); $('proxy-url').focus(); return; }
    const verifying = verificationMode();
    const accounts = accountLines();
	const savedFileID = savedAccountFileID();
    if (verifying && !verifierAvailable) { showError('纯 Go 验证运行时不可用。'); return; }
    if (verifying && !selectedAccountFile && !savedFileID && accounts.length === 0) { showError('请选择服务器文件、新文件，或按每行“账号----密码”填写至少一条账号。'); $('accounts-input').focus(); return; }
    if (verifying && !selectedAccountFile && !savedFileID && accounts.some((line) => !line.includes('----'))) { showError('账号列表中存在未使用“账号----密码”分隔的行。'); $('accounts-input').focus(); return; }
    const total = verifying ? (selectedAccountFile ? 0 : savedFileID ? savedAccountCount() : accounts.length) : Number($('total').value);
    const requestedConcurrency = Number($('concurrency').value);
    const concurrency = verifying && total > 0 ? Math.min(requestedConcurrency, total) : requestedConcurrency;
    if (!verifying && concurrency > total) { showError('并发数不能大于总请求数。'); $('concurrency').focus(); return; }
    const requestedRegisterWorkers = Number($('register-workers').value);
    const payload = verifying ? {
      mode: 'account_verification', proxy_api_url: proxySource, ...(selectedAccountFile || savedFileID ? {} : {accounts}), ...(savedFileID ? {saved_account_file_id: savedFileID} : {}), concurrency,
      timeout_seconds: Number($('timeout').value), max_attempts: Number($('attempts').value),
      device_max_uses: Number($('device-max-uses').value), header_max_uses: Number($('header-max-uses').value), register_workers: requestedRegisterWorkers > 0 ? Math.min(requestedRegisterWorkers, concurrency) : requestedRegisterWorkers,
      verify_web: $('verify-web').checked, anisette_proxy: $('anisette-proxy').checked,
    } : {
      mode: 'proxy_test', proxy_api_url: proxySource, target_url: $('target-url').value.trim(),
      total, concurrency, response_mode: $('response-mode').value, proxy_count: Number($('proxy-count-input').value), proxy_ttl_seconds: Number($('proxy-ttl').value), timeout_seconds: Number($('timeout').value), max_attempts: Number($('attempts').value),
    };
    submitting = true;
    showError('');
    setFormState();
    stopPolling();
    const generation = ++requestGeneration;
    try {
      let snapshot;
      if (verifying && (selectedAccountFile || savedFileID)) {
        snapshot = await request('/api/verification-jobs', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(payload)});
        if (generation !== requestGeneration) return;
        setSnapshot(snapshot);
        if (selectedAccountFile) {
          snapshot = await request(snapshot.upload_url, {method: 'PUT', headers: {'Content-Type': 'text/plain; charset=utf-8', 'X-Account-Filename': encodeURIComponent(selectedAccountFile.name)}, body: selectedAccountFile, timeoutMs: 0});
          void refreshSavedAccountFiles();
        }
      } else {
        snapshot = await request('/api/runs', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(payload)});
      }
      if (generation !== requestGeneration) return;
      page = 1;
      $('status-filter').value = 'all';
      setSnapshot(snapshot);
      schedulePoll(generation);
    } catch (error) {
      serviceStatus(false);
      showError(`未能启动任务：${error.message}`);
    } finally {
      submitting = false;
      setFormState();
    }
  });
  $('toggle-secret').addEventListener('click', () => {
    const reveal = $('proxy-url').type === 'password';
    $('proxy-url').type = reveal ? 'text' : 'password';
    $('toggle-secret').textContent = reveal ? '隐藏' : '显示';
    $('toggle-secret').setAttribute('aria-label', reveal ? '隐藏代理来源' : '显示代理来源');
    $('toggle-secret').setAttribute('aria-pressed', String(reveal));
  });
  async function updateSavedProxy(remove) {
    if (proxySaving || submitting || runActive()) return;
    const value = $('proxy-url').value.trim();
    if (!remove && !value) { $('proxy-save-status').textContent = '请先填写代理来源，再点击保存。'; return; }
    proxySaving = true; setFormState();
    proxySettingsRevision++;
    $('proxy-save-status').textContent = remove ? '正在删除本机保存项…' : '正在保存到本机…';
    try {
      const options = remove ? {method: 'DELETE'} : {method: 'PUT', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({proxy_api_url: value})};
      const result = await request('/api/settings/proxy', options);
      serverConfigured = Boolean(result.proxy_configured); serverSaved = Boolean(result.proxy_saved);
      if (!remove) {
        $('proxy-url').value = ''; $('proxy-url').type = 'password';
        $('toggle-secret').textContent = '显示'; $('toggle-secret').setAttribute('aria-pressed', 'false');
        $('toggle-secret').setAttribute('aria-label', '显示代理来源');
      }
      $('proxy-save-status').textContent = remove ? (serverConfigured ? '已删除本机保存项；仍可使用服务启动时配置的代理来源。' : '已删除保存项。下次使用需重新填写并保存。') : '已保存到本机；刷新页面或重启服务后，输入框留空即可使用。';
    } catch (error) {
      $('proxy-save-status').textContent = `${remove ? '删除' : '保存'}失败：${redact(error.message)}`;
    } finally { proxySaving = false; setFormState(); }
  }
  async function clearDevices() {
    if (!verificationMode() || deviceClearing || deviceBuilding || submitting || proxySaving || runActive()) return;
    if (!window.confirm('确定清空全部持久化设备？下次账号验证将重新注册设备。')) return;
    deviceClearing = true;
    deviceInventoryRevision++;
    const status = $('device-clear-status');
    status.className = 'device-clear-status';
    status.textContent = '正在清空持久化设备…';
    setFormState();
    try {
      const result = await request('/api/devices', {method: 'DELETE'});
      renderDeviceStats(result, result.source);
      status.className = 'device-clear-status success';
      status.textContent = `已清空 ${format(result.cleared)} 个设备；下次验证会重新注册。`;
    } catch (error) {
      status.className = 'device-clear-status error';
      status.textContent = `清空失败：${redact(error.message)}`;
    } finally {
      deviceClearing = false;
      setFormState();
    }
  }
  async function buildDevices() {
    if (!verificationMode() || deviceBuilding || deviceClearing || submitting || proxySaving || runActive()) return;
    const target = Number($('device-pool-target').value);
    const requestedWorkers = Number($('register-workers').value);
    if (!Number.isInteger(target) || target < 1 || target > 10000000) { showError('设备池数量必须是 1..10000000 的整数。'); $('device-pool-target').focus(); return; }
    if (!Number.isInteger(requestedWorkers) || requestedWorkers < 0 || requestedWorkers > Math.min(target, 4000)) { showError('设备注册并发必须为 0..min(设备池数量, 4000)；0 默认最多使用 16 路。'); $('register-workers').focus(); return; }
    const proxySource = $('proxy-url').value.trim();
    if ($('anisette-proxy').checked && !proxySource && !serverConfigured) { showError('设备注册走代理时，请先填写或保存代理来源。'); $('proxy-url').focus(); return; }
    deviceBuilding = true;
    deviceInventoryRevision++;
    $('device-clear-status').className = 'device-clear-status';
    $('device-clear-status').textContent = '正在创建设备池初始化任务…';
    showError('');
    setFormState();
    try {
      const value = await request('/api/devices/build', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({target, register_workers: requestedWorkers, proxy_api_url: proxySource, timeout_seconds: Number($('timeout').value), max_attempts: Number($('attempts').value), proxy_ttl_seconds: Number($('proxy-ttl').value), anisette_proxy: $('anisette-proxy').checked})});
      renderDeviceStats(value, value.source);
    } catch (error) {
      deviceBuilding = false;
      $('device-clear-status').className = 'device-clear-status error';
      $('device-clear-status').textContent = `初始化失败：${redact(error.message)}`;
    } finally {
      setFormState();
    }
  }
  $('proxy-url').addEventListener('input', setFormState);
  $('save-proxy').addEventListener('click', () => updateSavedProxy(false));
  $('forget-proxy').addEventListener('click', () => updateSavedProxy(true));
  $('clear-devices').addEventListener('click', clearDevices);
  $('build-devices').addEventListener('click', buildDevices);
  $('verdict-other-button').addEventListener('click', () => { otherExpanded = !otherExpanded; renderOtherDetails(); });
  $('filter-other').addEventListener('click', () => { $('other-detail-filter').value = 'all'; filterOtherResults(); });
  $('other-detail-filter').addEventListener('change', filterOtherResults);
  $('download-debug').addEventListener('click', downloadDebugDiagnostics);
  async function cancelCurrentRun() {
    if (!runActive() || canceling) return;
    canceling = true;
    setFormState();
    stopPolling();
    const generation = ++requestGeneration;
    const id = currentRun.id;
    try {
      await request(`/api/runs/${encodeURIComponent(id)}/cancel`, {method: 'POST'});
      if (generation !== requestGeneration) return;
      showError('');
    } catch (error) {
      canceling = false;
      showError(`取消请求未确认：${error.message}。正在继续读取任务状态。`);
    } finally {
      setFormState();
      void poll(generation);
    }
  }
  $('cancel-button').addEventListener('click', cancelCurrentRun);
  $('quick-cancel').addEventListener('click', cancelCurrentRun);
  $('total').addEventListener('input', setFormState);
  $('accounts-input').addEventListener('input', () => {
    if (!updatingAccountPreview && selectedAccountFile !== null) {
      selectedAccountFile = null;
      $('accounts-file').value = '';
      $('accounts-file-note').textContent = '已切换为手动编辑；将提交文本框中的账号。';
    }
    if (!updatingAccountPreview && savedAccountFileID()) $('saved-accounts-file').value = '';
    setFormState();
  });
  $('accounts-file').addEventListener('change', async () => {
    const file = $('accounts-file').files && $('accounts-file').files[0];
    if (!file) return;
    try {
      const previewText = await file.slice(0, 128 * 1024).text();
      const accounts = normalizeAccountLines(previewText).slice(0, 10);
      selectedAccountFile = file;
      $('saved-accounts-file').value = '';
      updatingAccountPreview = true;
      $('accounts-input').value = accounts.slice(0, 10).join('\n');
      updatingAccountPreview = false;
      const previewCount = accounts.length;
      $('accounts-file-note').textContent = `${file.name} · ${(file.size / 1024 / 1024).toFixed(2)} MB · 仅预览前 ${format(previewCount)} 条，提交时流式上传到 SQLite，不整文读入浏览器内存`;
      showError('');
      setFormState();
    } catch (error) {
      showError(`无法读取账号文件：${error.message}`);
    }
  });
  $('saved-accounts-file').addEventListener('change', () => {
    if (savedAccountFileID()) {
      selectedAccountFile = null;
      $('accounts-file').value = '';
      updatingAccountPreview = true;
      $('accounts-input').value = '';
      updatingAccountPreview = false;
      const option = $('saved-accounts-file').selectedOptions[0];
      $('accounts-file-note').textContent = `将直接复用服务器文件：${option ? option.textContent : ''}`;
    }
    setFormState();
  });
  $('run-mode').addEventListener('change', () => {
    if (verificationMode() && Number($('concurrency').value) > 100) $('concurrency').value = '100';
    $('timeout').value = verificationMode() ? '10' : '20';
    setFormState();
    void refreshDeviceInventory();
  });
  $('status-filter').addEventListener('change', () => {
    if ($('status-filter').value === 'verdict:other') {
      $('other-detail-filter').value = 'all';
      if (verificationMode() && currentRun && currentRun.mode === 'account_verification') {
        otherExpanded = true; renderOtherDetails();
      }
    }
    page = 1; refreshTaskPage();
  });
  $('previous-page').addEventListener('click', () => { page--; refreshTaskPage(); });
  $('next-page').addEventListener('click', () => { page++; refreshTaskPage(); });
  $('refresh-button').addEventListener('click', () => {
    if (!currentRun) return;
    stopPolling();
    const generation = ++requestGeneration;
    void poll(generation);
  });
  document.addEventListener('visibilitychange', () => {
    if (document.hidden || !runActive()) return;
    stopPolling();
    const generation = ++requestGeneration;
    void poll(generation);
  });
  window.addEventListener('pagehide', () => { requestGeneration++; stopPolling(); });

  async function refreshSavedAccountFiles() {
    try {
      const current = savedAccountFileID();
      const result = await request('/api/account-files');
      const first = document.createElement('option');
      first.value = '';
      first.textContent = '不复用，选择新文件或手动输入';
      const options = [first];
      (Array.isArray(result.files) ? result.files : []).forEach((file) => {
        const option = document.createElement('option');
        option.value = String(file.id || '');
        option.dataset.accounts = String(file.accounts || 0);
        option.textContent = `${file.name || 'accounts.txt'} · ${format(file.accounts)} 条 · ${(Number(file.size || 0) / 1024 / 1024).toFixed(2)} MB`;
        options.push(option);
      });
      $('saved-accounts-file').replaceChildren(...options);
      if (options.some((option) => option.value === current)) $('saved-accounts-file').value = current;
      setFormState();
    } catch (error) {
      $('accounts-file-note').textContent = `服务器文件列表读取失败：${error.message}`;
    }
  }

  async function loadConfig() {
    const proxyRevision = proxySettingsRevision;
    try {
      const config = await request('/api/config');
      if (config.fd_limits && $('fd-note')) {
        const limits=config.fd_limits;
        $('fd-note').textContent=limits.supported ? `进程 FD 软限制 ${format(limits.fd_soft)} · 内核单进程上限 ${limits.fd_kernel_per_process ? format(limits.fd_kernel_per_process) : '未知'} · 预留 ${format(limits.fd_reserve)} · 不会自动修改系统参数。` : '当前系统不支持 FD 预检。';
      }
      if (Number.isInteger(config.default_proxy_ttl_seconds) && config.default_proxy_ttl_seconds >= 1 && config.default_proxy_ttl_seconds <= 86400) $('proxy-ttl').value = String(config.default_proxy_ttl_seconds);
      if (['status_only', 'sample_body'].includes(config.default_response_mode)) $('response-mode').value = config.default_response_mode;
      // A config request begun before a save/delete must not undo its result.
      if (proxyRevision === proxySettingsRevision && !proxySaving) {
        serverConfigured = Boolean(config.proxy_configured);
        serverSaved = Boolean(config.proxy_saved);
        $('proxy-save-status').textContent = config.proxy_settings_error ? redact(config.proxy_settings_error) : serverSaved ? '已保存到本机；输入框留空即可使用，无需重复填写。' : serverConfigured ? '服务启动时已配置代理来源，输入框可留空。' : '尚未保存；填写后点击“保存到本机”。';
      }
      verifierAvailable = Boolean(config.verifier_available);
      if (Number.isInteger(config.max_concurrency) && config.max_concurrency > 0) $('concurrency').max = String(config.max_concurrency);
      if (Number.isInteger(config.max_total) && config.max_total > 0) $('total').max = String(config.max_total);
      if (typeof config.default_target_url === 'string' && config.default_target_url) $('target-url').value = config.default_target_url;
      if (serverConfigured) {
        $('proxy-url').required = false;
        $('proxy-url').placeholder = '已配置服务器代理源，可留空';
        $('proxy-help').textContent = '已配置服务端代理接口，可留空。代理按池数量分批获取后复用，不会为每个请求重复调用接口。';
      }
      if (!verifierAvailable) $('run-mode').querySelector('option[value="account_verification"]').textContent = '设备注册 + 账号验证（不可用）';
      setFormState();
      void refreshDeviceInventory();
      void refreshSavedAccountFiles();
    } catch (error) {
      if (proxyRevision === proxySettingsRevision) {
        serviceStatus(false, 'Go 服务暂不可用');
        showError(`无法读取配置：${error.message}。请确认服务已启动后刷新页面。`);
      }
    }
  }
  renderTasks();
  void loadConfig();
  setInterval(() => { void refreshDeviceInventory(); }, 1000);
})();
