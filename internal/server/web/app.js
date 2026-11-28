'use strict';

(() => {
  const $ = (id) => document.getElementById(id);
  const PAGE_SIZE = 50;
  const POLL_INTERVAL = 1000;
  const ACTIVE_STATES = new Set(['fetching_proxy', 'connecting', 'requesting', 'retrying']);
  const STATUS_LABELS = {
    queued: '排队中', fetching_proxy: '从代理池取用', connecting: '连接代理',
    requesting: '请求目标', retrying: '等待重试', succeeded: '成功', failed: '失败', canceled: '已取消',
  };
  const RUN_LABELS = {running: '进行中', completed: '已完成', canceled: '已取消'};
  const form = $('run-form');
  const formFields = ['proxy-url', 'target-url', 'total', 'concurrency', 'proxy-count-input', 'response-mode', 'proxy-ttl', 'timeout', 'attempts'];
  const numberFormat = new Intl.NumberFormat('zh-CN');
  let currentRun = null;
  let page = 1;
  let pollTimer = null;
  let pollController = null;
  let requestGeneration = 0;
  let submitting = false;
  let canceling = false;
  let serverConfigured = false;

  function count(value) { return Number.isFinite(Number(value)) ? Math.max(0, Number(value)) : 0; }
  function format(value) { return numberFormat.format(count(value)); }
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
    const timeout = new AbortController();
    const timer = setTimeout(() => timeout.abort(), 15000);
    const signal = options.signal ? AbortSignal.any([options.signal, timeout.signal]) : timeout.signal;
    try {
      const response = await fetch(path, {...options, signal, cache: 'no-store'});
      const data = await response.json().catch(() => null);
      if (!response.ok) {
        const detail = data && (data.error || data.message);
        throw new Error(typeof detail === 'string' ? detail : `请求失败（HTTP ${response.status}）`);
      }
      if (!data || typeof data !== 'object') throw new Error('服务响应格式无效，请检查 Go 服务。');
      serviceStatus(true);
      return data;
    } finally {
      clearTimeout(timer);
    }
  }
  function stopPolling() {
    if (pollTimer !== null) clearTimeout(pollTimer);
    pollTimer = null;
    if (pollController) pollController.abort();
    pollController = null;
  }
  function setFormState() {
    const running = currentRun && currentRun.status === 'running';
    formFields.forEach((id) => { $(id).disabled = Boolean(running || submitting); });
    $('toggle-secret').disabled = Boolean(running || submitting);
    $('start-button').disabled = Boolean(running || submitting);
    $('start-label').textContent = submitting ? '正在创建任务…' : running ? '任务执行中' : `开始 ${format($('total').value)} 路测试`;
    $('cancel-button').disabled = !running || canceling;
    $('cancel-button').textContent = canceling ? '正在取消…' : '取消任务';
    $('refresh-button').disabled = !currentRun;
  }
  function setSnapshot(snapshot) {
    if (typeof snapshot.id !== 'string' || !Array.isArray(snapshot.tasks)) {
      throw new Error('任务响应缺少 id 或 tasks，请检查服务版本。');
    }
    currentRun = snapshot;
    renderOverview();
    renderResources();
    renderTasks();
    setFormState();
  }
  function renderOverview() {
    const run = currentRun;
    const mode = run.response_mode;
    $('success-description').textContent = mode === 'status_only' ? 'HTTP 2xx，仅状态' : mode === 'sample_body' ? 'HTTP 2xx + 响应采样' : '按历史完成条件';
    $('completion-note').textContent = mode === 'status_only' ? '本轮：收到 HTTP 状态即完成，不读取最终正文，不保证正文完整。' : mode === 'sample_body' ? '本轮：读取最多64KiB响应；正文读取错误仍计失败，采样不保证整份正文完整。' : '历史记录未标明完成条件，保留原始结果，不重新判定成功或失败。';
    const total = count(run.total);
    const succeeded = count(run.succeeded);
    const failed = count(run.failed);
    const canceled = count(run.canceled);
    const completed = count(run.completed);
    const active = count(run.active);
    const requesting = count(run.requesting);
    const peakRequesting = count(run.peak_requesting);
    const queued = Math.max(0, total - succeeded - failed - canceled - active);
    $('completed-count').textContent = format(completed);
    $('total-count').textContent = `/ ${format(total)}`;
    $('success-count').textContent = format(succeeded);
    $('failure-count').textContent = format(failed);
    $('active-count').textContent = format(requesting);
    $('queued-count').textContent = `峰值 ${format(peakRequesting)} · 已取消 ${format(canceled)}`;
    const phaseLabels = {prefetching: '正在分批获取代理', running: '正在经代理访问目标', finished: '本次测试结束'};
    $('phase-label').textContent = phaseLabels[run.phase] || RUN_LABELS[run.status] || '正在执行';
    $('proxy-count').textContent = `代理池 ${format(run.proxy_count)} 个 · 获取 ${format(run.proxy_fetches)} 次`;
    $('proxy-count').title = `已获取 ${format(run.proxy_count)} 个代理；唯一端点 ${format(run.unique_proxy_endpoints)} 个（不等于独立出口 IP）`;
    const percent = total ? Math.min(100, completed / total * 100) : 0;
    $('completion-percent').textContent = `${percent.toFixed(1)}% 已完成`;
    $('progress').setAttribute('aria-valuenow', percent.toFixed(1));
    $('progress-success').style.width = `${total ? succeeded / total * 100 : 0}%`;
    $('progress-failure').style.width = `${total ? failed / total * 100 : 0}%`;
    $('progress-canceled').style.width = `${total ? canceled / total * 100 : 0}%`;
    $('run-badge').textContent = RUN_LABELS[run.status] || run.status;
    $('run-badge').className = `run-badge ${run.status === 'running' ? 'running' : run.status === 'completed' ? 'completed' : 'canceled'}`;
    const start = new Date(run.started_at);
    const end = run.finished_at ? new Date(run.finished_at) : new Date();
    const elapsed = Number.isFinite(start.getTime()) && Number.isFinite(end.getTime()) ? Math.max(0, (end - start) / 1000) : 0;
    $('run-summary').textContent = `${run.status === 'running' ? '执行中' : RUN_LABELS[run.status] || '已更新'} · 已用时 ${elapsed.toFixed(1)} 秒 · 并发上限 ${format(run.concurrency)} · 排队 ${format(queued)} · 代理准备 ${format(run.prefetch_ms)} ms · 执行 ${format(run.execution_ms)} ms · 首波启动跨度 ${Number(run.start_spread_ms || 0).toFixed(2)} ms`;
    $('run-id').textContent = `运行 ${run.id}${Number.isFinite(start.getTime()) ? ` · ${start.toLocaleString('zh-CN', {hour12: false})}` : ''}`;
    $('result-count').textContent = `${format(run.tasks.length)} 条`;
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
    const base = 'Go 服务进程实测 · 单核满载 = 100%，多核可超过 100%。瞬时/峰值最小采样窗口250ms，避免结束短窗口尖峰。';
    $('resource-note').textContent = sampled ? `${base} 整机 ${format(resources.cpu_cores)} 个逻辑核占比 ${percent(resources.cpu_machine_percent)}。不包含浏览器、代理和目标服务器。` : `${base} 不包含浏览器、代理和目标服务器。`;
  }
  function filteredTasks() {
    if (!currentRun) return [];
    const filter = $('status-filter').value;
    if (filter === 'all') return currentRun.tasks;
    return currentRun.tasks.filter((task) => filter === 'active' ? ACTIVE_STATES.has(task.status) : task.status === filter);
  }
  function cell(text, className) {
    const td = document.createElement('td');
    td.textContent = text;
    if (className) td.className = className;
    return td;
  }
  function renderTasks() {
    const tasks = filteredTasks();
    const pages = Math.ceil(tasks.length / PAGE_SIZE);
    page = Math.min(Math.max(1, page), Math.max(1, pages));
    const offset = (page - 1) * PAGE_SIZE;
    const visible = tasks.slice(offset, offset + PAGE_SIZE);
    const fragment = document.createDocumentFragment();
    visible.forEach((task) => {
      const row = document.createElement('tr');
      row.append(cell(`#${task.id}`, 'task-id'));
      const statusCell = document.createElement('td');
      const status = document.createElement('span');
      const knownStatus = Object.hasOwn(STATUS_LABELS, task.status) ? task.status : 'queued';
      status.className = `task-status ${knownStatus}`;
      status.textContent = STATUS_LABELS[task.status] || '未知状态';
      statusCell.append(status);
      row.append(statusCell);
      row.append(cell(task.attempt ? `${format(task.attempt)} 次` : '—'));
      row.append(cell(task.http_status ? String(task.http_status) : '—'));
      row.append(cell(task.latency_ms !== undefined && task.latency_ms !== null && task.status !== 'queued' ? `${format(task.latency_ms)} ms` : '—'));
      const proxy = redact(task.proxy);
      const proxyCell = cell(proxy || '—', 'proxy-cell');
      proxyCell.title = proxy;
      row.append(proxyCell);
      const successDetail = currentRun.response_mode === 'status_only' ? 'HTTP 状态成功，未验证正文完整' : currentRun.response_mode === 'sample_body' ? '响应采样完成（最多64KiB）' : '请求已完成（历史条件）';
      const detail = redact(task.error || (task.status === 'succeeded' ? successDetail : ''));
      const code = redact(task.error_code);
      const error = cell(`${code ? `[${code}] ` : ''}${detail || '—'}`, `error-cell${task.error ? ' has-error' : ''}`);
      const timing=task.timing;
      const timingText=timing ? `SOCKS5建连 ${Number(timing.connect_ms||0).toFixed(1)} ms · TLS ${Number(timing.tls_ms||0).toFixed(1)} ms · 首字节等待 ${Number(timing.ttfb_ms||0).toFixed(1)} ms（无首字节时为0） · 完整响应头 ${timing.headers_ms === undefined ? '—' : Number(timing.headers_ms).toFixed(1)} ms · 正文读取 ${timing.body_read_ms === undefined ? '—' : Number(timing.body_read_ms).toFixed(1)} ms · 正文样本 ${timing.body_bytes === undefined ? '—' : format(timing.body_bytes)} 字节` : '';
      error.title = `${error.textContent}${timingText ? ' | '+timingText : ''}`;
      row.append(error);
      fragment.append(row);
    });
    $('task-body').replaceChildren(fragment);
    $('empty-state').hidden = visible.length > 0;
    const emptyTitle = $('empty-state').querySelector('h3');
    const emptyDescription = $('empty-state').querySelector('p');
    emptyTitle.textContent = currentRun ? '没有符合筛选条件的请求' : '等待第一次运行';
    emptyDescription.textContent = currentRun ? '切换状态筛选，查看其他请求。' : '填写代理来源并开始执行，真实请求会出现在这里。';
    $('page-description').textContent = tasks.length ? `第 ${format(offset + 1)}–${format(offset + visible.length)} 条，共 ${format(tasks.length)} 条` : '每页 50 条';
    $('page-number').textContent = `${pages ? page : 0} / ${pages}`;
    $('previous-page').disabled = page <= 1;
    $('next-page').disabled = page >= pages;
  }
  function schedulePoll(generation) {
    if (generation !== requestGeneration || !currentRun || currentRun.status !== 'running') return;
    pollTimer = setTimeout(() => poll(generation), document.hidden ? POLL_INTERVAL * 2 : POLL_INTERVAL);
  }
  async function poll(generation) {
    if (generation !== requestGeneration || !currentRun) return;
    if (pollController) pollController.abort();
    const controller = new AbortController();
    pollController = controller;
    const id = currentRun.id;
    try {
      const snapshot = await request(`/api/runs/${encodeURIComponent(id)}`, {signal: controller.signal});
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
    if (submitting || (currentRun && currentRun.status === 'running')) return;
    if (!form.reportValidity()) return;
    const proxySource = $('proxy-url').value.trim();
    if (!proxySource && !serverConfigured) { showError('请填写代理 API URL 或 SOCKS5 地址。'); $('proxy-url').focus(); return; }
    const total = Number($('total').value);
    const concurrency = Number($('concurrency').value);
    if (concurrency > total) { showError('并发数不能大于总请求数。'); $('concurrency').focus(); return; }
    const payload = {
      proxy_api_url: proxySource, target_url: $('target-url').value.trim(),
      total, concurrency, response_mode: $('response-mode').value, proxy_count: Number($('proxy-count-input').value), proxy_ttl_seconds: Number($('proxy-ttl').value), timeout_seconds: Number($('timeout').value), max_attempts: Number($('attempts').value),
    };
    submitting = true;
    showError('');
    setFormState();
    stopPolling();
    const generation = ++requestGeneration;
    try {
      const snapshot = await request('/api/runs', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(payload)});
      if (generation !== requestGeneration) return;
      page = 1;
      $('status-filter').value = 'all';
      setSnapshot(snapshot);
      $('proxy-url').value = '';
      $('proxy-url').type = 'password';
      $('toggle-secret').textContent = '显示';
      $('toggle-secret').setAttribute('aria-label', '显示代理来源');
      $('toggle-secret').setAttribute('aria-pressed', 'false');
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
  $('cancel-button').addEventListener('click', async () => {
    if (!currentRun || currentRun.status !== 'running' || canceling) return;
    canceling = true;
    setFormState();
    stopPolling();
    const generation = ++requestGeneration;
    const id = currentRun.id;
    try {
      const snapshot = await request(`/api/runs/${encodeURIComponent(id)}/cancel`, {method: 'POST'});
      if (generation !== requestGeneration) return;
      setSnapshot(snapshot);
      showError('');
    } catch (error) {
      showError(`取消请求未确认：${error.message}。正在继续读取任务状态。`);
    } finally {
      canceling = false;
      setFormState();
      schedulePoll(generation);
    }
  });
  $('total').addEventListener('input', setFormState);
  $('status-filter').addEventListener('change', () => { page = 1; renderTasks(); });
  $('previous-page').addEventListener('click', () => { page--; renderTasks(); });
  $('next-page').addEventListener('click', () => { page++; renderTasks(); });
  $('refresh-button').addEventListener('click', () => {
    if (!currentRun) return;
    stopPolling();
    const generation = ++requestGeneration;
    void poll(generation);
  });
  document.addEventListener('visibilitychange', () => {
    if (document.hidden || !currentRun || currentRun.status !== 'running') return;
    stopPolling();
    const generation = ++requestGeneration;
    void poll(generation);
  });
  window.addEventListener('pagehide', () => { requestGeneration++; stopPolling(); });

  async function loadConfig() {
    try {
      const config = await request('/api/config');
      if (config.fd_limits && $('fd-note')) {
        const limits=config.fd_limits;
        $('fd-note').textContent=limits.supported ? `进程 FD 软限制 ${format(limits.fd_soft)} · 内核单进程上限 ${limits.fd_kernel_per_process ? format(limits.fd_kernel_per_process) : '未知'} · 预留 ${format(limits.fd_reserve)} · 不会自动修改系统参数。` : '当前系统不支持 FD 预检。';
      }
      if (Number.isInteger(config.default_proxy_ttl_seconds) && config.default_proxy_ttl_seconds >= 1 && config.default_proxy_ttl_seconds <= 86400) $('proxy-ttl').value = String(config.default_proxy_ttl_seconds);
      if (['status_only', 'sample_body'].includes(config.default_response_mode)) $('response-mode').value = config.default_response_mode;
      serverConfigured = Boolean(config.proxy_configured);
      if (Number.isInteger(config.max_concurrency) && config.max_concurrency > 0) $('concurrency').max = String(config.max_concurrency);
      if (Number.isInteger(config.max_total) && config.max_total > 0) $('total').max = String(config.max_total);
      if (typeof config.default_target_url === 'string' && config.default_target_url) $('target-url').value = config.default_target_url;
      if (serverConfigured) {
        $('proxy-url').required = false;
        $('proxy-url').placeholder = '已配置服务器代理源，可留空';
        $('proxy-help').textContent = '已配置服务端代理接口，可留空。代理按池数量分批获取后复用，不会为每个请求重复调用接口。';
      }
    } catch (error) {
      serviceStatus(false, 'Go 服务暂不可用');
      showError(`无法读取配置：${error.message}。请确认服务已启动后刷新页面。`);
    }
  }
  renderTasks();
  void loadConfig();
})();
