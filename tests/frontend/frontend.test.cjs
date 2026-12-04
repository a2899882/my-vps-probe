const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const cp = require('node:child_process');
const { compile } = require('@vue/compiler-dom');
const root = path.resolve(__dirname, '../..');

function loadUI(file, fetch, options = {}) {
  const html = fs.readFileSync(path.join(root, 'server', file), 'utf8');
  const scripts = [...html.matchAll(/<script(?:\s[^>]*)?>([\s\S]*?)<\/script>/g)].map(m => m[1]).filter(s => s.trim());
  let api;
  const storage = { getItem() { return null; }, setItem() {}, removeItem() {} };
  const sandbox = {
    Vue: { shallowRef: value => ({ value }), ref: value => ({ value }), reactive: x => x, computed: f => ({ get value() { return f(); } }), watch() {}, onMounted() {}, onUnmounted() {}, nextTick: () => Promise.resolve(), createApp: options => ({ mount() { api = options.setup(); } }) },
    localStorage: storage, sessionStorage: storage, window: {},
    document: { getElementById: () => null, documentElement: { dataset: {} } },
    matchMedia: () => ({ matches: false }), setTimeout() {}, clearTimeout() {}, setInterval() {}, clearInterval() {},
    fetch, TextEncoder, TextDecoder, Uint8Array, btoa, atob, console, AbortController,
    crypto: require('node:crypto').webcrypto,
    location: { origin: 'https://synthetic.example' }, confirm: () => true
  };
  Object.assign(sandbox, options.globals || {});
  Object.assign(sandbox.Vue, options.vue || {});
  vm.createContext(sandbox);
  for (const code of scripts) vm.runInContext(code, sandbox);
  return api;
}

for (const file of ['admin.html', 'index.html']) {
  test(`${file} Vue template and scripts compile`, () => {
    const html = fs.readFileSync(path.join(root, 'server', file), 'utf8');
    const template = html.match(/<body[^>]*>([\s\S]*?)<script>/)[1];
    const errors = [];
    const { code } = compile(template, { onError: e => errors.push(e) });
    assert.deepEqual(errors, []);
    new Function('Vue', code);
    loadUI(file, async () => { throw Error('unexpected request'); });
  });
}

test('notification configuration round-trip preserves false switches, zero duration, per-node toggles, and TCP block alert', async () => {
  let saved;
  let config = {
    site_name: 'Test',
    admin_user: 'admin',
    nodes: [
      { id: 'demo', name: 'Demo 1', token: 'token-demo-1', group: 'HK' },
      { id: 'node2', name: 'Demo 2', token: 'token-demo-2', group: 'US优化' }
    ],
    group_order: ['US优化', 'HK'],
    ping_tasks: [],
    telegram: { enabled: false }
  };
  const api = loadUI('admin.html', async (url, options = {}) => {
    if (url === '/api/admin/config') {
      if (options.method === 'POST') { saved = JSON.parse(options.body); config = saved; }
      return { ok: true, json: async () => JSON.parse(JSON.stringify(config)) };
    }
    assert.equal(url, '/api/admin/runtime');
    return { ok: true, json: async () => ({ nodes: {} }) };
  });
  api.loginUser.value = 'admin'; api.loginPass.value = 'synthetic-password';
  await api.doLogin();
  assert.equal(api.authed.value, true);
  assert.equal(api.cfg.telegram.resources.cpu.enabled, false);
  assert.equal(api.cfg.telegram.tcp_block.enabled, false);
  assert.equal(api.cfg.telegram.tcp_block.duration_seconds, 180);
  assert.equal(api.cfg.telegram.tcp_block.max_notify_count, 3);
  assert.deepEqual([...api.nodeGroups.value], ['US优化', 'HK']);

  api.cfg.telegram.notify_offline = false;
  api.cfg.telegram.notify_recovery = false;
  api.cfg.telegram.resources.cpu = { enabled: true, threshold: 97, duration_seconds: 0 };
  api.cfg.telegram.tcp_block = { enabled: true, duration_seconds: 120, max_notify_count: 5, repeat_minutes: 3, node_ids: ['node2'], excluded_node_ids: [] };
  api.cfg.telegram.repeat_minutes = 0;
  api.toggleNodeNotify('demo');
  await api.saveConfig();
  assert.equal(saved.telegram.notify_offline, false);
  assert.equal(saved.telegram.notify_recovery, false);
  assert.equal(saved.telegram.resources.cpu.threshold, 97);
  assert.equal(api.cfg.telegram.resources.cpu.duration_seconds, 0);
  assert.equal(api.cfg.telegram.repeat_minutes, 0);
  assert.deepEqual([...api.cfg.telegram.excluded_node_ids], ['demo']);
  assert.equal(saved.telegram.tcp_block.enabled, true);
  assert.equal(saved.telegram.tcp_block.duration_seconds, 120);
  assert.equal(saved.telegram.tcp_block.max_notify_count, 5);
  assert.deepEqual([...saved.telegram.tcp_block.node_ids], ['node2']);
});

test('group manager reorders and renames groups across nodes and public tabs', async () => {
  let saved;
  let config = {
    site_name: 'Test',
    admin_user: 'admin',
    nodes: [
      { id: 'n1', name: 'N1', token: 'token-11111111', group: '落地' },
      { id: 'n2', name: 'N2', token: 'token-22222222', group: '主控' }
    ],
    group_order: ['落地', '主控'],
    ping_tasks: []
  };
  const api = loadUI('admin.html', async (url, options = {}) => {
    if (url === '/api/admin/config') {
      if (options.method === 'POST') { saved = JSON.parse(options.body); config = saved; }
      return { ok: true, json: async () => JSON.parse(JSON.stringify(config)) };
    }
    return { ok: true, json: async () => ({ nodes: {} }) };
  });
  api.loginUser.value = 'admin'; api.loginPass.value = 'synthetic-password';
  await api.doLogin();
  api.openGroupManager();
  assert.equal(api.groupManager.items.length, 2);
  api.moveGroupItem(1, 0);
  api.groupManager.items[1].name = '核心落地';
  api.commitGroupManager();
  await api.saveConfig();
  assert.deepEqual([...saved.group_order], ['主控', '核心落地']);
  assert.equal(saved.nodes[0].group, '核心落地');

  const pub = loadUI('index.html');
  pub.servers.value = saved.nodes.map(n => ({ ...n, status: { is_online: true } }));
  pub.groupOrder.value = saved.group_order;
  assert.deepEqual([...pub.groupTabs.value].map(g => g.name), ['全部', '主控', '核心落地']);
});

function trendUI(fetch) {
  const charts = [], elements = new Map();
  const api = loadUI('index.html', fetch, { globals: {
    requestAnimationFrame: callback => setTimeout(callback, 0), cancelAnimationFrame: clearTimeout,
    setTimeout: (callback, delay) => delay ? 0 : setTimeout(callback, 0),
    document: { body: { style: {} }, hidden: false, documentElement: { dataset: {} }, getElementById(id) { if (!elements.has(id)) elements.set(id, { id }); return elements.get(id); } },
    window: { echarts: { init(element) { const chart = { element, options: [], disposed: false, resize() {}, dispose() { this.disposed = true; }, setOption(option) { this.options.push(option); }, dispatchAction() {} }; charts.push(chart); return chart; } } }
  } });
  return { api, charts };
}

test('rapid trend switching ignores old results, caches ranges, and disposes on close', async () => {
  const pending = [];
  const { api, charts } = trendUI((url, options) => new Promise(resolve => pending.push({ url, signal: options.signal, resolve })));
  api.detailNode.value = { id: 'n' };
  const slow = api.loadTrend(1);
  const fast = api.loadTrend(4);
  assert.equal(pending.length, 2);
  assert.equal(pending[0].signal.aborted, true);
  const point = { ts: 1788580800, time: '2026-09-05 05:20:00', step_seconds: 60, cpu_usage: 4 };
  pending[1].resolve({ ok: true, json: async () => [point, { ...point, ts: point.ts + 60, time: '2026-09-05 05:21:00', cpu_usage: 5 }] });
  await fast;
  pending[0].resolve({ ok: true, json: async () => [{ ...point, cpu_usage: 99 }] });
  await slow;
  assert.equal(api.resourcePoints.value[0].cpu_usage, 4);
  assert.equal(charts.length, 6);
  await api.loadTrend(4);
  assert.equal(pending.length, 2, 'cached range refetched');
  assert.equal(charts.length, 6, 'canvas instances recreated');
  assert.equal(charts.every(c => c.options.length === 2), true);
  const closing = api.loadTrend(24);
  api.closeDetail();
  assert.equal(pending[2].signal.aborted, true);
  pending[2].resolve({ ok: true, json: async () => [point] });
  await closing;
  assert.equal(api.detailNode.value, null);
  assert.equal(charts.every(c => c.disposed), true);
  assert.equal(charts.length, 6, 'closed modal recreated charts');
});

test('Ping trend retains zero ms, loss summaries and visible line gaps', async () => {
  const { api, charts } = trendUI(async () => ({ ok: true, json: async () => [
    { ts: 1788580800, step_seconds: 60, target: 'TCP', delay: 0, loss: 25, samples: 1 },
    { ts: 1788580920, step_seconds: 60, target: 'TCP', delay: 10, loss: 0, samples: 1 }
  ] }));
  api.detailNode.value = { id: 'n' }; api.trendMode.value = 'ping';
  await api.loadTrend(.25);
  const option = charts[0].options[0];
  assert.deepEqual([...option.series[0].data], [0, null, 10], 'smoothing filled an outage or lost zero latency');
  assert.equal(api.pingLegend.value.TCP.loss, 12.5);
  assert.match(api.pingLegend.value.TCP.color, /^#/);
  assert.equal('markPoint' in option.series[0], false, 'latency chart kept the intrusive outage markers');
  assert.equal(option.yAxis.name, '延迟 (ms)');
});

test('empty or singleton short trends are retried and never drawn as isolated dots', async () => {
  let requests = 0;
  const { api, charts } = trendUI(async () => ({ ok: true, json: async () => { requests++; return requests === 1 ? [] : [{ ts: 1788580800, step_seconds: 60, cpu_usage: 7 }]; } }));
  api.detailNode.value = { id: 'n' };
  await api.loadTrend(.25);
  assert.equal(api.resourcePoints.value.length, 0);
  await api.loadTrend(.25);
  assert.equal(requests, 2);
  assert.equal(api.resourcePoints.value[0].cpu_usage, 7);
  assert.match(api.trendNote.value, /首个分钟点/);
  assert.equal(charts.every(chart => chart.options.at(-1).series.every(series => series.showSymbol === false)), true);
  await api.loadTrend(.25);
  assert.equal(requests, 3, 'singleton was cached and delayed the next continuous line');
});

test('admin batch calibration uses saved billing revisions and preserves zero', async () => {
  let payload;
  const config = { site_name: 'Test', admin_user: 'admin', nodes: [{ id: 'n', name: 'N', token: 'test-token' }], ping_tasks: [] };
  const api = loadUI('admin.html', async (url, options = {}) => {
    if (url === '/api/admin/config') return { ok: true, json: async () => config };
    if (url === '/api/admin/runtime') return { ok: true, json: async () => ({ nodes: {} }) };
    assert.equal(url, '/api/admin/traffic');
    if (options.method === 'POST') { payload = JSON.parse(options.body); return { ok: true, json: async () => ({ updated: 1 }) }; }
    return { ok: true, json: async () => ({ nodes: { n: { used: 10737418240, cycle_key: '2026-09-01', revision: 4 } } }) };
  });
  api.loginUser.value = 'admin'; api.loginPass.value = 'test-password'; await api.doLogin();
  await api.openTraffic(api.cfg.nodes);
  assert.equal(api.trafficEditor.amount, '10', 'trailing zero in whole GB amount removed');
  api.trafficEditor.mode = 'zero';
  await api.saveTraffic();
  assert.equal(payload.adjustments[0].used_gb, '0');
  assert.equal(payload.adjustments[0].revision, 4);
  assert.equal(payload.adjustments[0].expected_cycle, '2026-09-01');
  assert.equal(api.trafficEditor.open, false);
});

test('Ping display uses 60-minute averages and 150ms color thresholds', () => {
  const api = loadUI('index.html');
  const p = { history_60: [null, -1, 0, 15], history_loss_60: [null, 100, 0, 50], history_start: 1788580800, sample_minutes: 3, success_minutes: 2, avg_delay_1h: 82.5, has_current: true, current_delay: 260 };
  assert.equal(api.barClass(null, p, 0), 'missing');
  assert.equal(api.barClass(-1, p, 1), 'r');
  assert.equal(api.barClass(0, p, 2), 'g');
  assert.equal(api.barClass(15, p, 3), 'g', 'legacy partial-loss data changed a low-latency minute to yellow');
  assert.equal(api.barClass(149, { history_loss_60: [0] }, 0), 'g');
  assert.equal(api.barClass(150, { history_loss_60: [0] }, 0), 'y');
  assert.equal(api.barClass(20, { history_loss_60: [100] }, 0), 'r');
  assert.equal(api.pingValue(p), '83 ms', 'right-hand value reverted to a live sample');
  assert.equal(api.pingTone({ sample_minutes: 4, success_minutes: 0 }), 'r');
  assert.match(api.barTitle(null, p, 0), /未收到探测上报/);
  assert.match(api.barTitle(20, p, 2), /一分钟探测/);
  assert.match(api.pingSummary(p), /近 60 分钟/);
  assert.equal(api.normalizedBars(p).length, 60);
  assert.equal(api.barStyle(p).backgroundSize, 'calc(100% / 60) 100%,100% 100%');
  assert.equal(api.lossText({ sample_minutes: 0 }), '--');
  assert.equal(api.shortName('广东电信'), '广东电信');
  assert.equal(api.shortName('上海移动'), '上海移动');
});

test('wide cards use five columns and Ping loss labels align in three columns', () => {
  const html = fs.readFileSync(path.join(root, 'server/index.html'), 'utf8');
  assert.match(html, /\.grid\{display:grid;grid-template-columns:repeat\(5,minmax\(0,1fr\)\)/);
  assert.match(html, /@media\(max-width:1680px\)\{\.grid\{grid-template-columns:repeat\(4,minmax\(0,1fr\)\)/);
  assert.match(html, /\.loss\{display:grid;grid-template-columns:repeat\(3,minmax\(0,1fr\)\)/);
});

test('admin renewal settings round-trip and batch apply', async () => {
  let saved;
  let config = { site_name: 'Test', admin_user: 'admin', nodes: [{ id: 'n', name: 'N', token: 'test-token', expire_date: '2030/01/01|100|7', renewal_cycle: 'monthly', auto_renew: true }], ping_tasks: [] };
  const api = loadUI('admin.html', async (url, options = {}) => {
    if (url === '/api/admin/config') {
      if (options.method === 'POST') { saved = JSON.parse(options.body); config = saved; }
      return { ok: true, json: async () => JSON.parse(JSON.stringify(config)) };
    }
    assert.equal(url, '/api/admin/runtime');
    return { ok: true, json: async () => ({ nodes: {} }) };
  });
  api.loginUser.value = 'admin'; api.loginPass.value = 'test-password';
  await api.doLogin();
  assert.equal(api.cfg.nodes[0]._ed, '2030-01-01');
  assert.equal(api.cfg.nodes[0].renewal_cycle, 'monthly');
  assert.equal(api.cfg.nodes[0].auto_renew, true);
  api.selectedIds.value = ['n'];
  api.openRenewal();
  api.renewEditor.cycle = 'quarterly'; api.renewEditor.autoRenew = false;
  api.applyBulkRenewal();
  await api.saveConfig();
  assert.equal(saved.nodes[0].expire_date, '2030/01/01|100|7');
  assert.equal(saved.nodes[0].renewal_cycle, 'quarterly');
  assert.equal(saved.nodes[0].auto_renew, false);
});

test('public cards do not expose internal node IDs', () => {
  const html = fs.readFileSync(path.join(root, 'server/index.html'), 'utf8');
  assert.doesNotMatch(html, /class="node-id/);
});

test('public polling keeps configured start-to-start cadence', () => {
  const api = loadUI('index.html');
  assert.equal(api.pollDelay(3, 1000, 1800), 2200);
  assert.equal(api.pollDelay(3, 1000, 4500), 250, 'slow request scheduled another full interval');
});

test('agent deployment command bootstraps Alpine and uses POSIX sh', () => {
  const api = loadUI('admin.html');
  const command = api.deployCmd({ token: "token-with-'quote" });
  assert.match(command, /command -v apk/);
  assert.match(command, /sh "\$f" -s/);
  assert.doesNotMatch(command, /\| bash/);
  assert.match(command, /token-with-/);
  assert.equal(cp.spawnSync('sh', ['-n', '-c', command]).status, 0, command);
});

test('80-node Vue rendering keeps clock, theme and detail updates out of card subtrees', async t => {
  const vue = require('vue');
  const api = loadUI('index.html', undefined, { vue: { ref: vue.ref, shallowRef: vue.shallowRef, computed: vue.computed } });
  const html = fs.readFileSync(path.join(root, 'server/index.html'), 'utf8');
  const { code } = compile(html.match(/<body[^>]*>([\s\S]*?)<script>/)[1], { prefixIdentifiers: true });
  const render = new Function('Vue', code)({ ...vue, vModelText: {}, vModelSelect: {} });
  const makeNode = (type, text = '') => ({ type, text, parent: null, children: [], props: {}, style: {} });
  let created = 0;
  const renderer = vue.createRenderer({
    createElement(type) { created++; return makeNode(type); },
    createText: text => makeNode('#text', text), createComment: text => makeNode('#comment', text),
    setText(node, text) { node.text = text; }, setElementText(node, text) { node.text = text; node.children = []; },
    parentNode: node => node.parent,
    nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1] || null,
    patchProp(node, key, previous, next) { node.props[key] = next; },
    insert(node, parent, anchor = null) { if (node.parent) node.parent.children.splice(node.parent.children.indexOf(node), 1); const index = anchor ? parent.children.indexOf(anchor) : parent.children.length; parent.children.splice(index, 0, node); node.parent = parent; },
    remove(node) { if (node.parent) node.parent.children.splice(node.parent.children.indexOf(node), 1); node.parent = null; }
  });
  api.servers.value = Array.from({ length: 80 }, (_, i) => ({ id: 'n'+i, name: 'Node '+i, expire_date: '2030/01/01|1000|1', traffic_limit_gb: 1000, status: { is_online: true, cpu_cores: 2, mem_total: 1073741824, disk_total: 10737418240, card_ping_statuses: Array.from({ length: 3 }, (_, j) => ({ target_name: 'TCP '+j, history_60: Array(60).fill(16), history_loss_60: Array(60).fill(0), history_start: 1788580800, sample_minutes: 60, has_current: true, current_delay: 16, current_at: 1788584400 })) } }));
  api.pageSize.value = 80;
  let stripsRendered = 0, titlesFormatted = 0;
  const originalStyle = api.barStyle, originalTitle = api.barTitle;
  api.barStyle = p => { stripsRendered++; return originalStyle(p); };
  api.barTitle = (...args) => { titlesFormatted++; return originalTitle(...args); };
  const container = makeNode('root');
  const app = renderer.createApp({ setup: () => api, render });
  const begin = performance.now(); app.mount(container); const initialMs = performance.now() - begin;
  const initialElements = created;
  assert.equal(stripsRendered, 240);
  assert.equal(titlesFormatted, 0, 'minute tooltip formatted during render');
  stripsRendered = 0;
  const updateStart = performance.now();
  for (let i = 0; i < 5; i++) { api.now.value = '12:00:0'+i; await vue.nextTick(); }
  const clockMs = (performance.now() - updateStart) / 5;
  api.theme.value = 'light'; await vue.nextTick();
  api.detailNode.value = api.servers.value[0]; await vue.nextTick();
  api.chartHours.value = 4; api.trendMode.value = 'ping'; await vue.nextTick();
  assert.equal(stripsRendered, 0, 'unrelated interaction rerendered the 80 cards');
  api.detailNode.value = null; api.pageSize.value = 20; await vue.nextTick();
  api.pageSize.value = 80; await vue.nextTick();
  assert.equal(stripsRendered, 180, 'changing page size rerendered retained cards');
  const all = []; const visit = node => { all.push(node); node.children.forEach(visit); }; visit(container);
  assert.equal(all.filter(n => n.props.class === 'bars').length, 240);
  assert.equal(all.filter(n => n.props.class === 'bar').length, 0);
  t.diagnostic(`80 nodes / 240 strips / ${initialElements} host elements; initial Vue render ${initialMs.toFixed(1)} ms; clock update ${clockMs.toFixed(2)} ms (in-memory host, not browser paint)`);
  app.unmount();
});

test('attention excludes TCP blocked nodes and expiring filter matches <=7 days', () => {
  const api = loadUI('index.html');
  const soon = new Date(Date.now() + 3 * 86400000);
  const far = new Date(Date.now() + 90 * 86400000);
  const fmt = d => `${d.getFullYear()}/${String(d.getMonth() + 1).padStart(2, '0')}/${String(d.getDate()).padStart(2, '0')}`;
  api.servers.value = [
    { id: 'n-blocked', name: 'NAT Blocked', expire_date: fmt(far), tcp_blocked: true, status: { is_online: true, cpu_usage: 10, mem_used: 10, mem_total: 100, disk_used: 10, disk_total: 100 } },
    { id: 'n-expiring', name: 'Expiring Soon', expire_date: fmt(soon), tcp_blocked: false, status: { is_online: true, cpu_usage: 10, mem_used: 10, mem_total: 100, disk_used: 10, disk_total: 100 } },
    { id: 'n-offline', name: 'Offline Node', expire_date: fmt(far), tcp_blocked: false, status: { is_online: false } },
    { id: 'n-ok', name: 'Healthy Node', expire_date: fmt(far), tcp_blocked: false, status: { is_online: true, cpu_usage: 15, mem_used: 20, mem_total: 100, disk_used: 20, disk_total: 100 } }
  ];
  assert.equal(api.isTCPBlocked(api.servers.value[0]), true);
  assert.equal(api.attention(api.servers.value[0]), false, 'TCP blocked node must not appear in attention');
  assert.equal(api.attention(api.servers.value[1]), true);
  assert.equal(api.attention(api.servers.value[2]), true);
  assert.equal(api.attentionCnt.value, 2);
  assert.equal(api.expiringCnt.value, 1);
  assert.equal(api.tcpBlockedCnt.value, 1);

  api.statusFilter.value = 'expiring';
  assert.deepEqual(api.filteredServers.value.map(n => n.id), ['n-expiring']);
  api.statusFilter.value = 'tcp_blocked';
  assert.deepEqual(api.filteredServers.value.map(n => n.id), ['n-blocked']);
  api.statusFilter.value = 'attention';
  assert.deepEqual(api.filteredServers.value.map(n => n.id), ['n-expiring', 'n-offline']);
});

test('admin ping v4/v6 switches, interval selection, and return route config round-trip', async () => {
  let saved;
  let config = {
    site_name: 'Test', admin_user: 'admin',
    nodes: [{ id: 'us1', name: 'US GIA', token: 'tok-12345678', group: 'US优化' }],
    ping_tasks: [{ name: '广东电信', host: 'gd-ct-v4.ip.zstaticcdn.com:80', ip_version: 'v4', enabled: true }],
    ping: { enable_v4: true, enable_v6: true, interval_seconds: 60 },
    return_route: { enabled: false, interval_minutes: 30, notify_change: false, confirm_count: 2, targets: [] },
    telegram: { enabled: false }
  };
  const api = loadUI('admin.html', async (url, options = {}) => {
    if (url === '/api/admin/config') {
      if (options.method === 'POST') { saved = JSON.parse(options.body); config = saved; }
      return { ok: true, json: async () => JSON.parse(JSON.stringify(config)) };
    }
    return { ok: true, json: async () => ({ nodes: {} }) };
  });
  api.loginUser.value = 'admin'; api.loginPass.value = 'pass';
  await api.doLogin();
  api.cfg.ping.enable_v4 = true;
  api.cfg.ping.enable_v6 = false;
  api.cfg.ping.interval_seconds = 10;
  api.addPresetPing('v6');
  api.cfg.return_route.enabled = true;
  api.cfg.return_route.notify_change = true;
  api.cfg.return_route.interval_minutes = 10;
  api.cfg.return_route.confirm_count = 3;
  await api.saveConfig();

  assert.equal(saved.ping.enable_v4, true);
  assert.equal(saved.ping.enable_v6, false);
  assert.equal(saved.ping.interval_seconds, 10);
  assert.equal(saved.ping_tasks.filter(t => t.ip_version === 'v6').length, 3);
  assert.equal(saved.return_route.enabled, true);
  assert.equal(saved.return_route.notify_change, true);
  assert.equal(saved.return_route.interval_minutes, 10);
  assert.equal(saved.return_route.confirm_count, 3);
  assert.equal(api.notificationKind('return_route_change'), '三网回程线路变动');
});

test('sub-minute Ping intervals (5/10/30/60s) align card labels, bar tooltips, summaries, and realtime trend axis', async () => {
  const { api, charts } = trendUI(async () => ({ ok: true, json: async () => [
    { ts: 1788580800, step_seconds: 10, target: '广东联通', delay: 165, loss: 0, samples: 1 },
    { ts: 1788580800, step_seconds: 10, target: '深圳电信', delay: 140, loss: 0, samples: 1 },
    { ts: 1788580810, step_seconds: 10, target: '广东联通', delay: 170, loss: 0, samples: 1 },
    { ts: 1788580810, step_seconds: 10, target: '深圳电信', delay: 145, loss: 0, samples: 1 }
  ] }));
  api.pingConfig.value = { enable_v4: true, enable_v6: true, interval_seconds: 10 };
  const node = {
    id: 'n1',
    name: 'US GIA',
    status: {
      is_online: true,
      card_ping_statuses: [
        { target_name: '深圳电信', ip_version: 'v4', interval_seconds: 10, history_60: Array(60).fill(142), history_loss_60: Array(60).fill(0), history_start: 1788580210, sample_minutes: 60, success_minutes: 60, avg_delay_1h: 142, loss_rate_1h: 0, has_current: true, current_delay: 145, current_at: 1788580810 },
        { target_name: '广东联通', ip_version: 'v4', interval_seconds: 10, history_60: Array(60).fill(168), history_loss_60: Array(60).fill(0), history_start: 1788580210, sample_minutes: 60, success_minutes: 60, avg_delay_1h: 168, loss_rate_1h: 0, has_current: true, current_delay: 170, current_at: 1788580810 }
      ]
    }
  };
  assert.equal(api.cardPingBadge(node), 'TCP · 10s / 近60分');
  assert.match(api.cardPingTooltip(node), /每 10 秒/);
  assert.match(api.cardPingTooltip(node), /窗口近 60 分钟/);
  const p = node.status.card_ping_statuses[0];
  assert.match(api.barTitle(145, p, 59), /分钟均值（每 10s）145\.0 ms/);
  assert.match(api.barTitle(null, p, 0), /此分钟未收到探测上报/);
  assert.match(api.pingSummary(p), /近 60 分钟（每 10 秒探测）/);
  assert.match(api.pingSummary(p), /最近探测/);

  api.detailNode.value = node;
  api.trendMode.value = 'ping';
  await api.loadTrend(0.25);
  const option = charts[0].options[0];
  // Series order must match card_ping_statuses order (深圳电信 before 广东联通), not SQL alpha order.
  assert.deepEqual([...option.series.map(s => s.name)], ['深圳电信', '广东联通']);
  // Realtime 10s x-axis labels must include seconds (HH:MM:SS).
  assert.match(option.xAxis.data[0], /\d{2}:\d{2}:\d{2}$/);
  assert.match(api.trendNote.value, /每 10 秒实时探测/);
});
test('mobile layout uses group dropdown menu and prevents horizontal overflow', () => {
  const html = fs.readFileSync(path.join(root, 'server/index.html'), 'utf8');
  assert.match(html, /html\{[^}]*overflow-x:clip/);
  assert.match(html, /body\{[^}]*overflow-x:clip/);
  assert.match(html, /\.group-select-mobile\{display:none\}/);
  assert.match(html, /@media\(max-width:720px\)\{[\s\S]*\.group-select-mobile\{display:block;grid-column:1\/-1\}/);
  assert.match(html, /@media\(max-width:720px\)\{[\s\S]*\.groups\{display:none\}/);
  assert.match(html, /<select class="select group-select-mobile" :value="activeGroup" @change="selectGroup\(\$event\.target\.value\)"/);
  assert.match(html, /cdn\.jsdelivr\.net\/npm\/vue@3\.5\.13\/dist\/vue\.global\.prod\.js/);
  assert.match(html, /unpkg\.com\/echarts@5\.6\.0\/dist\/echarts\.min\.js/);
  assert.match(html, /visibilitychange/);

  const adminHtml = fs.readFileSync(path.join(root, 'server/admin.html'), 'utf8');
  assert.match(adminHtml, /overflow-x:clip/);
  assert.match(adminHtml, /safe-area-inset-bottom/);
  assert.match(adminHtml, /cdn\.jsdelivr\.net\/npm\/vue@3\.5\.13\/dist\/vue\.global\.prod\.js/);
  assert.match(adminHtml, /unpkg\.com\/sortablejs@1\.15\.6\/Sortable\.min\.js/);
});
