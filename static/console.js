'use strict';

const $ = id => document.getElementById(id);
const S = {
  csrf: '',
  user: null,
  subs: [],
  currentId: null,
  current: null,
  view: 'subscriptions',
  jobId: null,
  jobTimer: null,
  forcedPassword: false,
  selected: new Set(),
  users: [],
};

class ApiError extends Error {
  constructor(message, status, data) {
    super(message);
    this.status = status;
    this.data = data || {};
  }
}

function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [key, value] of Object.entries(attrs)) {
    if (key === 'class') node.className = value;
    else if (key === 'text') node.textContent = value;
    else if (key === 'dataset') for (const [name, val] of Object.entries(value)) node.dataset[name] = val;
    else if (key === 'hidden') node.hidden = Boolean(value);
    else if (key === 'disabled') node.disabled = Boolean(value);
    else if (key.startsWith('on')) node.addEventListener(key.slice(2), value);
    else if (value !== undefined && value !== null) node.setAttribute(key, value);
  }
  for (const child of children.flat()) {
    if (child === null || child === undefined || child === false) continue;
    node.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return node;
}

function toast(message, kind = '') {
  const item = el('div', {class: 'toast ' + kind, text: message});
  $('toast-stack').append(item);
  setTimeout(() => item.remove(), kind === 'error' ? 7000 : 4200);
}

function showNotice(message, isError = false) {
  const box = $('notice');
  box.textContent = message || '';
  box.classList.toggle('error', isError);
  box.hidden = !message;
}

function formatTime(value) {
  if (!value) return '—';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return '—';
  return date.toLocaleString('zh-CN', {month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit'});
}

async function api(path, options = {}) {
  const method = options.method || 'GET';
  const headers = {};
  if (options.body !== undefined) headers['Content-Type'] = 'application/json';
  if (method !== 'GET') headers['X-CSRF-Token'] = S.csrf;
  const response = await fetch(path, {
    method,
    credentials: 'same-origin',
    headers,
    body: options.body === undefined ? undefined : JSON.stringify(options.body),
  });
  let data = {};
  try { data = await response.json(); } catch { /* empty response */ }
  if (response.status === 401) {
    location.replace('/login.html');
    throw new ApiError('请先登录', 401, data);
  }
  if (!response.ok) {
    if (data.code === 'password_change_required') openPasswordDialog(true);
    throw new ApiError(data.error || ('请求失败（' + response.status + '）'), response.status, data);
  }
  return data;
}

async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
    toast('已复制到剪贴板');
  } catch {
    const input = el('input', {value: text});
    document.body.append(input);
    input.select();
    try { document.execCommand('copy'); toast('已复制到剪贴板'); }
    catch { toast('复制失败，请手动选择文本', 'error'); }
    input.remove();
  }
}

function closeDialog(id) {
  const dialog = $(id);
  if (dialog?.open) dialog.close();
}

document.addEventListener('click', event => {
  const closer = event.target.closest('[data-close]');
  if (closer) closeDialog(closer.dataset.close);
});

// ---- session & navigation ----

function applyUser() {
  $('user-label').textContent = S.user.username;
  $('user-role').textContent = S.user.role === 'admin' ? '管理员' : '用户';
  $('nav-users').hidden = S.user.role !== 'admin';
  $('nav-settings').hidden = S.user.role !== 'admin';
}

function setMihomo(ready) {
  $('mihomo-light').classList.toggle('ready', Boolean(ready));
  $('mihomo-label').textContent = ready ? '代理级检测已启用' : '仅 TCP / TLS 探测';
  const status = $('mihomo-status');
  const hint = $('mihomo-hint');
  if (status) status.textContent = ready ? '已发现 mihomo 内核' : '未发现 mihomo 内核';
  if (hint) hint.textContent = ready
    ? '检测会启动本地 mihomo 实例，通过每个节点实际访问测试地址，并可按设置下载测速。'
    : '当前只能测量 TCP 连接与 TLS 握手。将 mihomo / clash-meta 加入 PATH，或启动时使用 -mihomo /path/to/mihomo，即可启用代理级有效性与下载测速。UDP 节点在未配置内核时无法判定。';
}

function switchView(view) {
  S.view = view;
  for (const button of document.querySelectorAll('.console-nav button[data-view]')) {
    button.classList.toggle('active', button.dataset.view === view);
  }
  $('subscription-view').hidden = view !== 'subscriptions';
  $('users-view').hidden = view !== 'users';
  $('settings-view').hidden = view !== 'settings';
  if (view === 'users') loadUsers().catch(error => toast(error.message, 'error'));
  if (view === 'settings') loadSettings().catch(error => toast(error.message, 'error'));
}

document.querySelectorAll('.console-nav button[data-view]').forEach(button => {
  button.addEventListener('click', () => switchView(button.dataset.view));
});

// ---- subscription list & detail ----

function renderSubList() {
  const container = $('sub-list');
  container.replaceChildren();
  if (!S.subs.length) {
    container.append(el('p', {class: 'sidebar-empty', text: '暂无订阅，点击右上角 + 创建。'}));
    return;
  }
  for (const sub of S.subs) {
    const dot = el('span', {class: 'sub-dot' + (sub.enabled ? '' : ' off')});
    const title = el('span', {class: 'sub-title'}, dot, el('span', {text: sub.name}));
    const meta = el('span', {class: 'sub-meta', text: sub.nodeCount + ' 个节点 · ' + (sub.enabled ? '启用中' : '已停用')});
    const button = el('button', {type: 'button', class: 'sub-item' + (S.currentId === sub.id ? ' active' : '')}, title, meta);
    button.addEventListener('click', () => selectSub(sub.id));
    container.append(button);
  }
}

async function loadSubs() {
  const data = await api('/api/subscriptions');
  S.subs = data.subscriptions || [];
  if (!S.subs.some(sub => sub.id === S.currentId)) S.currentId = S.subs[0]?.id ?? null;
  renderSubList();
  if (S.currentId) await selectSub(S.currentId);
  else showNoSubscription();
}

function showNoSubscription() {
  S.current = null;
  $('no-sub').hidden = false;
  $('sub-detail').hidden = true;
}

async function selectSub(id) {
  S.currentId = id;
  renderSubList();
  try {
    const data = await api('/api/subscriptions/' + id);
    S.current = data.subscription;
    renderDetail();
  } catch (error) {
    toast(error.message, 'error');
    await loadSubs();
  }
}

function statusOf(node) {
  const map = {
    proxy_ok: ['可用', 'proxy_ok'],
    ok: ['TCP 可达', 'ok'],
    timeout: ['超时', 'timeout'],
    error: ['连接失败', 'error'],
    tls_error: ['TLS 失败', 'tls_error'],
    proxy_error: ['代理失败', 'proxy_error'],
    udp_untested: ['需内核', 'udp_untested'],
    unchecked: ['未检测', 'unchecked'],
  };
  return map[node.check?.status] || ['未检测', 'unchecked'];
}

function renderDetail() {
  const sub = S.current;
  if (!sub) return showNoSubscription();
  $('no-sub').hidden = true;
  $('sub-detail').hidden = false;
  $('sub-name').textContent = sub.name;
  $('sub-meta').textContent = '共 ' + sub.nodeCount + ' 个节点 · ' + (sub.enabled ? '启用中' : '已停用') + ' · 更新于 ' + formatTime(sub.updatedAt);
  $('url-clash').value = sub.urls?.clash || '';
  $('url-v2ray').value = sub.urls?.v2ray || '';
  $('stat-nodes').textContent = String(sub.nodeCount);
  $('stat-available').textContent = String(sub.availableCount);
  $('stat-latency').textContent = sub.averageLatency ? sub.averageLatency + ' ms' : '—';
  let latest = null;
  for (const node of sub.nodes) {
    if (node.check?.checkedAt && (!latest || node.check.checkedAt > latest)) latest = node.check.checkedAt;
  }
  $('stat-checked').textContent = latest ? formatTime(latest) : '—';
  $('toggle-button').textContent = sub.enabled ? '停用' : '启用';
  $('node-count-label').textContent = sub.nodeCount + ' 个节点';
  renderNodes();
}

function renderNodes() {
  const rows = $('node-rows');
  rows.replaceChildren();
  const nodes = S.current?.nodes || [];
  S.selected.clear();
  for (const node of nodes) {
    const checkbox = el('input', {type: 'checkbox', 'aria-label': '选择节点 ' + node.name});
    checkbox.dataset.id = String(node.id);
    checkbox.addEventListener('change', () => {
      if (checkbox.checked) S.selected.add(node.id); else S.selected.delete(node.id);
      updateSelection();
    });
    const status = statusOf(node);
    const latency = node.check?.proxyMs || node.check?.tcpMs || 0;
    const speed = node.check?.speedMbps ? node.check.speedMbps.toFixed(2) + ' Mbps' : '—';
    const actions = el('div', {class: 'row-actions'});
    const checkButton = el('button', {type: 'button', text: '检测', dataset: {action: 'check', id: node.id}});
    const renameButton = el('button', {type: 'button', text: '改名', dataset: {action: 'rename', id: node.id}});
    const deleteButton = el('button', {type: 'button', class: 'remove', text: '删除', dataset: {action: 'delete', id: node.id}});
    actions.append(checkButton, renameButton, deleteButton);
    const row = el('tr', {},
      el('td', {}, checkbox),
      el('td', {}, el('span', {class: 'node-name', text: node.name}), el('span', {class: 'node-server', text: (node.server.includes(':') ? '[' + node.server + ']' : node.server) + ':' + node.port})),
      el('td', {}, el('span', {class: 'badge' + (node.transport.includes('udp') ? ' udp' : ''), text: node.protocol.toUpperCase()}),
        el('span', {class: 'node-server', text: node.transport.toUpperCase()})),
      el('td', {}, el('span', {class: 'status-pill ' + status[1], text: status[0]})),
      el('td', {}, el('span', {class: 'latency', text: latency ? latency + ' ms' : '—'}, latency ? el('small', {text: node.check?.proxyMs ? '代理' : 'TCP'}) : null)),
      el('td', {}, el('span', {class: 'speed', text: speed})),
      el('td', {}, el('span', {class: 'check-time', text: formatTime(node.check?.checkedAt)})),
      el('td', {}, actions),
    );
    rows.append(row);
  }
  $('node-empty').hidden = nodes.length > 0;
  $('delete-selected').disabled = true;
  $('selected-count').textContent = '未选择';
  $('select-all').checked = false;
  $('select-all').disabled = nodes.length === 0;
}

function updateSelection() {
  const boxes = [...document.querySelectorAll('#node-rows input[type=checkbox]')];
  for (const box of boxes) {
    if (box.checked) S.selected.add(Number(box.dataset.id)); else S.selected.delete(Number(box.dataset.id));
  }
  $('selected-count').textContent = S.selected.size ? '已选择 ' + S.selected.size + ' 个' : '未选择';
  $('delete-selected').disabled = S.selected.size === 0;
  $('select-all').checked = boxes.length > 0 && boxes.every(box => box.checked);
}

$('select-all').addEventListener('change', () => {
  const checked = $('select-all').checked;
  for (const box of document.querySelectorAll('#node-rows input[type=checkbox]')) box.checked = checked;
  updateSelection();
});

// ---- node actions ----

async function startJob(path) {
  try {
    const data = await api(path, {method: 'POST'});
    pollJob(data.job);
  } catch (error) {
    if (error.data?.job) pollJob(error.data.job);
    else toast(error.message, 'error');
  }
}

async function pollJob(job) {
  if (S.jobTimer) clearTimeout(S.jobTimer);
  S.jobId = job.id;
  $('job-banner').hidden = false;
  $('job-fill').style.width = '0%';
  updateJobBanner(job);
  const tick = async () => {
    if (!S.jobId) return;
    try {
      const data = await api('/api/jobs/' + S.jobId);
      updateJobBanner(data.job);
      if (!data.job.running) {
        const finishedId = S.jobId;
        S.jobId = null;
        $('job-banner').hidden = true;
        if (finishedId) {
          const message = data.job.error || ('检测完成：' + data.job.done + ' / ' + data.job.total);
          toast(message, data.job.error ? 'warn' : '');
          await refreshCurrent();
        }
        return;
      }
    } catch (error) {
      S.jobId = null;
      $('job-banner').hidden = true;
      toast(error.message, 'error');
      return;
    }
    S.jobTimer = setTimeout(tick, 900);
  };
  S.jobTimer = setTimeout(tick, 500);
}

function updateJobBanner(job) {
  $('job-text').textContent = job.done + ' / ' + job.total;
  const percent = job.total ? Math.round(job.done / job.total * 100) : 0;
  $('job-fill').style.width = percent + '%';
}

$('job-cancel').addEventListener('click', async () => {
  if (!S.jobId) return;
  try { await api('/api/jobs/' + S.jobId + '/cancel', {method: 'POST'}); toast('正在取消检测…', 'warn'); }
  catch (error) { toast(error.message, 'error'); }
});

async function refreshCurrent() {
  await loadSubs();
}

$('node-rows').addEventListener('click', async event => {
  const button = event.target.closest('button[data-action]');
  if (!button || !S.current) return;
  const nodeID = Number(button.dataset.id);
  const node = S.current.nodes.find(item => item.id === nodeID);
  if (!node) return;
  if (button.dataset.action === 'check') {
    await startJob('/api/subscriptions/' + S.current.id + '/nodes/' + nodeID + '/check');
  } else if (button.dataset.action === 'rename') {
    S.renameNode = node;
    $('rename-input').value = node.name;
    $('rename-error').textContent = '';
    $('dialog-rename').showModal();
    $('rename-input').focus();
  } else if (button.dataset.action === 'delete') {
    if (!confirm('确定删除节点“' + node.name + '”吗？代理组和规则引用会同步清理。')) return;
    try {
      await api('/api/subscriptions/' + S.current.id + '/nodes/' + nodeID, {method: 'DELETE'});
      toast('节点已删除');
      await refreshCurrent();
    } catch (error) { toast(error.message, 'error'); }
  }
});

$('delete-selected').addEventListener('click', async () => {
  if (!S.current || !S.selected.size) return;
  if (!confirm('确定删除选中的 ' + S.selected.size + ' 个节点吗？')) return;
  const ids = [...S.selected];
  try {
    for (const id of ids) {
      await api('/api/subscriptions/' + S.current.id + '/nodes/' + id, {method: 'DELETE'});
    }
    toast('已删除 ' + ids.length + ' 个节点');
    await refreshCurrent();
  } catch (error) { toast(error.message, 'error'); }
});

$('check-all-button').addEventListener('click', () => {
  if (S.current) startJob('/api/subscriptions/' + S.current.id + '/check');
});

// ---- subscription actions ----

$('new-sub').addEventListener('click', openCreateSub);
$('empty-new-sub').addEventListener('click', openCreateSub);

function openCreateSub() {
  $('form-create-sub').reset();
  $('create-sub-error').textContent = '';
  $('dialog-create-sub').showModal();
  $('sub-name-input').focus();
}

$('form-create-sub').addEventListener('submit', async event => {
  event.preventDefault();
  $('create-sub-error').textContent = '';
  const submit = $('create-sub-submit');
  submit.disabled = true;
  try {
    const payload = {name: $('sub-name-input').value.trim()};
    const template = $('sub-template').value.trim();
    if (template) payload.template = template;
    const data = await api('/api/subscriptions', {method: 'POST', body: payload});
    closeDialog('dialog-create-sub');
    toast('订阅已创建');
    S.currentId = data.subscription.id;
    await loadSubs();
  } catch (error) {
    $('create-sub-error').textContent = error.message;
  } finally { submit.disabled = false; }
});

$('toggle-button').addEventListener('click', async () => {
  if (!S.current) return;
  const enabled = !S.current.enabled;
  if (!enabled && !confirm('停用后订阅地址会返回 404，节点数据仍会保留。继续吗？')) return;
  try {
    const data = await api('/api/subscriptions/' + S.current.id, {method: 'PATCH', body: {enabled}});
    S.current = data.subscription;
    toast(enabled ? '订阅已启用' : '订阅已停用', enabled ? '' : 'warn');
    await loadSubs();
  } catch (error) { toast(error.message, 'error'); }
});

$('delete-sub-button').addEventListener('click', async () => {
  if (!S.current) return;
  if (!confirm('确定删除订阅“' + S.current.name + '”吗？其中的节点和覆盖地址都会失效，且无法撤销。')) return;
  try {
    await api('/api/subscriptions/' + S.current.id, {method: 'DELETE'});
    toast('订阅已删除');
    S.currentId = null;
    S.current = null;
    await loadSubs();
  } catch (error) { toast(error.message, 'error'); }
});

$('token-button').addEventListener('click', async () => {
  if (!S.current) return;
  if (!confirm('重置后旧订阅地址立即失效，需要把新地址重新添加到客户端。继续吗？')) return;
  try {
    const data = await api('/api/subscriptions/' + S.current.id + '/token', {method: 'POST'});
    S.current = data.subscription;
    renderDetail();
    renderSubList();
    toast('订阅地址已重置');
  } catch (error) { toast(error.message, 'error'); }
});

$('copy-clash').addEventListener('click', () => copyText($('url-clash').value));
$('copy-v2ray').addEventListener('click', () => copyText($('url-v2ray').value));

$('yaml-button').addEventListener('click', async () => {
  if (!S.current) return;
  try {
    const data = await api('/api/subscriptions/' + S.current.id + '/yaml');
    $('yaml-text').value = data.yaml;
    $('dialog-yaml').showModal();
  } catch (error) { toast(error.message, 'error'); }
});
$('yaml-copy').addEventListener('click', () => copyText($('yaml-text').value));

// ---- import nodes ----

$('import-button').addEventListener('click', () => {
  $('form-import').reset();
  $('import-error').textContent = '';
  $('import-result').textContent = '';
  $('dialog-import').showModal();
  $('import-links').focus();
});

$('form-import').addEventListener('submit', async event => {
  event.preventDefault();
  $('import-error').textContent = '';
  $('import-result').textContent = '';
  const links = $('import-links').value.trim();
  const yaml = $('import-yaml').value.trim();
  if (!links && !yaml) {
    $('import-error').textContent = '请至少填写分享链接或节点 YAML。';
    return;
  }
  const submit = $('import-submit');
  submit.disabled = true;
  submit.textContent = '正在导入…';
  try {
    const data = await api('/api/subscriptions/' + S.current.id + '/nodes', {
      method: 'POST',
      body: {links, nodesYaml: yaml, servers: $('import-servers').value.trim(), options: {country: $('import-country').checked}},
    });
    const summary = '新增 ' + data.added + '，跳过重复 ' + data.skipped + (data.unsupported ? '，不兼容 ' + data.unsupported : '') + '；当前共 ' + data.total + ' 个节点。';
    $('import-result').textContent = summary + (data.warnings?.length ? ' ' + data.warnings.join(' ') : '');
    toast(summary);
    if (data.warnings?.length) toast(data.warnings[0], 'warn');
    if (data.added > 0) closeDialog('dialog-import');
    await refreshCurrent();
  } catch (error) {
    $('import-error').textContent = error.message;
  } finally {
    submit.disabled = false;
    submit.textContent = '导入并保存';
  }
});

// ---- rename ----

$('form-rename').addEventListener('submit', async event => {
  event.preventDefault();
  if (!S.renameNode || !S.current) return;
  $('rename-error').textContent = '';
  const submit = $('rename-submit');
  submit.disabled = true;
  try {
    await api('/api/subscriptions/' + S.current.id + '/nodes/' + S.renameNode.id, {method: 'PATCH', body: {name: $('rename-input').value.trim()}});
    closeDialog('dialog-rename');
    toast('节点名称已更新');
    await refreshCurrent();
  } catch (error) {
    $('rename-error').textContent = error.message;
  } finally { submit.disabled = false; }
});

// ---- users ----

async function loadUsers() {
  const data = await api('/api/users');
  S.users = data.users || [];
  const rows = $('user-rows');
  rows.replaceChildren();
  for (const user of S.users) {
    const isSelf = user.id === S.user.id;
    const actions = el('div', {class: 'table-actions'});
    if (!isSelf) {
      actions.append(
        el('button', {type: 'button', class: 'ghost-button', text: '重置密码', dataset: {userAction: 'reset', id: user.id}}),
        el('button', {type: 'button', class: 'ghost-button', text: user.disabled ? '启用' : '禁用', dataset: {userAction: 'toggle', id: user.id}}),
        el('button', {type: 'button', class: 'ghost-button danger-button', text: '删除', dataset: {userAction: 'delete', id: user.id}}),
      );
    } else {
      actions.append(el('span', {class: 'subtle', text: '当前账号'}));
    }
    rows.append(el('tr', {},
      el('td', {}, el('span', {class: 'node-name', text: user.username})),
      el('td', {}, el('span', {class: 'role-tag' + (user.role === 'admin' ? ' admin' : ''), text: user.role})),
      el('td', {}, el('span', {class: user.disabled ? 'disabled-tag' : 'enabled-tag', text: user.disabled ? '已禁用' : '正常'})),
      el('td', {}, el('span', {class: 'check-time', text: formatTime(user.createdAt)})),
      el('td', {}, actions),
    ));
  }
}

$('user-rows').addEventListener('click', async event => {
  const button = event.target.closest('button[data-user-action]');
  if (!button) return;
  const user = S.users.find(item => item.id === Number(button.dataset.id));
  if (!user) return;
  const action = button.dataset.userAction;
  try {
    if (action === 'reset') {
      if (!confirm('为“' + user.username + '”重置密码？该用户的所有会话将立即失效。')) return;
      const data = await api('/api/users/' + user.id + '/reset-password', {method: 'POST', body: {}});
      if (data.password) showSecret(data.password);
      else toast('密码已重置');
      await loadUsers();
    } else if (action === 'toggle') {
      const disabled = !user.disabled;
      if (disabled && !confirm('禁用“' + user.username + '”？该用户会立即退出登录。')) return;
      await api('/api/users/' + user.id, {method: 'PATCH', body: {disabled}});
      toast(disabled ? '用户已禁用' : '用户已启用');
      await loadUsers();
    } else if (action === 'delete') {
      if (!confirm('确定删除用户“' + user.username + '”吗？此操作不可撤销。')) return;
      await api('/api/users/' + user.id, {method: 'DELETE'});
      toast('用户已删除');
      await loadUsers();
    }
  } catch (error) { toast(error.message, 'error'); }
});

$('new-user').addEventListener('click', () => {
  $('form-user').reset();
  $('user-error').textContent = '';
  $('dialog-user').showModal();
  $('new-username').focus();
});

$('form-user').addEventListener('submit', async event => {
  event.preventDefault();
  $('user-error').textContent = '';
  const submit = $('user-submit');
  submit.disabled = true;
  try {
    const data = await api('/api/users', {
      method: 'POST',
      body: {username: $('new-username').value.trim(), password: $('new-password').value, role: $('new-role').value},
    });
    closeDialog('dialog-user');
    toast('用户已创建');
    if (data.password) showSecret(data.password);
    await loadUsers();
  } catch (error) {
    $('user-error').textContent = error.message;
  } finally { submit.disabled = false; }
});

function showSecret(password) {
  $('secret-text').textContent = password;
  $('dialog-secret').showModal();
}
$('secret-copy').addEventListener('click', () => copyText($('secret-text').textContent));

// ---- password ----

function openPasswordDialog(forced) {
  S.forcedPassword = Boolean(forced);
  $('form-password').reset();
  $('password-error').textContent = '';
  $('password-title').textContent = forced ? '必须修改初始密码' : '修改密码';
  $('password-lead').textContent = forced
    ? '首次登录必须设置新密码，完成后才能使用其他功能。'
    : '密码使用 Argon2id 加盐存储，任何页面都不会回显明文。';
  $('force-note').hidden = !forced;
  $('password-close').hidden = Boolean(forced);
  $('password-cancel').hidden = Boolean(forced);
  if (!$('dialog-password').open) $('dialog-password').showModal();
  $('current-password').focus();
}

$('change-password').addEventListener('click', () => openPasswordDialog(false));

$('dialog-password').addEventListener('cancel', event => {
  if (S.forcedPassword) event.preventDefault();
});

$('form-password').addEventListener('submit', async event => {
  event.preventDefault();
  $('password-error').textContent = '';
  const current = $('current-password').value;
  const next = $('new-password-user').value;
  const confirm = $('confirm-password').value;
  if (next !== confirm) {
    $('password-error').textContent = '两次输入的新密码不一致。';
    return;
  }
  const submit = $('password-submit');
  submit.disabled = true;
  try {
    const wasForced = S.forcedPassword;
    await api('/api/auth/password', {method: 'POST', body: {currentPassword: current, newPassword: next}});
    S.user.mustChangePassword = false;
    S.forcedPassword = false;
    closeDialog('dialog-password');
    toast('密码已更新');
    if (wasForced) await loadSubs();
  } catch (error) {
    $('password-error').textContent = error.message;
  } finally { submit.disabled = false; }
});

// ---- settings ----

async function loadSettings() {
  const data = await api('/api/check-settings');
  const settings = data.settings;
  $('auto-check').checked = Boolean(settings.autoCheck);
  $('interval').value = settings.intervalMinutes;
  $('timeout').value = settings.timeoutSeconds;
  $('concurrency').value = settings.concurrency;
  $('speed-test').checked = Boolean(settings.speedTest);
  $('speed-mb').value = Math.round((settings.speedBytes || 0) / 1048576);
  $('test-url').value = settings.testUrl;
  $('speed-url').value = settings.speedUrl;
  $('settings-error').textContent = '';
  setMihomo(Boolean(data.mihomoReady));
}

$('reload-settings').addEventListener('click', () => loadSettings().catch(error => toast(error.message, 'error')));

$('settings-form').addEventListener('submit', async event => {
  event.preventDefault();
  $('settings-error').textContent = '';
  const submit = $('save-settings');
  submit.disabled = true;
  try {
    const data = await api('/api/check-settings', {
      method: 'PUT',
      body: {
        autoCheck: $('auto-check').checked,
        intervalMinutes: Number($('interval').value),
        timeoutSeconds: Number($('timeout').value),
        concurrency: Number($('concurrency').value),
        speedTest: $('speed-test').checked,
        speedBytes: Math.max(0, Number($('speed-mb').value || 0)) * 1048576,
        testUrl: $('test-url').value.trim(),
        speedUrl: $('speed-url').value.trim(),
      },
    });
    toast('检测设置已保存');
    setMihomo(Boolean(data.mihomoReady));
  } catch (error) {
    $('settings-error').textContent = error.message;
  } finally { submit.disabled = false; }
});

// ---- account ----

$('logout').addEventListener('click', async () => {
  try { await api('/api/auth/logout', {method: 'POST'}); } catch { /* redirect anyway */ }
  location.replace('/login.html');
});

// ---- boot ----

async function boot() {
  try {
    const session = await api('/api/session');
    S.csrf = session.csrfToken;
    S.user = session.user;
    applyUser();
    setMihomo(Boolean(session.mihomoReady));
    if (S.user.mustChangePassword) {
      openPasswordDialog(true);
      return;
    }
    await loadSubs();
  } catch (error) {
    if (error.status !== 401) showNotice(error.message, true);
  }
}

boot();
