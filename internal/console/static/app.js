(function () {
  'use strict';

  const TOKEN_KEY = 'tally_console_maintenance_token';
  const THEME_KEY = 'tally_console_theme';

  const STATUS_ORDER = ['RESERVED', 'IN_FLIGHT', 'UNCERTAIN', 'CONSERVATIVE_SETTLED', 'SETTLED', 'RELEASED'];
  const STATUS_META = {
    RESERVED: { label: '已预占', cls: 'badge-cyan', desc: '已冻结预算，尚未取得上游发送权' },
    IN_FLIGHT: { label: '调用中', cls: 'badge-blue', desc: '已获发送权，上游请求进行中' },
    UNCERTAIN: { label: '待对账', cls: 'badge-amber', desc: '用量未知，冻结保留等待审计证据' },
    CONSERVATIVE_SETTLED: { label: '保守扣减', cls: 'badge-orange', desc: '对账窗口到期按预占扣减，支持迟到调差' },
    SETTLED: { label: '已结算', cls: 'badge-green', desc: '已按可信用量结算并释放剩余冻结' },
    RELEASED: { label: '已释放', cls: 'badge-gray', desc: '冻结全额退回，未产生净扣' },
  };
  const EVENT_LABEL = {
    RESERVED: '预占冻结', IN_FLIGHT: '取得发送权', UNCERTAIN: '标记待对账',
    RELEASED: '释放冻结', SETTLED_DIRECT: '据实结算', CONSERVATIVE_SETTLED: '保守扣减', ADJUSTED: '迟到证据调差',
  };
  const PAGE_META = {
    overview: ['总览看板', '预算冻结、净扣与实例账务状态实时总览'],
    ledger: ['请求账本', '检索逐笔请求账务状态、预占实耗与追加流水（不记录提示词原文）'],
    reconcile: ['对账中心', '为用量未知或保守扣减的请求导入服务商逐笔审计证据'],
    playground: ['调试台', '直接经网关发起调用，实时观察配额冻结、结算与幂等行为'],
  };

  const state = {
    token: sessionStorage.getItem(TOKEN_KEY) || '',
    view: 'overview',
    models: [],
    overview: null,
    lastOverviewAt: 0,
    lastLedgerAt: 0,
    lastRecQueueAt: 0,
    lastDrawerAt: 0,
    ledger: { status: '', model: '', client_result: '', q: '', limit: 50, offset: 0 },
    ledgerTotal: 0,
    recTab: 'UNCERTAIN',
    recSelectedId: null,
    recView: null,
    recJsonMode: false,
    pg: {
      abort: null, reqId: null, reasoning: '', content: '', raw: '',
      events: 0, rawMode: false, usageText: '', pollTimer: null, lastLedger: null, pollNotFound: false,
    },
    drawerId: null,
    drawerData: null,
  };

  const $ = (id) => document.getElementById(id);

  function h(tag, attrs) {
    const node = document.createElement(tag);
    if (attrs) {
      for (const [k, v] of Object.entries(attrs)) {
        if (v === null || v === undefined || v === false) continue;
        if (k === 'class') node.className = v;
        else if (k === 'text') node.textContent = v;
        else if (k === 'onclick') node.addEventListener('click', v);
        else if (k === 'oninput') node.addEventListener('input', v);
        else if (k === 'onchange') node.addEventListener('change', v);
        else if (k === 'onkeydown') node.addEventListener('keydown', v);
        else if (k === 'value') node.value = v;
        else if (k === 'disabled') node.disabled = true;
        else node.setAttribute(k, String(v));
      }
    }
    for (let i = 2; i < arguments.length; i++) appendChild(node, arguments[i]);
    return node;
  }

  function appendChild(node, child) {
    if (child === null || child === undefined || child === false) return;
    if (Array.isArray(child)) {
      child.forEach((c) => appendChild(node, c));
    } else if (child instanceof Node) {
      node.appendChild(child);
    } else {
      node.appendChild(document.createTextNode(String(child)));
    }
  }

  function clear(node) {
    while (node.firstChild) node.removeChild(node.firstChild);
  }

  function setChildren(id, children) {
    const node = $(id);
    clear(node);
    appendChild(node, children);
  }

  function badge(text, cls) {
    return h('span', { class: 'badge ' + (cls || 'badge-gray'), text });
  }

  function statusBadge(status) {
    const meta = STATUS_META[status] || { label: status, cls: 'badge-gray' };
    return badge(meta.label + ' · ' + status, meta.cls);
  }

  function clientBadge(result) {
    const map = { COMPLETED: 'badge-green', PENDING: 'badge-blue', DISCONNECTED: 'badge-amber', INCOMPLETE: 'badge-orange', FAILED: 'badge-red' };
    return badge(result || '-', map[result] || 'badge-gray');
  }

  function fmtNum(n) {
    if (n === null || n === undefined || Number.isNaN(Number(n))) return '-';
    return Number(n).toLocaleString('en-US');
  }

  function fmtSigned(n) {
    if (n === null || n === undefined) return '-';
    if (n > 0) return '+' + fmtNum(n);
    if (n < 0) return '-' + fmtNum(-n);
    return '0';
  }

  function fmtTime(iso) {
    if (!iso) return '-';
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return iso;
    const p = (x) => String(x).padStart(2, '0');
    return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds());
  }

  function fmtClock(iso) {
    if (!iso) return '-';
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return iso;
    return [d.getHours(), d.getMinutes(), d.getSeconds()].map((x) => String(x).padStart(2, '0')).join(':');
  }

  function relTime(iso) {
    if (!iso) return '';
    const diff = Math.floor((Date.now() - new Date(iso).getTime()) / 1000);
    if (diff < 5) return '刚刚';
    if (diff < 60) return diff + ' 秒前';
    if (diff < 3600) return Math.floor(diff / 60) + ' 分钟前';
    if (diff < 86400) return Math.floor(diff / 3600) + ' 小时前';
    return Math.floor(diff / 86400) + ' 天前';
  }

  function toast(message, kind) {
    const el = h('div', { class: 'toast toast-' + (kind || 'info'), text: message });
    $('toasts').appendChild(el);
    setTimeout(() => el.remove(), 4500);
  }

  async function copyText(text) {
    try {
      await navigator.clipboard.writeText(text);
      toast('已复制到剪贴板', 'success');
    } catch (_) {
      const ta = h('textarea', { class: 'input', value: text });
      document.body.appendChild(ta);
      ta.select();
      try { document.execCommand('copy'); toast('已复制', 'success'); } catch (e) { toast('复制失败', 'error'); }
      ta.remove();
    }
  }

  function uuid() {
    if (crypto.randomUUID) return crypto.randomUUID();
    const b = crypto.getRandomValues(new Uint8Array(16));
    b[6] = (b[6] & 0x0f) | 0x40;
    b[8] = (b[8] & 0x3f) | 0x80;
    const hex = Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('');
    return hex.slice(0, 8) + '-' + hex.slice(8, 12) + '-' + hex.slice(12, 16) + '-' + hex.slice(16, 20) + '-' + hex.slice(20);
  }

  async function requestJSON(path, options) {
    const opts = options || {};
    const headers = Object.assign({ Authorization: 'Bearer ' + state.token }, opts.headers || {});
    if (opts.body !== undefined && !headers['Content-Type']) headers['Content-Type'] = 'application/json';
    let resp;
    try {
      resp = await fetch(path, { method: opts.method || 'GET', headers, body: opts.body, signal: opts.signal });
    } catch (err) {
      if (err.name === 'AbortError') throw err;
      return { ok: false, status: 0, headers: resp ? resp.headers : new Headers(), data: { error: { message: '无法连接网关服务：' + err.message } } };
    }
    const text = await resp.text();
    let data = null;
    try { data = text ? JSON.parse(text) : null; } catch (_) { data = { error: { message: text || ('HTTP ' + resp.status) } }; }
    if (resp.status === 401) {
      handleUnauthorized('维护者令牌无效或已变更，请重新输入令牌');
    }
    return { ok: resp.ok, status: resp.status, headers: resp.headers, data };
  }

  function errorMessage(result) {
    const d = result.data;
    if (d && d.error) {
      return d.error.message || d.error.code || JSON.stringify(d.error);
    }
    return 'HTTP ' + result.status;
  }

  function handleUnauthorized(message) {
    state.token = '';
    sessionStorage.removeItem(TOKEN_KEY);
    stopPlaygroundLedgerPoll();
    if (state.pg.abort) state.pg.abort.abort();
    closeDrawer();
    $('app').classList.add('hidden');
    $('login-overlay').classList.remove('hidden');
    const errBox = $('login-error');
    if (message) {
      errBox.textContent = message;
      errBox.classList.remove('hidden');
    }
    $('login-token').focus();
  }

  async function connectWithToken(token) {
    state.token = token;
    const result = await requestJSON('/console/api/overview');
    if (!result.ok) {
      state.token = '';
      throw new Error(result.status === 401 ? '令牌校验失败（401）：请确认输入的是维护者令牌而非业务令牌' : errorMessage(result));
    }
    sessionStorage.setItem(TOKEN_KEY, token);
    state.overview = result.data;
    $('login-error').classList.add('hidden');
    $('login-overlay').classList.add('hidden');
    $('app').classList.remove('hidden');
    populateModelSelects();
    renderOverview(result.data);
    routeFromHash(true);
    state.lastOverviewAt = Date.now();
  }

  function navigate(view) {
    if (location.hash !== '#/' + view) location.hash = '#/' + view;
    else switchView(view);
  }

  function routeFromHash(force) {
    const raw = (location.hash || '#/overview').replace(/^#\//, '').split('?')[0];
    const view = PAGE_META[raw] ? raw : 'overview';
    if (force || view !== state.view) switchView(view);
  }

  function switchView(view) {
    state.view = view;
    document.querySelectorAll('.nav-item').forEach((btn) => btn.classList.toggle('active', btn.dataset.nav === view));
    document.querySelectorAll('.view').forEach((sec) => sec.classList.toggle('hidden', sec.id !== 'view-' + view));
    $('page-title').textContent = PAGE_META[view][0];
    $('page-subtitle').textContent = PAGE_META[view][1];
    $('sidebar').classList.remove('open');
    window.scrollTo(0, 0);
    $('auto-refresh').value = (view === 'overview' || view === 'ledger') ? '5000' : '0';
    if (view === 'overview') loadOverview(true);
    else if (view === 'ledger') loadLedger(false);
    else if (view === 'reconcile') loadReconcileQueue(false);
    else if (view === 'playground') loadModelsIfNeeded();
  }

  function populateModelSelects() {
    const models = state.models;
    const sig = models.map((m) => m.name).join('|');
    const filterSel = $('filter-model');
    if (filterSel.dataset.sig !== sig) {
      const current = filterSel.value;
      clear(filterSel);
      filterSel.appendChild(h('option', { value: '', text: '全部模型' }));
      models.forEach((m) => filterSel.appendChild(h('option', { value: m.name, text: m.name + ' (' + m.provider + ')' })));
      filterSel.value = current;
      filterSel.dataset.sig = sig;
    }
    const pgSel = $('pg-model');
    if (pgSel.dataset.sig !== sig) {
      clear(pgSel);
      models.forEach((m) => pgSel.appendChild(h('option', { value: m.name, text: m.name + ' — ' + m.provider + (m.available ? '' : '（未配置凭证）') })));
      const mock = models.find((m) => m.name === 'mock-qwen');
      if (mock) pgSel.value = mock.name;
      pgSel.dataset.sig = sig;
    }
    renderPgModelInfo();
  }

  async function loadModelsIfNeeded() {
    if (state.models.length) { populateModelSelects(); return; }
    const res = await requestJSON('/console/api/models');
    if (res.ok && res.data && Array.isArray(res.data.models)) {
      state.models = res.data.models;
      populateModelSelects();
    }
  }

  function renderSidebar(data) {
    $('side-project').textContent = data.project_id || '-';
    $('side-boot').textContent = data.boot_id ? data.boot_id.slice(0, 8) + '…' : '-';
    $('side-boot').title = data.boot_id || '';
    const ready = !!data.ready;
    setChildren('side-ready', [h('i', { class: 'dot ' + (ready ? 'dot-green' : 'dot-red') }), ready ? '就绪（持锁）' : '未就绪']);
    $('conn-pill').innerHTML = '';
    appendChild($('conn-pill'), [h('i', { class: 'dot ' + (ready ? 'dot-green' : 'dot-red') }), ready ? '网关就绪' : '实例未就绪']);
  }

  async function loadOverview(silent) {
    const res = await requestJSON('/console/api/overview');
    if (!res.ok) {
      if (!silent) toast('读取总览失败：' + errorMessage(res), 'error');
      return;
    }
    state.overview = res.data;
    state.models = res.data.models || [];
    state.lastOverviewAt = Date.now();
    populateModelSelects();
    renderOverview(res.data);
    const recent = await requestJSON('/console/api/requests?limit=6&offset=0');
    if (recent.ok) renderRecentRequests(recent.data.items || []);
  }

  function renderRecentRequests(items) {
    if (!items.length) {
      setChildren('overview-recent-requests', h('tr', null, h('td', { colspan: '5', class: 'empty-state', text: '暂无请求记录' })));
      return;
    }
    setChildren('overview-recent-requests', items.map((item) => h('tr', { class: 'clickable', onclick: () => openDrawer(item.request_id) },
      h('td', { class: 'muted small', text: fmtClock(item.created_at) }),
      h('td', { text: item.model }),
      h('td', null, statusBadge(item.accounting_status)),
      h('td', { class: 'num mono', text: fmtNum(item.reserved_tokens) }),
      h('td', { class: 'num mono', text: fmtNum(item.charged_tokens) })
    )));
  }

  function renderOverview(data) {
    renderSidebar(data);
    const q = data.accounting.quota;
    const acc = data.accounting;
    $('eq-available').textContent = fmtNum(q.available_tokens);
    $('eq-frozen').textContent = fmtNum(q.frozen_tokens);
    $('eq-charged').textContent = fmtNum(q.charged_tokens);
    $('eq-budget').textContent = fmtNum(q.budget_tokens);
    $('eq-debt').textContent = fmtNum(q.debt_tokens);

    $('kpi-budget').textContent = fmtNum(q.budget_tokens);
    $('kpi-available').textContent = fmtNum(q.available_tokens);
    $('kpi-frozen').textContent = fmtNum(q.frozen_tokens);
    $('kpi-charged').textContent = fmtNum(q.charged_tokens);
    $('kpi-unclosed').textContent = '未关闭冻结 ' + fmtNum(acc.unclosed_frozen_tokens) + ' tokens';
    $('kpi-charged-split').textContent = '确认 ' + fmtNum(acc.confirmed_charged_tokens) + ' · 保守 ' + fmtNum(acc.conservative_charged_tokens);
    const debtEl = $('kpi-debt');
    debtEl.textContent = q.debt_tokens > 0 ? '当前欠额 ' + fmtNum(q.debt_tokens) + ' tokens（新请求将被拒绝 402）' : '净余额 ' + fmtNum(q.net_tokens) + ' · 无欠额';
    debtEl.className = 'kpi-foot ' + (q.debt_tokens > 0 ? 'debt-warn' : 'muted');

    const denom = Math.max(1, q.available_tokens + q.frozen_tokens + q.charged_tokens);
    $('bar-charged').style.width = (q.charged_tokens * 100 / denom) + '%';
    $('bar-frozen').style.width = (q.frozen_tokens * 100 / denom) + '%';
    const usedPct = q.budget_tokens > 0 ? ((q.frozen_tokens + q.charged_tokens) / q.budget_tokens * 100).toFixed(1) : '0.0';
    $('budget-pct-label').textContent = '冻结 + 净扣占预算 ' + usedPct + '%';

    const counts = data.status_counts || {};
    setChildren('status-grid', STATUS_ORDER.map((status) => {
      const meta = STATUS_META[status];
      return h('button', { type: 'button', class: 'status-tile', onclick: () => goLedgerStatus(status) },
        h('div', { class: 'status-tile-top' }, badge(meta.label, meta.cls)),
        h('div', { class: 'status-tile-count', text: fmtNum(counts[status] || 0) }),
        h('div', { class: 'status-tile-code', text: status })
      );
    }));

    const timings = data.timings || {};
    const tDefs = [
      ['reservation', '预算预占 Reservation', 'Reserve 事务（含项目行锁）'],
      ['settlement', '结算耗时 Settlement', 'Settle 事务（据实扣减）'],
      ['project_lock', '项目行锁等待 Lock wait', 'LockProjectQuota 等待时长'],
    ];
    setChildren('timing-list', tDefs.map(([key, label, desc]) => {
      const t = timings[key] || { avg_ms: 0, count: 0, total_seconds: 0 };
      return h('div', { class: 'timing-row' },
        h('div', null, h('div', { class: 'timing-name', text: label }), h('div', { class: 'timing-desc', text: desc })),
        h('div', { class: 'timing-stats' },
          h('div', { class: 'timing-avg', text: Number(t.avg_ms).toFixed(2) + ' ms' }),
          h('div', { class: 'timing-meta', text: fmtNum(t.count) + ' 次 · 累计 ' + Number(t.total_seconds).toFixed(3) + ' s' })
        )
      );
    }));

    const uncertain = counts.UNCERTAIN || 0;
    const cons = counts.CONSERVATIVE_SETTLED || 0;
    const badgeEl = $('reconcile-badge');
    badgeEl.textContent = fmtNum(uncertain + cons);
    badgeEl.classList.toggle('hidden', uncertain + cons === 0);
    $('rec-count-uncertain').textContent = fmtNum(uncertain);
    $('rec-count-cons').textContent = fmtNum(cons);

    setChildren('overview-events', (data.recent_events || []).map((ev) => h('div', { class: 'event-row' },
      h('div', { class: 'event-left' },
        badge(EVENT_LABEL[ev.event_type] || ev.event_type, eventBadgeClass(ev.event_type)),
        h('button', { type: 'button', class: 'link-btn mono', text: ev.request_id.slice(0, 8) + '…', title: ev.request_id + '（点击打开账本）', onclick: () => openDrawer(ev.request_id) })
      ),
      h('div', { class: 'event-deltas' },
        deltaSpan('冻结', ev.frozen_delta),
        deltaSpan('净扣', ev.charged_delta),
        h('span', { class: 'muted', title: ev.actor }, fmtClock(ev.created_at))
      )
    )));
  }

  function eventBadgeClass(type) {
    return { RESERVED: 'badge-cyan', IN_FLIGHT: 'badge-blue', UNCERTAIN: 'badge-amber', RELEASED: 'badge-gray', SETTLED_DIRECT: 'badge-green', CONSERVATIVE_SETTLED: 'badge-orange', ADJUSTED: 'badge-violet' }[type] || 'badge-gray';
  }

  function deltaSpan(label, value) {
    const cls = value > 0 ? 'delta-pos' : value < 0 ? 'delta-neg' : 'delta-zero';
    return h('span', { class: cls, text: label + ' ' + fmtSigned(value) });
  }

  function goLedgerStatus(status) {
    state.ledger.status = status;
    state.ledger.offset = 0;
    $('filter-status').value = status;
    navigate('ledger');
    loadLedger(false);
  }

  async function loadLedger(silent) {
    const f = state.ledger;
    const params = new URLSearchParams({ limit: String(f.limit), offset: String(f.offset) });
    if (f.status) params.set('status', f.status);
    if (f.model) params.set('model', f.model);
    if (f.client_result) params.set('client_result', f.client_result);
    if (f.q) params.set('q', f.q);
    const res = await requestJSON('/console/api/requests?' + params.toString());
    if (!res.ok) {
      if (!silent) toast('查询账本失败：' + errorMessage(res), 'error');
      return;
    }
    state.ledgerTotal = res.data.total || 0;
    state.lastLedgerAt = Date.now();
    renderLedgerTable(res.data.items || []);
  }

  function renderLedgerTable(items) {
    const f = state.ledger;
    $('ledger-total').textContent = '共 ' + fmtNum(state.ledgerTotal) + ' 笔';
    $('ledger-empty').classList.toggle('hidden', items.length > 0);
    const rows = items.map((item) => {
      const canRec = item.accounting_status === 'UNCERTAIN' || item.accounting_status === 'CONSERVATIVE_SETTLED';
      const actions = [h('button', { type: 'button', class: 'btn btn-ghost btn-sm', text: '明细', onclick: (e) => { e.stopPropagation(); openDrawer(item.request_id); } })];
      if (canRec) {
        actions.push(h('button', { type: 'button', class: 'btn btn-secondary btn-sm', text: '对账', onclick: (e) => { e.stopPropagation(); gotoReconcile(item.request_id, item.accounting_status); } }));
      }
      return h('tr', { class: 'clickable', onclick: () => openDrawer(item.request_id) },
        h('td', { class: 'small' }, h('div', { text: fmtTime(item.created_at) }), h('div', { class: 'muted', text: relTime(item.created_at) })),
        h('td', null,
          h('div', { class: 'id-cell', text: item.request_id.slice(0, 13) + '…', title: item.request_id }),
          item.idempotency_key ? h('div', { class: 'muted small mono', text: 'key: ' + (item.idempotency_key.length > 16 ? item.idempotency_key.slice(0, 16) + '…' : item.idempotency_key), title: '幂等键: ' + item.idempotency_key }) : null
        ),
        h('td', null, h('div', { text: item.model }), h('div', { class: 'muted small', text: item.provider })),
        h('td', null, statusBadge(item.accounting_status)),
        h('td', null, clientBadge(item.client_result)),
        h('td', { class: 'num mono', text: fmtNum(item.reserved_tokens) }),
        h('td', { class: 'num mono', text: item.actual_tokens === null || item.actual_tokens === undefined ? '-' : fmtNum(item.actual_tokens) }),
        h('td', { class: 'num mono', text: fmtNum(item.charged_tokens) }),
        h('td', null, h('div', { class: 'model-info' }, actions))
      );
    });
    setChildren('ledger-tbody', rows);
    const page = Math.floor(f.offset / f.limit) + 1;
    const pages = Math.max(1, Math.ceil(state.ledgerTotal / f.limit));
    const from = state.ledgerTotal === 0 ? 0 : f.offset + 1;
    const to = Math.min(f.offset + f.limit, state.ledgerTotal);
    $('ledger-page-info').textContent = '第 ' + page + ' / ' + pages + ' 页（' + from + '–' + to + '）';
    $('ledger-prev').disabled = f.offset <= 0;
    $('ledger-next').disabled = f.offset + f.limit >= state.ledgerTotal;
  }

  function kvSection(title, pairs) {
    const dl = h('dl', { class: 'kv-grid' });
    pairs.forEach(([k, v]) => {
      if (v === undefined) return;
      const valNode = v instanceof Node ? v : h('span', { text: v === null ? '-' : String(v) });
      dl.appendChild(h('dt', { text: k }));
      dl.appendChild(h('dd', null, valNode));
    });
    return h('div', { class: 'detail-section' }, h('h4', { text: title }), dl);
  }

  async function openDrawer(requestId) {
    state.drawerId = requestId;
    $('drawer-backdrop').classList.remove('hidden');
    $('ledger-drawer').classList.remove('hidden');
    $('drawer-body').scrollTop = 0;
    setChildren('drawer-body', h('div', { class: 'empty-state', text: '加载账本详情…' }));
    await loadDrawer();
  }

  function closeDrawer() {
    state.drawerId = null;
    state.drawerData = null;
    $('drawer-backdrop').classList.add('hidden');
    $('ledger-drawer').classList.add('hidden');
  }

  async function loadDrawer() {
    if (!state.drawerId) return;
    const id = state.drawerId;
    const res = await requestJSON('/console/api/ledger/' + encodeURIComponent(id));
    if (!state.drawerId || id !== state.drawerId) return;
    if (!res.ok) {
      setChildren('drawer-body', h('div', { class: 'inline-alert alert-danger', text: '加载失败：' + errorMessage(res) }));
      return;
    }
    state.drawerData = res.data;
    state.lastDrawerAt = Date.now();
    renderDrawer(res.data);
  }

  function buildReservationRows(r, u, v) {
    const pairs = [
      ['输入正文估算 input_content', fmtNum(r.input_content_tokens)],
      ['结构开销 input_overhead', fmtNum(r.input_overhead_tokens)],
      ['输入安全余量 input_margin', fmtNum(r.input_margin_tokens)],
      ['输出上限 output_limit', fmtNum(r.output_limit_tokens)],
      ['输出安全余量 output_margin', fmtNum(r.output_margin_tokens)],
    ];
    const rows = pairs.map((pair) => {
      const tr = h('tr');
      tr.appendChild(h('td', { text: pair[0] }));
      tr.appendChild(h('td', { class: 'num mono', text: pair[1] }));
      return tr;
    });
    const addRow = (label, value, bold) => {
      const labelCell = h('td');
      const valueCell = h('td', { class: 'num mono' });
      if (bold) {
        labelCell.appendChild(h('strong', { text: label }));
        valueCell.appendChild(h('strong', { text: value }));
      } else {
        labelCell.textContent = label;
        valueCell.textContent = value;
      }
      rows.push(h('tr', null, labelCell, valueCell));
    };
    addRow('预占合计 reserved_tokens', fmtNum(r.reserved_tokens), true);
    addRow('实际输入 input_tokens', u ? fmtNum(u.input_tokens) : '-', false);
    addRow('实际输出 output_tokens', u ? fmtNum(u.output_tokens) : '-', false);
    addRow('实耗总计 usage.total', u ? fmtNum(u.total_tokens) : '-', true);
    addRow('净扣 charged_tokens', fmtNum(v.charged_tokens), true);
    return rows;
  }

  function renderDrawer(v) {
    const r = v.reservation || {};
    const u = v.usage;
    const meta = STATUS_META[v.accounting_status] || { desc: '' };
    const diff = v.charged_tokens - r.reserved_tokens;
    const diffText = v.accounting_status === 'SETTLED'
      ? (diff < 0 ? '退回 ' + fmtNum(-diff) + ' tokens（预占多于实耗）' : diff > 0 ? '补扣 ' + fmtNum(diff) + ' tokens' : '实扣与预占一致')
      : '尚未据实结算';

    $('drawer-reconcile').classList.toggle('hidden', !(v.accounting_status === 'UNCERTAIN' || v.accounting_status === 'CONSERVATIVE_SETTLED'));

    const body = $('drawer-body');
    const scrollTop = body.scrollTop;
    clear(body);
    appendChild(body, [
      h('div', { class: 'card-head wrap' }, [
        h('div', { class: 'model-info' }, [statusBadge(v.accounting_status), clientBadge(v.client_result), badge(v.model, 'badge-blue')]),
        h('button', { type: 'button', class: 'btn btn-secondary btn-sm', text: '复制 Request ID', onclick: () => copyText(v.request_id) })
      ]),
      h('div', { class: 'muted small', text: meta.desc }),
      kvSection('请求与尝试标识', [
        ['request_id', v.request_id], ['attempt_id', v.attempt_id], ['boot_id', v.boot_id],
        ['provider', v.provider], ['provider_account_scope', v.provider_account_scope],
        ['provider_request_id', v.provider_request_id || '-'], ['provider_stream_id', v.provider_stream_id || '-'],
        ['metering_version', v.metering_version],
        ['request_digest', h('span', { class: 'mono', title: v.request_digest, text: v.request_digest ? v.request_digest.slice(0, 28) + '…' : '-' })],
      ]),
      h('div', { class: 'detail-section' },
        h('h4', { text: '预占拆解 vs 据实用量' }),
        h('table', { class: 'table' },
          h('thead', null, h('tr', null, h('th', { text: '项目' }), h('th', { class: 'num', text: 'Tokens' }))),
          h('tbody', null, buildReservationRows(r, u, v))
        ),
        h('div', { class: 'muted small', text: diffText })
      ),
      kvSection('关键时间', [
        ['created_at', fmtTime(v.created_at)], ['completed_at', v.completed_at ? fmtTime(v.completed_at) : '-（未完成）'],
        ['request_deadline', fmtTime(v.request_deadline)],
        ['reconcile_deadline', v.reconcile_deadline ? fmtTime(v.reconcile_deadline) : '-'],
      ]),
      kvSection('读取时项目配额快照', [
        ['预算 budget', fmtNum(v.quota.budget_tokens)], ['冻结 frozen', fmtNum(v.quota.frozen_tokens)],
        ['净扣 charged', fmtNum(v.quota.charged_tokens)], ['可用 available', fmtNum(v.quota.available_tokens)],
        ['欠额 debt', fmtNum(v.quota.debt_tokens)],
      ]),
      h('div', { class: 'detail-section' },
        h('h4', { text: '账务流水时间线（' + (v.ledger ? v.ledger.length : 0) + ' 条）' }),
        h('div', { class: 'timeline' }, (v.ledger || []).map((ev) => h('div', { class: 'tl-item' },
          h('div', { class: 'tl-head' },
            badge('#' + ev.sequence, 'badge-gray'),
            badge(EVENT_LABEL[ev.event_type] || ev.event_type, eventBadgeClass(ev.event_type)),
            h('span', { class: 'muted small mono', text: ev.event_type })
          ),
          h('div', { class: 'tl-meta' },
            deltaSpan('冻结', ev.frozen_delta),
            deltaSpan('净扣', ev.charged_delta),
            h('span', { text: 'actor: ' + ev.actor }),
            h('span', { text: fmtTime(ev.created_at) })
          ),
          ev.evidence_ref ? h('div', { class: 'tl-meta', text: 'evidence_ref: ' + ev.evidence_ref }) : null
        )))
      )
    ]);
    body.scrollTop = scrollTop;
  }

  async function loadReconcileQueue(silent) {
    const tab = state.recTab;
    const res = await requestJSON('/console/api/requests?status=' + encodeURIComponent(tab) + '&limit=100&offset=0');
    if (!res.ok) {
      if (!silent) toast('读取待对账队列失败：' + errorMessage(res), 'error');
      return;
    }
    state.lastRecQueueAt = Date.now();
    const items = res.data.items || [];
    if (tab === 'UNCERTAIN') $('rec-count-uncertain').textContent = fmtNum(res.data.total || 0);
    else $('rec-count-cons').textContent = fmtNum(res.data.total || 0);

    const list = items.map((item) => h('div', {
      class: 'queue-item' + (item.request_id === state.recSelectedId ? ' selected' : ''),
      role: 'button', tabindex: '0',
      onclick: () => selectReconcileItem(item.request_id),
      onkeydown: (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); selectReconcileItem(item.request_id); } },
    },
      h('div', { class: 'queue-item-top' }, badge(item.model, 'badge-blue'), h('span', { class: 'mono small', text: item.request_id.slice(0, 13) + '…' })),
      h('div', { class: 'queue-item-mid' },
        h('span', { text: '预占 ' + fmtNum(item.reserved_tokens) + ' · 已扣 ' + fmtNum(item.charged_tokens) }),
        h('span', { text: item.reconcile_deadline ? '对账截止 ' + fmtTime(item.reconcile_deadline) : '已超窗口 / 可迟到调差' })
      ),
      h('div', { class: 'queue-item-mid muted small' },
        h('span', { text: item.provider + ' · ' + item.client_result }),
        h('span', { text: fmtTime(item.created_at) + '（' + relTime(item.created_at) + '）' })
      )
    ));
    setChildren('reconcile-queue', list.length ? list : h('div', { class: 'empty-state', text: tab === 'UNCERTAIN' ? '当前没有 UNCERTAIN（待对账）请求' : '当前没有保守扣减的请求' }));
  }

  function setRecTab(tab) {
    state.recTab = tab;
    $('rec-tab-uncertain').classList.toggle('active', tab === 'UNCERTAIN');
    $('rec-tab-conservative').classList.toggle('active', tab === 'CONSERVATIVE_SETTLED');
    loadReconcileQueue(false);
  }

  async function selectReconcileItem(requestId) {
    state.recSelectedId = requestId;
    $('rec-open-detail').disabled = false;
    $('rec-submit').disabled = false;
    $('reconcile-result').classList.add('hidden');
    const res = await requestJSON('/console/api/ledger/' + encodeURIComponent(requestId));
    if (!res.ok) {
      toast('读取请求详情失败：' + errorMessage(res), 'error');
      return;
    }
    state.recView = res.data;
    const v = res.data;
    if (state.recTab !== v.accounting_status) {
      state.recTab = v.accounting_status;
      $('rec-tab-uncertain').classList.toggle('active', state.recTab === 'UNCERTAIN');
      $('rec-tab-conservative').classList.toggle('active', state.recTab === 'CONSERVATIVE_SETTLED');
    }
    $('rec-attempt-id').value = v.attempt_id;
    $('rec-provider').value = v.provider;
    $('rec-scope').value = v.provider_account_scope;
    $('rec-model').value = v.model;
    $('rec-provider-req').value = v.provider_request_id || '';
    $('rec-source').value = 'provider_audit';
    $('rec-recorded-at').value = new Date().toISOString();
    $('rec-input-tokens').value = '';
    $('rec-output-tokens').value = '';
    $('rec-total-tokens').value = '0';
    setRecTargetBanner();
    if (state.recJsonMode) $('rec-json').value = JSON.stringify(buildEvidenceObject(), null, 2);
    loadReconcileQueue(true);
  }

  function setRecTargetBanner() {
    const box = $('rec-target');
    clear(box);
    if (!state.recView) {
      box.textContent = '请先从左侧选择一笔请求以载入上下文';
      return;
    }
    const v = state.recView;
    appendChild(box, [
      h('div', null, [statusBadge(v.accounting_status), ' ', clientBadge(v.client_result)]),
      h('div', { class: 'small' }, h('code', { text: v.request_id })),
      h('div', { class: 'muted small', text: '预占 ' + fmtNum(v.reservation.reserved_tokens) + ' tokens · 当前净扣 ' + fmtNum(v.charged_tokens) + ' tokens · 账户范围 ' + v.provider_account_scope }),
    ]);
  }

  function buildEvidenceObject() {
    const inputRaw = $('rec-input-tokens').value.trim();
    const outputRaw = $('rec-output-tokens').value.trim();
    const inputTokens = inputRaw === '' ? 0 : Number(inputRaw);
    const outputTokens = outputRaw === '' ? 0 : Number(outputRaw);
    return {
      attempt_id: $('rec-attempt-id').value.trim(),
      provider: $('rec-provider').value.trim(),
      provider_account_scope: $('rec-scope').value.trim(),
      model: $('rec-model').value.trim(),
      provider_request_id: $('rec-provider-req').value.trim(),
      source: 'provider_audit',
      recorded_at: $('rec-recorded-at').value.trim(),
      input_tokens: inputTokens,
      output_tokens: outputTokens,
      total_tokens: (Number.isFinite(inputTokens) ? inputTokens : 0) + (Number.isFinite(outputTokens) ? outputTokens : 0),
    };
  }

  function updateRecTotal() {
    const obj = buildEvidenceObject();
    $('rec-total-tokens').value = String(obj.total_tokens);
  }

  function toggleRecJsonMode() {
    if (!state.recJsonMode) {
      $('rec-json').value = JSON.stringify(buildEvidenceObject(), null, 2);
      $('rec-fields').classList.add('hidden');
      $('rec-json').classList.remove('hidden');
      $('btn-rec-json').textContent = '切换表单模式';
      state.recJsonMode = true;
    } else {
      try {
        const obj = JSON.parse($('rec-json').value);
        if (typeof obj.attempt_id === 'string') $('rec-attempt-id').value = obj.attempt_id;
        if (typeof obj.provider === 'string') $('rec-provider').value = obj.provider;
        if (typeof obj.provider_account_scope === 'string') $('rec-scope').value = obj.provider_account_scope;
        if (typeof obj.model === 'string') $('rec-model').value = obj.model;
        if (typeof obj.provider_request_id === 'string') $('rec-provider-req').value = obj.provider_request_id;
        if (typeof obj.recorded_at === 'string') $('rec-recorded-at').value = obj.recorded_at;
        $('rec-input-tokens').value = obj.input_tokens !== undefined ? String(obj.input_tokens) : '';
        $('rec-output-tokens').value = obj.output_tokens !== undefined ? String(obj.output_tokens) : '';
        updateRecTotal();
      } catch (e) {
        toast('JSON 解析失败，未切回表单：' + e.message, 'error');
        return;
      }
      $('rec-json').classList.add('hidden');
      $('rec-fields').classList.remove('hidden');
      $('btn-rec-json').textContent = '切换 JSON 模式';
      state.recJsonMode = false;
    }
  }

  async function submitReconcile(e) {
    e.preventDefault();
    const requestId = state.recSelectedId;
    if (!requestId) return;
    let evidence;
    if (state.recJsonMode) {
      try { evidence = JSON.parse($('rec-json').value); } catch (err) {
        showRecResult(false, '证据 JSON 格式错误：' + err.message);
        return;
      }
    } else {
      evidence = buildEvidenceObject();
    }
    if (state.recJsonMode) {
      if (!Number.isInteger(evidence.input_tokens) || !Number.isInteger(evidence.output_tokens) || evidence.input_tokens < 0 || evidence.output_tokens < 0) {
        showRecResult(false, 'input_tokens 与 output_tokens 必须为非负整数');
        return;
      }
    } else if ($('rec-input-tokens').value.trim() === '' || $('rec-output-tokens').value.trim() === '') {
      showRecResult(false, '请填写 input_tokens 与 output_tokens（非负整数）');
      return;
    } else if (!Number.isInteger(evidence.input_tokens) || !Number.isInteger(evidence.output_tokens) || evidence.input_tokens < 0 || evidence.output_tokens < 0) {
      showRecResult(false, 'input_tokens 与 output_tokens 必须为非负整数');
      return;
    }
    const btn = $('rec-submit');
    btn.disabled = true;
    btn.textContent = '导入中…';
    const res = await requestJSON('/console/api/ledger/' + encodeURIComponent(requestId) + '/reconcile', {
      method: 'POST', body: JSON.stringify(evidence),
    });
    btn.disabled = false;
    btn.textContent = '提交证据并结算';
    if (!res.ok) {
      showRecResult(false, '导入被拒绝（HTTP ' + res.status + '）：' + errorMessage(res));
      return;
    }
    showRecResult(true, res.data, state.recView);
    toast('证据导入成功', 'success');
    loadOverview(true);
    loadReconcileQueue(true);
    requestJSON('/console/api/ledger/' + encodeURIComponent(requestId)).then((fresh) => {
      if (fresh.ok && state.recSelectedId === requestId) {
        state.recView = fresh.data;
        setRecTargetBanner();
      }
    });
  }

  function showRecResult(ok, payload, priorView) {
    const box = $('reconcile-result');
    box.className = 'result-box ' + (ok ? 'alert-success' : 'alert-danger');
    clear(box);
    if (!ok) {
      box.appendChild(h('div', { class: 'result-title', text: '证据未采纳' }));
      box.appendChild(h('div', { text: payload }));
      box.classList.remove('hidden');
      return;
    }
    const wasConservative = priorView && priorView.accounting_status === 'CONSERVATIVE_SETTLED';
    const priorReserved = priorView ? priorView.reservation.reserved_tokens : 0;
    const deltaValue = wasConservative ? (payload.adjustment_tokens || 0) : payload.charged_tokens - priorReserved;
    let explain = '实扣与先前扣减一致，无调差。';
    if (payload.duplicate) explain = '相同证据已存在（幂等返回），未重复记账。';
    else if (wasConservative) {
      explain = deltaValue < 0 ? '保守扣减高于审计实耗，已向预算退回 ' + fmtNum(-deltaValue) + ' tokens。'
        : deltaValue > 0 ? '审计实耗高于保守扣减，已补扣 ' + fmtNum(deltaValue) + ' tokens。' : '实扣与保守扣减一致，无调差。';
    } else {
      const frozen = priorReserved;
      explain = '已释放全部预占冻结 ' + fmtNum(frozen) + ' tokens，并按审计用量净扣 ' + fmtNum(payload.charged_tokens) + ' tokens' +
        (deltaValue < 0 ? '（较预占少扣 ' + fmtNum(-deltaValue) + '）' : deltaValue > 0 ? '（较预占多扣 ' + fmtNum(deltaValue) + '）' : '（与预占一致）') + '。';
    }
    appendChild(box, [
      h('div', { class: 'result-title', text: payload.duplicate ? '重复证据已识别' : '证据采纳并结算完成' }),
      h('div', { text: explain }),
      h('div', { class: 'result-grid' },
        h('div', { class: 'result-cell' }, h('span', { class: 'lbl', text: '账务状态' }), h('span', { class: 'val', text: payload.accounting_status })),
        h('div', { class: 'result-cell' }, h('span', { class: 'lbl', text: '当前净扣 tokens' }), h('span', { class: 'val', text: fmtNum(payload.charged_tokens) })),
        h('div', { class: 'result-cell' }, h('span', { class: 'lbl', text: wasConservative ? '调差 tokens' : '较预占差额' }), h('span', { class: 'val', text: fmtSigned(deltaValue) }))
      ),
      h('button', { type: 'button', class: 'btn btn-secondary btn-sm', text: '打开该请求完整账本', onclick: () => openDrawer(payload.request_id) })
    ]);
    box.classList.remove('hidden');
  }

  function gotoReconcile(requestId, status) {
    closeDrawer();
    state.recTab = status === 'CONSERVATIVE_SETTLED' ? 'CONSERVATIVE_SETTLED' : 'UNCERTAIN';
    $('rec-tab-uncertain').classList.toggle('active', state.recTab === 'UNCERTAIN');
    $('rec-tab-conservative').classList.toggle('active', state.recTab === 'CONSERVATIVE_SETTLED');
    navigate('reconcile');
    loadReconcileQueue(true).then(() => selectReconcileItem(requestId));
  }

  function renderPgModelInfo() {
    const name = $('pg-model').value;
    const model = state.models.find((m) => m.name === name);
    const box = $('pg-model-info');
    clear(box);
    if (!model) return;
    appendChild(box, [
      badge('上游 ' + model.provider, model.provider === 'mock' ? 'badge-green' : 'badge-blue'),
      model.available ? badge('凭证已配置', 'badge-green') : badge('未配置上游凭证（将返回 503，不冻结配额）', 'badge-amber'),
      h('span', { text: '默认输出上限 ' + fmtNum(model.default_output_tokens) + ' · 最大 ' + fmtNum(model.max_output_tokens) + ' · 输入余量 ' + model.input_margin_tokens + ' · 输出余量 ' + model.output_margin_tokens }),
    ]);
    $('pg-max-tokens').placeholder = '默认 ' + model.default_output_tokens;
  }

  function addMessageRow(role, content) {
    const row = h('div', { class: 'msg-row' });
    const sel = h('select', { class: 'input select-sm' });
    ['user', 'system', 'assistant'].forEach((r) => sel.appendChild(h('option', { value: r, text: r })));
    sel.value = role || 'user';
    const ta = h('textarea', { class: 'input', placeholder: '输入消息内容…', text: content || '' });
    const removeBtn = h('button', {
      type: 'button', class: 'btn btn-ghost btn-sm', text: '移除',
      onclick: () => {
        if ($('pg-messages').children.length <= 1) { toast('至少保留一条消息', 'warn'); return; }
        row.remove();
      },
    });
    row.appendChild(h('div', { class: 'msg-row-head' }, sel, removeBtn));
    row.appendChild(ta);
    $('pg-messages').appendChild(row);
  }

  function collectPgBody() {
    const messages = [];
    document.querySelectorAll('#pg-messages .msg-row').forEach((row) => {
      const role = row.querySelector('select').value;
      const content = row.querySelector('textarea').value;
      if (content.trim() !== '') messages.push({ role, content });
    });
    if (!messages.length) throw new Error('请至少填写一条非空消息');
    const body = { model: $('pg-model').value, messages, stream: $('pg-stream').checked };
    const maxTokens = $('pg-max-tokens').value.trim();
    if (maxTokens !== '') body.max_completion_tokens = Number(maxTokens);
    const thinking = $('pg-thinking').value;
    if (thinking !== '') body.enable_thinking = thinking === 'true';
    if (body.stream && $('pg-include-usage').checked) body.stream_options = { include_usage: true };
    return body;
  }

  function setPgRawMode(rawMode) {
    state.pg.rawMode = rawMode;
    $('pg-tab-preview').classList.toggle('active', !rawMode);
    $('pg-tab-raw').classList.toggle('active', rawMode);
    $('pg-preview').classList.toggle('hidden', rawMode);
    $('pg-raw').classList.toggle('hidden', !rawMode);
  }

  function resetPgOutput() {
    const pg = state.pg;
    pg.reasoning = ''; pg.content = ''; pg.raw = ''; pg.events = 0; pg.usageText = ''; pg.lastLedger = null;
    $('pg-error').classList.add('hidden');
    $('pg-reasoning').textContent = '';
    $('pg-reasoning-wrap').classList.add('hidden');
    $('pg-content').textContent = '等待响应…';
    $('pg-content').classList.add('muted');
    $('pg-raw').textContent = '';
    $('pg-usage-line').textContent = '';
    $('pg-http-status').className = 'badge badge-blue';
    $('pg-http-status').textContent = '进行中';
    $('pg-duration').textContent = '';
    $('pg-header-chips').textContent = '';
    clear($('pg-header-chips'));
    const reqBtn = $('pg-request-id');
    reqBtn.classList.add('hidden');
    $('pg-goto-reconcile').classList.add('hidden');
    setPgRawMode(false);
  }

  async function sendPlayground(e) {
    if (e) e.preventDefault();
    if (state.pg.abort) return;
    let body;
    try { body = collectPgBody(); } catch (err) { toast(err.message, 'warn'); return; }

    resetPgOutput();
    const idem = $('pg-idem').value.trim();
    const headers = {};
    if (idem) headers['Idempotency-Key'] = idem;
    const controller = new AbortController();
    state.pg.abort = controller;
    $('pg-send').disabled = true;
    $('pg-abort').disabled = false;
    stopPlaygroundLedgerPoll();
    state.pg.pollNotFound = false;
    state.pg.lastLedger = null;
    setChildren('pg-ledger-box', h('div', { class: 'muted small', text: '正在发起请求并跟踪账本写入…' }));
    $('pg-refresh-ledger').disabled = true;

    const started = performance.now();
    let statusBadgeSet = false;
    try {
      const resp = await fetch('/console/api/chat/completions', {
        method: 'POST',
        headers: Object.assign({ 'Content-Type': 'application/json', Authorization: 'Bearer ' + state.token }, headers),
        body: JSON.stringify(body),
        signal: controller.signal,
      });
      if (resp.status === 401) handleUnauthorized('维护者令牌无效，请重新登录');

      const reqId = resp.headers.get('X-Request-Id');
      state.pg.reqId = reqId;
      const statusEl = $('pg-http-status');
      statusEl.className = 'badge ' + (resp.status === 200 ? 'badge-green' : resp.status === 402 ? 'badge-amber' : resp.status === 409 || resp.status === 422 ? 'badge-violet' : 'badge-red');
      statusEl.textContent = 'HTTP ' + resp.status;
      statusBadgeSet = true;

      const chips = [];
      if (reqId) {
        chips.push(h('span', { class: 'header-chip', text: 'X-Request-Id: ' + reqId }));
        const reqBtn = $('pg-request-id');
        reqBtn.textContent = '账本 ' + reqId.slice(0, 8) + '…';
        reqBtn.classList.remove('hidden');
        $('pg-refresh-ledger').disabled = false;
      }
      const reserved = resp.headers.get('X-Reserved-Tokens');
      const est = resp.headers.get('X-Input-Estimate');
      const upstreamId = resp.headers.get('X-Upstream-Request-Id');
      if (reserved !== null) chips.push(h('span', { class: 'header-chip', text: 'X-Reserved-Tokens: ' + reserved }));
      if (est !== null) chips.push(h('span', { class: 'header-chip', text: 'X-Input-Estimate: ' + est }));
      if (upstreamId) chips.push(h('span', { class: 'header-chip', text: '上游 ID: ' + upstreamId }));
      setChildren('pg-header-chips', chips);

      const contentType = resp.headers.get('Content-Type') || '';
      if (contentType.includes('text/event-stream')) {
        if (reqId) startPlaygroundLedgerPoll(reqId);
        await readSSEStream(resp, started);
        if (reqId) setTimeout(() => { if (state.pg.reqId === reqId) loadPgLedgerOnce(reqId); }, 600);
      } else {
        const text = await resp.text();
        $('pg-duration').textContent = Math.round(performance.now() - started) + ' ms';
        handleNonStreamBody(text, resp.status);
        if (reqId) {
          state.pg.reqId = reqId;
          loadPgLedgerOnce(reqId);
          setTimeout(() => { if (state.pg.reqId === reqId) loadPgLedgerOnce(reqId); }, 1000);
        }
      }
    } catch (err) {
      if (err.name === 'AbortError') {
        $('pg-http-status').className = 'badge badge-red';
        $('pg-http-status').textContent = '客户端已断开';
        $('pg-error').className = 'inline-alert alert-warn';
        $('pg-error').textContent = '已在浏览器侧中止请求并关闭连接。网关收到断开后会取消上游并执行账务收尾：若已发出但用量未知，将保留冻结并进入 UNCERTAIN。下方正在自动追踪账本变化…';
        $('pg-error').classList.remove('hidden');
        $('pg-duration').textContent = Math.round(performance.now() - started) + ' ms';
        if (state.pg.reqId) startPlaygroundLedgerPoll(state.pg.reqId);
      } else {
        $('pg-http-status').className = 'badge badge-red';
        if (!statusBadgeSet) $('pg-http-status').textContent = '网络错误';
        showPgError('请求异常：' + err.message);
      }
    } finally {
      state.pg.abort = null;
      $('pg-send').disabled = false;
      $('pg-abort').disabled = true;
    }
  }

  async function readSSEStream(resp, started) {
    const reader = resp.body.getReader();
    const decoder = new TextDecoder();
    let buf = '';
    let eventLines = [];
    let firstChunkAt = null;

    const processEvent = (data) => {
      state.pg.raw += 'data: ' + data + '\n\n';
      if (data.trim() === '[DONE]') {
        state.pg.raw += '\n';
        $('pg-raw').textContent = state.pg.raw;
        return;
      }
      let obj;
      try { obj = JSON.parse(data); } catch (_) {
        $('pg-raw').textContent = state.pg.raw;
        return;
      }
      if (obj.error) {
        showPgError('流内账务/错误事件：' + (obj.error.message || JSON.stringify(obj.error)));
      }
      state.pg.events++;
      const choice = obj.choices && obj.choices[0];
      const delta = choice ? (choice.delta || choice.message || {}) : {};
      if (typeof delta.reasoning_content === 'string') state.pg.reasoning += delta.reasoning_content;
      if (typeof delta.content === 'string') state.pg.content += delta.content;
      if (obj.usage && obj.usage.total_tokens !== undefined) {
        const it = obj.usage.prompt_tokens !== undefined ? obj.usage.prompt_tokens : obj.usage.input_tokens;
        const ot = obj.usage.completion_tokens !== undefined ? obj.usage.completion_tokens : obj.usage.output_tokens;
        state.pg.usageText = 'usage：input=' + it + ' · output=' + ot + ' · total=' + obj.usage.total_tokens + ' · 已收事件 ' + state.pg.events;
      }
      if (firstChunkAt === null) {
        firstChunkAt = performance.now();
        $('pg-duration').textContent = '首事件 ' + Math.round(firstChunkAt - started) + ' ms';
      }
      renderPgPreview();
    };

    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true });
      let idx;
      while ((idx = buf.indexOf('\n')) !== -1) {
        let line = buf.slice(0, idx);
        buf = buf.slice(idx + 1);
        if (line.endsWith('\r')) line = line.slice(0, -1);
        if (line === '') {
          if (eventLines.length) {
            processEvent(eventLines.join('\n'));
            eventLines = [];
          }
        } else if (line.startsWith('data:')) {
          eventLines.push(line.slice(5).replace(/^ /, ''));
        }
      }
    }
    buf += decoder.decode();
    if (buf.startsWith('data:')) {
      eventLines.push(buf.slice(5).replace(/^ /, ''));
    }
    if (eventLines.length) processEvent(eventLines.join('\n'));
    $('pg-duration').textContent = ($('pg-duration').textContent ? $('pg-duration').textContent + ' · ' : '') + '总计 ' + Math.round(performance.now() - started) + ' ms · SSE 事件 ' + state.pg.events;
    if (!state.pg.raw) {
      state.pg.raw = '（流式连接结束，未收到 data 事件）';
      $('pg-raw').textContent = state.pg.raw;
    }
  }

  function handleNonStreamBody(text, status) {
    let obj = null;
    try { obj = JSON.parse(text); } catch (_) { obj = null; }
    state.pg.raw = obj ? JSON.stringify(obj, null, 2) : text;
    $('pg-raw').textContent = state.pg.raw;
    if (obj && obj.error) {
      const typeInfo = obj.error.type || obj.error.code || '';
      showPgError('HTTP ' + status + (typeInfo ? ' [' + typeInfo + '] ' : ' ') + '：' + (obj.error.message || JSON.stringify(obj.error)) + (obj.retryable === false ? '（网关标记 retryable=false，请勿盲目重试）' : ''));
      $('pg-content').textContent = '（本次请求未产生新的模型响应）';
      if (obj.request_id) {
        state.pg.reqId = obj.request_id;
        const reqBtn = $('pg-request-id');
        reqBtn.textContent = '原账本 ' + obj.request_id.slice(0, 8) + '…（点击查看）';
        reqBtn.classList.remove('hidden');
        $('pg-refresh-ledger').disabled = false;
        loadPgLedgerOnce(obj.request_id);
      }
      return;
    }
    if (obj && obj.choices && obj.choices[0]) {
      const msg = obj.choices[0].message || {};
      state.pg.reasoning = typeof msg.reasoning_content === 'string' ? msg.reasoning_content : '';
      state.pg.content = typeof msg.content === 'string' ? msg.content : JSON.stringify(msg);
      if (obj.usage) {
        const it = obj.usage.prompt_tokens !== undefined ? obj.usage.prompt_tokens : obj.usage.input_tokens;
        const ot = obj.usage.completion_tokens !== undefined ? obj.usage.completion_tokens : obj.usage.output_tokens;
        state.pg.usageText = 'usage：input=' + it + ' · output=' + ot + ' · total=' + obj.usage.total_tokens;
      }
    } else {
      state.pg.content = state.pg.raw;
    }
    renderPgPreview();
  }

  function showPgError(message) {
    const el = $('pg-error');
    el.className = 'inline-alert alert-danger';
    el.textContent = message;
    el.classList.remove('hidden');
  }

  function renderPgPreview() {
    if (state.pg.reasoning) {
      $('pg-reasoning-wrap').classList.remove('hidden');
      $('pg-reasoning').textContent = state.pg.reasoning;
    }
    const contentEl = $('pg-content');
    contentEl.textContent = state.pg.content || (state.pg.reasoning ? '（思考阶段尚无正文输出）' : '（未收到正文内容）');
    contentEl.classList.toggle('muted', !state.pg.content);
    if (!state.pg.usageText) {
      $('pg-usage-line').textContent = '已接收 SSE 事件 ' + state.pg.events + ' 个';
    } else {
      $('pg-usage-line').textContent = state.pg.usageText;
    }
    $('pg-raw').textContent = state.pg.raw;
    const preview = $('pg-preview');
    preview.scrollTop = preview.scrollHeight;
  }

  function stopPlaygroundLedgerPoll() {
    if (state.pg.pollTimer) {
      clearTimeout(state.pg.pollTimer);
      state.pg.pollTimer = null;
    }
  }

  function startPlaygroundLedgerPoll(requestId) {
    stopPlaygroundLedgerPoll();
    state.pg.lastLedger = null;
    state.pg.pollNotFound = false;
    let ticks = 0;
    const tick = async () => {
      if (state.pg.reqId !== requestId) return;
      ticks++;
      const found = await loadPgLedgerOnce(requestId);
      if (!found && state.pg.pollNotFound) return;
      const st = state.pg.lastLedger && state.pg.lastLedger.accounting_status;
      const settledDone = (st === 'SETTLED' || st === 'RELEASED') && state.pg.lastLedger.client_result !== 'PENDING';
      if (settledDone) {
        state.pg.pollTimer = setTimeout(async () => {
          if (state.pg.reqId === requestId) await loadPgLedgerOnce(requestId);
        }, 900);
        return;
      }
      if (ticks >= 30) return;
      state.pg.pollTimer = setTimeout(tick, st === 'UNCERTAIN' || st === 'CONSERVATIVE_SETTLED' ? 2500 : 1200);
    };
    tick();
  }

  async function loadPgLedgerOnce(requestId) {
    const res = await requestJSON('/console/api/ledger/' + encodeURIComponent(requestId));
    if (state.pg.reqId !== requestId) return false;
    if (!res.ok) {
      if (res.status === 404) {
        state.pg.pollNotFound = true;
        setChildren('pg-ledger-box', h('div', { class: 'muted small', text: '该请求未写入账本：在预占准入前即被网关拒绝（如余额不足 402、模型未配置 503 或参数非法 400），未冻结任何配额。重复请求 409/422 请查看其返回的原 Request ID。' }));
      } else {
        setChildren('pg-ledger-box', h('div', { class: 'muted small', text: '读取账本失败：' + errorMessage(res) }));
      }
      return false;
    }
    state.pg.lastLedger = res.data;
    renderPgLedger(res.data);
    return true;
  }

  function renderPgLedger(v) {
    const st = v.accounting_status;
    const frozenStep = st === 'RESERVED' ? 'current' : 'done';
    const flightStep = st === 'IN_FLIGHT' ? 'current' : (st === 'RESERVED' ? '' : 'done');
    const endLabel = st === 'SETTLED' ? '已结算' : st === 'RELEASED' ? '已释放' : st === 'UNCERTAIN' ? '待对账' : st === 'CONSERVATIVE_SETTLED' ? '保守扣减' : '待收尾';
    const endStep = (st === 'SETTLED' || st === 'RELEASED' || st === 'UNCERTAIN' || st === 'CONSERVATIVE_SETTLED') ? 'done' : '';

    const u = v.usage;
    const diff = v.charged_tokens - v.reservation.reserved_tokens;
    setChildren('pg-ledger-box', [
      h('div', { class: 'pg-ledger-step' },
        h('span', { class: 'step-chip ' + frozenStep, text: '1 预占冻结' }),
        h('span', { class: 'step-arrow', text: '→' }),
        h('span', { class: 'step-chip ' + flightStep, text: '2 上游调用' }),
        h('span', { class: 'step-arrow', text: '→' }),
        h('span', { class: 'step-chip ' + endStep, text: '3 ' + endLabel })
      ),
      h('div', { class: 'model-info' }, [statusBadge(st), clientBadge(v.client_result)]),
      h('div', { class: 'pg-ledger-grid' },
        h('div', { class: 'result-cell' }, h('span', { class: 'lbl', text: '预占 tokens' }), h('span', { class: 'val', text: fmtNum(v.reservation.reserved_tokens) })),
        h('div', { class: 'result-cell' }, h('span', { class: 'lbl', text: '实耗 tokens' }), h('span', { class: 'val', text: u ? fmtNum(u.total_tokens) : '-' })),
        h('div', { class: 'result-cell' }, h('span', { class: 'lbl', text: '净扣 tokens' }), h('span', { class: 'val', text: fmtNum(v.charged_tokens) })),
        h('div', { class: 'result-cell' }, h('span', { class: 'lbl', text: '项目可用余额' }), h('span', { class: 'val', text: fmtNum(v.quota.available_tokens) }))
      ),
      h('div', { class: 'muted small', text: st === 'SETTLED' ? (diff <= 0 ? '预占冻结已全部释放，实扣比预占少 ' + fmtNum(-diff) + ' tokens' : '实扣比预占多 ' + fmtNum(diff) + ' tokens') : st === 'UNCERTAIN' ? '冻结中的 ' + fmtNum(v.reservation.reserved_tokens) + ' tokens 仍被保留，可导入审计证据调差' : st === 'CONSERVATIVE_SETTLED' ? '已按预占保守扣减，迟到证据可退差' : '请求进行中或等待收尾，实时状态自动轮询中…' })
    ]);

    const gotoBtn = $('pg-goto-reconcile');
    const canRec = st === 'UNCERTAIN' || st === 'CONSERVATIVE_SETTLED';
    gotoBtn.classList.toggle('hidden', !canRec);
    if (canRec) gotoBtn.onclick = () => gotoReconcile(v.request_id, st);
  }

  function bindEvents() {
    $('login-form').addEventListener('submit', async (e) => {
      e.preventDefault();
      const token = $('login-token').value.trim();
      if (!token) return;
      const btn = $('login-submit');
      btn.disabled = true;
      btn.textContent = '连接中…';
      try {
        await connectWithToken(token);
        $('login-token').value = '';
        toast('已连接 Tally 控制台', 'success');
      } catch (err) {
        $('login-error').textContent = err.message;
        $('login-error').classList.remove('hidden');
      } finally {
        btn.disabled = false;
        btn.textContent = '连接控制台';
      }
    });

    document.querySelectorAll('.nav-item').forEach((btn) => btn.addEventListener('click', () => navigate(btn.dataset.nav)));
    window.addEventListener('hashchange', () => { if (state.token) routeFromHash(false); });

    $('btn-theme').addEventListener('click', () => {
      const next = document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark';
      document.documentElement.dataset.theme = next;
      localStorage.setItem(THEME_KEY, next);
    });
    const savedTheme = localStorage.getItem(THEME_KEY);
    if (savedTheme === 'light' || savedTheme === 'dark') document.documentElement.dataset.theme = savedTheme;

    $('btn-change-token').addEventListener('click', () => handleUnauthorized('请重新输入维护者令牌'));
    $('btn-menu').addEventListener('click', () => $('sidebar').classList.toggle('open'));
    $('btn-refresh').addEventListener('click', () => refreshCurrentView(false));

    $('goto-all-ledger').addEventListener('click', () => { resetLedgerFilters(); navigate('ledger'); loadLedger(false); });

    $('ledger-filters').addEventListener('submit', (e) => {
      e.preventDefault();
      state.ledger.status = $('filter-status').value;
      state.ledger.model = $('filter-model').value;
      state.ledger.client_result = $('filter-client').value;
      state.ledger.q = $('filter-q').value.trim();
      state.ledger.limit = Number($('ledger-limit').value);
      state.ledger.offset = 0;
      loadLedger(false);
    });
    $('filter-reset').addEventListener('click', () => { resetLedgerFilters(); loadLedger(false); });
    $('ledger-limit').addEventListener('change', () => {
      state.ledger.limit = Number($('ledger-limit').value);
      state.ledger.offset = 0;
      loadLedger(false);
    });
    $('ledger-prev').addEventListener('click', () => { state.ledger.offset = Math.max(0, state.ledger.offset - state.ledger.limit); loadLedger(true); });
    $('ledger-next').addEventListener('click', () => { if (state.ledger.offset + state.ledger.limit < state.ledgerTotal) { state.ledger.offset += state.ledger.limit; loadLedger(true); } });

    $('rec-tab-uncertain').addEventListener('click', () => setRecTab('UNCERTAIN'));
    $('rec-tab-conservative').addEventListener('click', () => setRecTab('CONSERVATIVE_SETTLED'));
    $('btn-rec-json').addEventListener('click', toggleRecJsonMode);
    $('btn-rec-now').addEventListener('click', () => { $('rec-recorded-at').value = new Date().toISOString(); });
    ['rec-input-tokens', 'rec-output-tokens'].forEach((id) => $(id).addEventListener('input', updateRecTotal));
    $('reconcile-form').addEventListener('submit', submitReconcile);
    $('rec-open-detail').addEventListener('click', () => { if (state.recSelectedId) openDrawer(state.recSelectedId); });

    $('pg-model').addEventListener('change', renderPgModelInfo);
    $('pg-add-msg').addEventListener('click', () => addMessageRow('user', ''));
    $('pg-gen-idem').addEventListener('click', () => { $('pg-idem').value = uuid(); toast('已生成新的幂等键'); });
    $('pg-reset-key').addEventListener('click', () => { $('pg-idem').value = uuid(); toast('幂等键已重置，下一次将是全新逻辑调用'); });
    $('pg-form').addEventListener('submit', sendPlayground);
    $('pg-abort').addEventListener('click', () => { if (state.pg.abort) state.pg.abort.abort(); });
    $('pg-tab-preview').addEventListener('click', () => setPgRawMode(false));
    $('pg-tab-raw').addEventListener('click', () => setPgRawMode(true));
    $('pg-request-id').addEventListener('click', () => { if (state.pg.reqId) openDrawer(state.pg.reqId); });
    $('pg-refresh-ledger').addEventListener('click', () => { if (state.pg.reqId) loadPgLedgerOnce(state.pg.reqId); });

    $('drawer-close').addEventListener('click', closeDrawer);
    $('drawer-backdrop').addEventListener('click', closeDrawer);
    $('drawer-refresh').addEventListener('click', loadDrawer);
    $('drawer-copy').addEventListener('click', () => { if (state.drawerData) copyText(JSON.stringify(state.drawerData, null, 2)); });
    $('drawer-reconcile').addEventListener('click', () => { if (state.drawerData) gotoReconcile(state.drawerData.request_id, state.drawerData.accounting_status); });
    document.addEventListener('keydown', (e) => { if (e.key === 'Escape' && state.drawerId) closeDrawer(); });

    setInterval(tick, 1000);
  }

  function resetLedgerFilters() {
    state.ledger = { status: '', model: '', client_result: '', q: '', limit: Number($('ledger-limit').value) || 50, offset: 0 };
    $('filter-status').value = '';
    $('filter-model').value = '';
    $('filter-client').value = '';
    $('filter-q').value = '';
  }

  function refreshCurrentView(silent) {
    if (!state.token) return;
    if (state.view === 'overview') loadOverview(silent);
    else if (state.view === 'ledger') loadLedger(silent);
    else if (state.view === 'reconcile') loadReconcileQueue(silent);
    else if (state.view === 'playground' && state.pg.reqId) loadPgLedgerOnce(state.pg.reqId);
    if (state.drawerId) loadDrawer();
  }

  function tick() {
    if (!state.token || document.hidden) return;
    const interval = Number($('auto-refresh').value) || 0;
    const now = Date.now();
    if (interval > 0) {
      if (state.view === 'overview' && now - state.lastOverviewAt >= interval) loadOverview(true);
      else if (state.view === 'ledger' && now - state.lastLedgerAt >= interval) loadLedger(true);
      else if (state.view === 'reconcile' && now - state.lastRecQueueAt >= interval) loadReconcileQueue(true);
    }
    if (state.drawerId && state.drawerData && (state.drawerData.accounting_status === 'RESERVED' || state.drawerData.accounting_status === 'IN_FLIGHT') && now - state.lastDrawerAt >= 2000) {
      loadDrawer();
    }
  }

  addMessageRow('user', '你好，请简要说明什么是 Token 配额账本。');
  $('pg-idem').value = uuid();
  bindEvents();

  if (state.token) {
    connectWithToken(state.token).catch(() => { handleUnauthorized(''); });
  }
})();
