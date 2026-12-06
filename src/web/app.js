'use strict';
/* WebSSH 面板前端
 * 会话模型：每个终端 tab = 一个服务端 Session。
 * 浏览器断线（锁屏 / 睡眠 / 网络切换 / 代理超时）后，服务端 shell 仍然活着；
 * 重新连上时用 sid 走 {"t":"attach"}，回放 1MiB 环形缓冲，画面原地续上。
 */

const $  = (s, r = document) => r.querySelector(s);
const $$ = (s, r = document) => [...r.querySelectorAll(s)];

const state = {
  hosts: [], keys: [], groups: [], sessions: [],
  user: '',
  tabs: [],          // {id, kind:'term'|'mon'|'files', host, title, sid, term, fit, ws, ...}
  activeTab: null,
  collapsed: new Set(JSON.parse(localStorage.getItem('ws.collapsed') || '[]')),
};

let modalStack = [];

/* ── tiny helpers ───────────────────────────────────────────────── */
function toast(msg, kind = '') {
  const t = $('#toast');
  t.textContent = msg;
  t.className = 'toast ' + kind;
  clearTimeout(t._h);
  t._h = setTimeout(() => t.className = 'toast hidden', 2600);
}

async function api(path, opts = {}) {
  const r = await fetch(path, { credentials: 'same-origin', ...opts });
  if (r.status === 401) { showLogin(); throw new Error('未登录'); }
  const ct = r.headers.get('content-type') || '';
  const body = ct.includes('json') ? await r.json() : await r.text();
  if (!r.ok) {
    const msg = (body && body.error) || (typeof body === 'string' ? body : 'HTTP ' + r.status);
    throw new Error(msg);
  }
  return body;
}

const post = (p, o) => api(p, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(o || {}) });
const del  = (p) => api(p);

function esc(s) {
  return String(s == null ? '' : s).replace(/[&<>"']/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
}
function fmtSize(n) {
  if (n == null) return '';
  const u = ['B', 'K', 'M', 'G', 'T', 'P'];
  let i = 0, v = n;
  while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
  return (i === 0 ? v : v.toFixed(1)) + u[i];
}
function fmtDur(sec) {
  sec = Math.floor(sec || 0);
  const d = Math.floor(sec / 86400), h = Math.floor(sec % 86400 / 3600),
        m = Math.floor(sec % 3600 / 60);
  if (d) return `${d}天${h}时`;
  if (h) return `${h}时${m}分`;
  return `${m}分`;
}
function fmtRate(bps) {
  if (!bps) return '0';
  const u = ['B', 'K', 'M', 'G'];
  let i = 0, v = bps;
  while (v >= 1024 && i < u.length - 1) { v /= 1024; i++; }
  return v.toFixed(i ? 1 : 0) + u[i] + '/s';
}
function ago(ts) {
  if (!ts) return '—';
  const s = Math.floor(Date.now() / 1000 - ts);
  if (s < 60) return '刚刚';
  if (s < 3600) return Math.floor(s / 60) + ' 分钟前';
  if (s < 86400) return Math.floor(s / 3600) + ' 小时前';
  return Math.floor(s / 86400) + ' 天前';
}

/* ── auth ───────────────────────────────────────────────────────── */
function showLogin() {
  $('#app').classList.add('hidden');
  $('#login').classList.remove('hidden');
  setTimeout(() => $('#loginPass').focus(), 60);
}

$('#loginForm').addEventListener('submit', async e => {
  e.preventDefault();
  const err = $('#loginErr');
  err.textContent = '';
  try {
    await post('/api/login', { user: $('#loginUser').value.trim(), password: $('#loginPass').value });
    await boot();
  } catch (ex) {
    err.textContent = ex.message;
    $('#loginPass').select();
  }
});

$('#btnLogout').onclick = async () => {
  closeAllTabs();
  try { await post('/api/logout'); } catch (_) {}
  showLogin();
};

$('#btnPw').onclick = () => {
  openModal(`<h3>账号设置</h3>
    <p class="sub">改用户名或密码；留空表示不改。改完其它设备上的登录会失效。</p>
    <label>用户名</label><input id="acUser" value="${esc(state.user)}" autocomplete="username">
    <label>原密码（必填）</label><input id="acOld" type="password" autocomplete="current-password">
    <label>新密码（至少 6 位，留空不改）</label><input id="acNew" type="password" autocomplete="new-password">
    <label>确认新密码</label><input id="acNew2" type="password" autocomplete="new-password">
    <div class="modal-foot">
      <button class="btn" data-close>取消</button>
      <button class="btn primary" id="acGo">保存</button>
    </div>`, card => {
    const go = async () => {
      const user = $('#acUser', card).value.trim(),
            a = $('#acOld', card).value,
            b = $('#acNew', card).value,
            c = $('#acNew2', card).value;
      if (!a) return toast('请输入原密码', 'bad');
      if (b !== c) return toast('两次输入不一致', 'bad');
      try {
        const res = await post('/api/account', { old: a, user, new: b });
        state.user = res.user || user;
        $('#meLabel').textContent = state.user;
        toast('账号已更新', 'ok');
        closeModal();
      } catch (ex) { toast(ex.message, 'bad'); }
    };
    $('#acGo', card).onclick = go;
    $$('input', card).forEach(el => el.onkeydown = e => {
      if (e.key === 'Enter') { e.preventDefault(); go(); }
    });
  });
};

/* ── boot ───────────────────────────────────────────────────────── */
async function boot() {
  const data = await api('/api/bootstrap');
  state.hosts = data.hosts || [];
  state.keys = data.keys || [];
  state.groups = data.groups || [];
  state.sessions = data.sessions || [];
  state.user = data.user || '';
  $('#login').classList.add('hidden');
  $('#app').classList.remove('hidden');
  $('#meLabel').textContent = state.user;
  renderHosts();
  renderSessionBar();
  /* 自动恢复上次没关掉的会话 */
  restoreSessions();
}

async function restoreSessions() {
  if (!state.sessions.length) return;
  for (const s of state.sessions) {
    const host = state.hosts.find(h => h.id === s.hostID);
    if (!host) continue;
    openTerminal(host, s.id);
  }
  toast(`已恢复 ${state.sessions.length} 个后台会话`, 'ok');
}

/* ── host list ──────────────────────────────────────────────────── */
function renderHosts() {
  const q = ($('#search').value || '').trim().toLowerCase();
  const list = $('#hostList');
  const byGroup = new Map();
  for (const h of state.hosts) {
    if (q && !(h.name + ' ' + h.group + ' ' + h.addr).toLowerCase().includes(q)) continue;
    const g = h.group || '默认';
    if (!byGroup.has(g)) byGroup.set(g, []);
    byGroup.get(g).push(h);
  }
  const liveHosts = new Set(state.tabs.filter(t => t.kind === 'term' && t.sid).map(t => t.host && t.host.id));
  if (!state.hosts.length) {
    list.innerHTML = `<div class="mon-empty">还没有主机<br><br><button class="btn sm" onclick="document.getElementById('btnAddHost').click()">添加第一台</button></div>`;
    return;
  }
  let html = '';
  for (const [g, hs] of [...byGroup.entries()].sort((a, b) => a[0].localeCompare(b[0], 'zh'))) {
    const col = state.collapsed.has(g) ? ' collapsed' : '';
    html += `<div class="group${col}" data-g="${esc(g)}">
      <div class="group-head" data-toggle="${esc(g)}">
        <span class="caret">▼</span><span>${esc(g)}</span><span class="cnt">${hs.length}</span>
      </div><div class="group-body">`;
    for (const h of hs) {
      const color = h.color || '#3b82f6';
      html += `<div class="host" data-id="${h.id}" title="${esc(h.user)}@${esc(h.addr)}:${h.port}">
        <span class="swatch" style="background:${esc(color)}"></span>
        <span class="hname">${esc(h.name)}</span>
        ${liveHosts.has(h.id) ? '<span class="live" title="会话运行中"></span>' : ''}
        <span class="hmenu" data-menu="${h.id}">⋯</span>
      </div>`;
    }
    html += `</div></div>`;
  }
  list.innerHTML = html || `<div class="mon-empty">没有匹配的主机</div>`;

  $$('.group-head', list).forEach(el => {
    el.onclick = () => {
      const g = el.dataset.toggle;
      if (state.collapsed.has(g)) state.collapsed.delete(g); else state.collapsed.add(g);
      localStorage.setItem('ws.collapsed', JSON.stringify([...state.collapsed]));
      renderHosts();
    };
  });
  $$('.host', list).forEach(el => {
    el.onclick = ev => {
      const h = state.hosts.find(x => x.id === el.dataset.id);
      if (!h) return;
      if (ev.target.dataset && ev.target.dataset.menu) {
        hostMenu(ev, h);
        return;
      }
      openTerminal(h);
    };
    el.oncontextmenu = ev => { ev.preventDefault(); hostMenu(ev, state.hosts.find(x => x.id === el.dataset.id)); };
  });
}

$('#search').addEventListener('input', renderHosts);

function renderSessionBar() {
  const bar = $('#sessBar');
  const terms = state.tabs.filter(t => t.kind === 'term');
  if (!terms.length) { bar.innerHTML = ''; return; }
  bar.innerHTML = terms.map(t => `
    <div class="sess-chip" data-tab="${t.id}">
      <span class="st ${t.ws && t.ws.readyState === 1 ? '' : 'off'}"></span>
      <span style="flex:1;overflow:hidden;text-overflow:ellipsis">${esc(t.title)}</span>
    </div>`).join('');
  $$('.sess-chip', bar).forEach(el => el.onclick = () => activateTab(el.dataset.tab));
}

function hostMenu(ev, h) {
  if (!h) return;
  const items = [
    ['连接终端', () => openTerminal(h)],
    ['文件管理', () => openFiles(h)],
    ['服务器监控', () => openMonitor(h)],
    ['编辑', () => hostDialog(h)],
    ['复制 SSH 命令', () => {
      const cmd = h.auth === 'key'
        ? `ssh -i ~/.ssh/id_key ${h.user}@${h.addr} -p ${h.port}`
        : `ssh ${h.user}@${h.addr} -p ${h.port}`;
      navigator.clipboard.writeText(cmd).then(() => toast('已复制', 'ok'));
    }],
    ['删除', () => confirmDel(`删除主机「${h.name}」？同时会关闭它的所有会话。`, async () => {
      await del('/api/hosts/delete?id=' + encodeURIComponent(h.id));
      closeTabsOfHost(h.id);
      toast('已删除', 'ok');
      boot();
    }), 'danger'],
  ];
  showCtx(ev, items);
}

function showCtx(ev, items) {
  const m = $('#ctxmenu');
  m.innerHTML = items.map(([label, , cls], i) =>
    `<button data-i="${i}" class="${cls || ''}">${esc(label)}</button>`).join('');
  m.classList.remove('hidden');
  const x = Math.min(ev.clientX, window.innerWidth - 170);
  const y = Math.min(ev.clientY, window.innerHeight - items.length * 34 - 12);
  m.style.left = x + 'px';
  m.style.top = y + 'px';
  $$('button', m).forEach(b => b.onclick = e => {
    e.stopPropagation();
    m.classList.add('hidden');
    const fn = items[+b.dataset.i][1];
    if (fn) fn();
  });
}
document.addEventListener('click', () => $('#ctxmenu').classList.add('hidden'));

/* ── tabs ───────────────────────────────────────────────────────── */
function newTabId() { return 't' + Math.random().toString(36).slice(2, 9); }

function addTab(tab) {
  state.tabs.push(tab);
  renderTabs();
  activateTab(tab.id);
  return tab;
}

function renderTabs() {
  const bar = $('#tabbar');
  bar.innerHTML = state.tabs.map(t => `
    <div class="tab ${t.id === state.activeTab ? 'active' : ''}" data-tab="${t.id}">
      <span class="tlico">${t.kind === 'term' ? '❯' : t.kind === 'files' ? '📁' : '📊'}</span>
      <span>${esc(t.title)}</span>
      <span class="x" data-x="${t.id}">×</span>
    </div>`).join('');
  $$('.tab', bar).forEach(el => {
    el.onclick = e => {
      if (e.target.dataset.x) { closeTab(e.target.dataset.x); return; }
      activateTab(el.dataset.tab);
    };
  });
  renderSessionBar();
}

function activateTab(id) {
  state.activeTab = id;
  $$('.tab').forEach(el => el.classList.toggle('active', el.dataset.tab === id));
  $$('.panel').forEach(el => el.classList.toggle('active', el.dataset.panel === id));
  const t = state.tabs.find(x => x.id === id);
  if (t && t.kind === 'term') {
    if (t.fit) { try { t.fit.fit(); } catch (_) {} }
    if (t.term) t.term.focus();
    if (t.ws && t.ws.readyState === 1) t.ws.send(JSON.stringify({ t: 'ping' }));
  }
  if (t && t.kind === 'mon') refreshMonitor(t);
  if (t && t.kind === 'files' && t.reload) t.reload();
}

function closeTab(id, keepSession) {
  const i = state.tabs.findIndex(x => x.id === id);
  if (i < 0) return;
  const t = state.tabs[i];
  if (t.kind === 'term') {
    if (!keepSession && t.sid) {
      /* 问一下：断开画面还是直接杀会话 */
      confirmDel('关闭此终端？\n\n「确定」= 结束远端会话\n「取消」= 保留后台会话（下次自动恢复）', () => {
        post('/api/sessions/close', { id: t.sid }).catch(() => {});
        if (t.ws) t.ws.close();
        try { t.term.dispose(); } catch (_) {}
        state.tabs.splice(i, 1);
        renderTabs();
        if (state.activeTab === id) {
          const nx = state.tabs[Math.max(0, i - 1)];
          if (nx) activateTab(nx.id); else state.activeTab = null;
        }
      }, () => {
        if (t.ws) t.ws.close();
        try { t.term.dispose(); } catch (_) {}
        state.tabs.splice(i, 1);
        renderTabs();
        if (state.activeTab === id) {
          const nx = state.tabs[Math.max(0, i - 1)];
          if (nx) activateTab(nx.id); else state.activeTab = null;
        }
        toast('会话保留在后台', 'ok');
      });
      return;
    }
    if (t.ws) t.ws.close();
    try { t.term.dispose(); } catch (_) {}
  }
  state.tabs.splice(i, 1);
  const p = $('#panel-' + id);
  if (p) p.remove();
  renderTabs();
  if (state.activeTab === id) {
    const nx = state.tabs[Math.max(0, i - 1)];
    if (nx) activateTab(nx.id); else state.activeTab = null;
  }
}

function closeTabsOfHost(hostID) {
  for (const t of [...state.tabs]) {
    if (t.host && t.host.id === hostID) {
      if (t.ws) t.ws.close();
      try { t.term && t.term.dispose(); } catch (_) {}
      const p = $('#panel-' + t.id);
      if (p) p.remove();
      state.tabs = state.tabs.filter(x => x !== t);
    }
  }
  renderTabs();
}

function closeAllTabs() {
  for (const t of [...state.tabs]) {
    if (t.ws) t.ws.close();
    try { t.term && t.term.dispose(); } catch (_) {}
    const p = $('#panel-' + t.id);
    if (p) p.remove();
  }
  state.tabs = [];
  state.activeTab = null;
  renderTabs();
}

/* ── terminal ───────────────────────────────────────────────────── */
const TERM_THEME = {
  background: '#000000', foreground: '#d6deeb', cursor: '#7dd3fc',
  cursorAccent: '#000000', selectionBackground: '#264f78',
  black: '#1d1f21', red: '#f7768e', green: '#9ece6a', yellow: '#e0af68',
  blue: '#7aa2f7', magenta: '#bb9af7', cyan: '#7dcfff', white: '#c0caf5',
  brightBlack: '#414868', brightRed: '#f7768e', brightGreen: '#9ece6a',
  brightYellow: '#e0af68', brightBlue: '#7aa2f7', brightMagenta: '#bb9af7',
  brightCyan: '#7dcfff', brightWhite: '#c0caf5',
};

function openTerminal(host, attachSid) {
  /* 同一主机已有单实例 tab 就直接切过去 */
  const exist = state.tabs.find(t => t.kind === 'term' && t.host && t.host.id === host.id && !attachSid);
  if (exist && !attachSid) { activateTab(exist.id); return exist; }

  const id = newTabId();
  const tab = { id, kind: 'term', host, title: host.name, sid: attachSid || null, ws: null, term: null, fit: null, retry: 0 };

  const panel = document.createElement('div');
  panel.className = 'panel';
  panel.id = 'panel-' + id;
  panel.dataset.panel = id;
  panel.innerHTML = `
    <div class="term-toolbar">
      <span class="term-host">${esc(host.user)}@${esc(host.addr)}:${host.port}</span>
      <span class="sp"></span>
      <span class="badge" id="badge-${id}">连接中…</span>
      <button class="icon" data-act="files"   title="文件管理">📁</button>
      <button class="icon" data-act="mon"     title="负载">📊</button>
      <button class="icon" data-act="reconn"  title="重连">⟳</button>
      <button class="icon" data-act="paste"   title="粘贴">📋</button>
    </div>
    <div class="term-wrap" id="term-${id}"></div>`;
  $('#panels').appendChild(panel);

  const term = new Terminal({
    fontFamily: "'SFMono-Regular',ui-monospace,Menlo,Consolas,'DejaVu Sans Mono',monospace",
    fontSize: 13.5, lineHeight: 1.15, letterSpacing: 0,
    cursorBlink: true, cursorStyle: 'bar',
    scrollback: 20000, allowProposedApi: true,
    theme: TERM_THEME, macOptionIsMeta: true,
  });
  const fit = new FitAddon.FitAddon();
  term.loadAddon(fit);
  try { term.loadAddon(new WebLinksAddon.WebLinksAddon()); } catch (_) {}
  term.open($('#term-' + id));
  tab.term = term; tab.fit = fit;

  const badge = $('#badge-' + id);
  const setBadge = (cls, txt) => { badge.className = 'badge ' + cls; badge.textContent = txt; };

  function doFit() {
    try { fit.fit(); } catch (_) {}
    if (tab.ws && tab.ws.readyState === 1) {
      tab.ws.send(JSON.stringify({ t: 'resize', cols: term.cols, rows: term.rows }));
    }
  }
  const ro = new ResizeObserver(() => doFit());
  ro.observe($('#term-' + id));
  tab.ro = ro;
  setTimeout(doFit, 30);

  /* ---- websocket, with self-healing reconnect ---- */
  let closedByUser = false;
  function connect() {
    if (closedByUser) return;
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    const ws = new WebSocket(`${proto}//${location.host}/ws`);
    tab.ws = ws;
    ws.binaryType = 'arraybuffer';
    setBadge('', '连接中…');

    ws.onopen = () => {
      tab.retry = 0;
      if (tab.sid) {
        ws.send(JSON.stringify({ t: 'attach', sid: tab.sid, cols: term.cols, rows: term.rows }));
      } else {
        ws.send(JSON.stringify({ t: 'create', host: host.id, cols: term.cols, rows: term.rows }));
      }
    };

    ws.onmessage = ev => {
      if (typeof ev.data === 'string') {
        let m;
        try { m = JSON.parse(ev.data); } catch (_) { term.write(ev.data); return; }
        if (m.t === 'attached') {
          tab.sid = m.id;
          localStorage.setItem('ws.sid.' + host.id, m.id);
          setBadge('on', '已连接 ' + term.cols + '×' + term.rows);
          doFit();
        } else if (m.t === 'error') {
          setBadge('lost', '连接失败');
          term.write(`\r\n\x1b[31m${m.msg}\x1b[0m\r\n`);
        } else if (m.t === 'gone') {
          setBadge('lost', '会话已失效，重建中');
          tab.sid = null;
          localStorage.removeItem('ws.sid.' + host.id);
          ws.send(JSON.stringify({ t: 'create', host: host.id, cols: term.cols, rows: term.rows }));
        } else if (m.t === 'exit') {
          setBadge('lost', '会话已结束');
          closedByUser = true;
        } else if (m.t === 'pong') {
          /* heartbeat ack */
        }
        return;
      }
      term.write(new Uint8Array(ev.data));
    };

    ws.onclose = () => {
      if (closedByUser) return;
      setBadge('lost', '断线，重连中…');
      tab.retry++;
      const delay = Math.min(1000 * Math.pow(1.6, tab.retry), 12000);
      setTimeout(connect, delay);
    };
    ws.onerror = () => { try { ws.close(); } catch (_) {} };
  }
  connect();

  term.onData(d => {
    if (tab.ws && tab.ws.readyState === 1) {
      tab.ws.send(JSON.stringify({ t: 'input', data: d }));
    }
  });

  /* 浏览器标签页隐藏久了，回来时主动探活 */
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible' && tab.ws && tab.ws.readyState === 1) {
      tab.ws.send(JSON.stringify({ t: 'ping' }));
      doFit();
    }
  });

  panel.addEventListener('click', e => {
    const act = e.target.dataset && e.target.dataset.act;
    if (!act) return;
    if (act === 'files') openFiles(host);
    if (act === 'mon') openMonitor(host);
    if (act === 'reconn') {
      if (tab.ws) tab.ws.close();
      tab.retry = 0;
      connect();
    }
    if (act === 'paste') {
      navigator.clipboard.readText().then(txt => {
        if (txt && tab.ws && tab.ws.readyState === 1) tab.ws.send(JSON.stringify({ t: 'input', data: txt }));
      }).catch(() => toast('浏览器拒绝了剪贴板读取，请用 Ctrl+Shift+V', 'bad'));
    }
  });

  tab._closer = () => { closedByUser = true; };
  addTab(tab);
  return tab;
}

/* ── file manager ───────────────────────────────────────────────── */
function openFiles(host) {
  const exist = state.tabs.find(t => t.kind === 'files' && t.host && t.host.id === host.id);
  if (exist) { activateTab(exist.id); return; }
  const id = newTabId();
  const tab = { id, kind: 'files', host, title: '📁 ' + host.name, path: '' };

  const panel = document.createElement('div');
  panel.className = 'panel';
  panel.id = 'panel-' + id;
  panel.dataset.panel = id;
  panel.innerHTML = `
    <div class="files">
      <div class="files-bar">
        <button class="icon" data-fa="up" title="上级">↑</button>
        <button class="icon" data-fa="home" title="家目录">⌂</button>
        <div class="path" id="fpath-${id}">~</div>
        <button class="icon" data-fa="mkdir" title="新建目录">＋</button>
        <button class="icon" data-fa="upload" title="上传文件">⤒</button>
        <button class="icon" data-fa="uploaddir" title="上传整个文件夹">🗂</button>
        <button class="icon" data-fa="refresh" title="刷新">⟳</button>
      </div>
      <div class="files-body" id="fbody-${id}"></div>
      <div class="files-drop hidden" id="fdrop-${id}">松开以上传到当前目录</div>
      <input type="file" id="fup-${id}" multiple class="hidden">
      <input type="file" id="fupd-${id}" webkitdirectory directory multiple class="hidden">
    </div>`;

  $('#panels').appendChild(panel);

  const body = $('#fbody-' + id);
  const pathEl = $('#fpath-' + id);
  const drop = $('#fdrop-' + id);
  const fileInput = $('#fup-' + id);
  const dirInput = $('#fupd-' + id);

  /* 上传：files[] + rel[] 一一对应，rel 是相对当前目录的子路径（文件夹上传）
   * mode 可选，传给后端给落地的每个文件 chmod。 */
  async function upload(fileList, opts = {}) {
    const list = [...fileList];
    if (!list.length) return;
    const fd = new FormData();
    const rels = [];
    for (const f of list) {
      fd.append('files', f, f.name);
      rels.push(opts.rels ? (opts.rels.get(f) || '') : '');
    }
    const q = new URLSearchParams({ host: host.id, path: tab.path });
    if (rels.some(Boolean)) q.append('rel', JSON.stringify(rels));
    if (opts.mode) q.append('mode', opts.mode);
    toast(`上传中… ${list.length} 个文件`, '');
    try {
      const r = await fetch('/api/files/upload?' + q, { method: 'POST', body: fd, credentials: 'same-origin' });
      const ct = r.headers.get('content-type') || '';
      const j = ct.includes('json') ? await r.json() : { error: 'HTTP ' + r.status };
      if (!r.ok) throw new Error(j.error || '上传失败');
      const head = (j.written || []).slice(0, 3).join('，');
      const more = (j.written || []).length > 3 ? ` 等 ${j.written.length} 个` : '';
      toast('上传完成：' + head + more, 'ok');
      load(tab.path);
    } catch (ex) { toast(ex.message, 'bad'); }
  }

  async function load(p) {
    body.innerHTML = `<div class="mon-empty">加载中…</div>`;
    try {
      const q = new URLSearchParams({ host: host.id, path: p || '~' });
      const data = await api('/api/files?' + q);
      tab.path = data.path;
      pathEl.textContent = data.path;
      pathEl.title = data.path;
      renderFiles(tab, data.entries);
    } catch (ex) {
      body.innerHTML = `<div class="mon-empty">${esc(ex.message)}</div>`;
    }
  }

  function renderFiles(tab, entries) {
    if (!entries.length) { body.innerHTML = `<div class="mon-empty">空目录</div>`; return; }
    let html = `<table class="ftab"><thead><tr>
      <th>名称</th><th style="width:90px">大小</th><th style="width:120px">修改时间</th><th style="width:90px">权限</th><th style="width:120px"></th>
    </tr></thead><tbody>`;
    for (const f of entries) {
      const ic = f.isDir ? '📁' : pickIcon(f.name);
      html += `<tr data-p="${esc(f.path)}" data-dir="${f.isDir ? 1 : 0}">
        <td class="name" data-open="${esc(f.path)}" data-isdir="${f.isDir ? 1 : 0}"><span class="ic">${ic}</span>${esc(f.name)}</td>
        <td class="num">${f.isDir ? '—' : fmtSize(f.size)}</td>
        <td class="num">${new Date(f.modTime * 1000).toLocaleString('zh-CN', { hour12: false }).replace(/:\d\d$/, '')}</td>
        <td class="num mono">${esc(shortMode(f.mode))}</td>
        <td class="act">
          ${!f.isDir ? `<button class="icon sm" data-dl="${esc(f.path)}" title="下载">⤓</button>` : ''}
          ${!f.isDir ? `<button class="icon sm" data-ed="${esc(f.path)}" title="在线编辑">✎</button>` : ''}
          <button class="icon sm" data-perm="${esc(f.path)}" data-permdir="${f.isDir ? 1 : 0}" title="权限">🔒</button>
          <button class="icon sm" data-ren="${esc(f.path)}" title="重命名">⇄</button>
          <button class="icon sm" data-del="${esc(f.path)}" title="删除">🗑</button>
        </td>
      </tr>`;
    }
    html += `</tbody></table>`;
    body.innerHTML = html;

    $$('td.name', body).forEach(td => td.onclick = () => {
      const p = td.dataset.open;
      if (td.dataset.isdir === '1') load(p);
      else openEditor(tab, p);
    });
    $$('[data-dl]', body).forEach(b => b.onclick = e => {
      e.stopPropagation();
      const u = new URLSearchParams({ host: host.id, path: b.dataset.dl });
      window.open('/api/files/download?' + u, '_blank');
    });
    $$('[data-ed]', body).forEach(b => b.onclick = e => { e.stopPropagation(); openEditor(tab, b.dataset.ed); });
    $$('[data-perm]', body).forEach(b => b.onclick = e => {
      e.stopPropagation();
      openPerm(tab, b.dataset.perm, b.dataset.permdir === '1');
    });
    $$('[data-ren]', body).forEach(b => b.onclick = async e => {
      e.stopPropagation();
      const from = b.dataset.ren;
      const to = prompt('新的路径 / 名称', from);
      if (!to || to === from) return;
      try {
        await post('/api/files/rename', { host: host.id, path: from, to });
        toast('已重命名', 'ok'); load(tab.path);
      } catch (ex) { toast(ex.message, 'bad'); }
    });
    $$('[data-del]', body).forEach(b => b.onclick = e => {
      e.stopPropagation();
      confirmDel(`删除 ${b.dataset.del}？目录会递归删除。`, async () => {
        try {
          await post('/api/files/delete', { host: host.id, path: b.dataset.del });
          toast('已删除', 'ok'); load(tab.path);
        } catch (ex) { toast(ex.message, 'bad'); }
      });
    });
  }

  panel.addEventListener('click', async e => {
    const fa = e.target.dataset && e.target.dataset.fa;
    if (!fa) return;
    if (fa === 'up') {
      const p = tab.path.replace(/\/+$/, '');
      load(p.split('/').slice(0, -1).join('/') || '/');
    }
    if (fa === 'home') load('~');
    if (fa === 'refresh') load(tab.path);
    if (fa === 'mkdir') {
      const name = prompt('新建目录名');
      if (!name) return;
      try {
        await post('/api/files/mkdir', { host: host.id, path: tab.path.replace(/\/$/, '') + '/' + name });
        toast('已创建', 'ok'); load(tab.path);
      } catch (ex) { toast(ex.message, 'bad'); }
    }
    if (fa === 'upload') fileInput.click();
    if (fa === 'uploaddir') dirInput.click();
  });

  fileInput.onchange = async () => {
    await upload(fileInput.files);
    fileInput.value = '';
  };

  dirInput.onchange = async () => {
    const list = [...dirInput.files];
    if (!list.length) { dirInput.value = ''; return; }
    const rels = new Map();
    for (const f of list) {
      const rp = f.webkitRelativePath || '';
      const segs = rp.split('/');
      // 去掉浏览器给的顶层目录名本身（否则会多套一层 webfolder/webfolder）
      segs.shift();
      rels.set(f, segs.join('/'));
    }
    await upload(list, { rels });
    dirInput.value = '';
  };

  /* 拖拽上传 */
  ['dragenter', 'dragover'].forEach(ev => panel.addEventListener(ev, e => {
    e.preventDefault(); drop.classList.remove('hidden');
  }));
  ['dragleave', 'drop'].forEach(ev => panel.addEventListener(ev, e => {
    e.preventDefault();
    if (ev === 'dragleave' && e.relatedTarget && panel.contains(e.relatedTarget)) return;
    drop.classList.add('hidden');
  }));
  panel.addEventListener('drop', async e => {
    e.preventDefault();
    drop.classList.add('hidden');
    const dt = e.dataTransfer;
    if (!dt) return;
    // 优先用 items 走 entry API，这样拖进来的文件夹可以整棵展开
    const items = dt.items ? [...dt.items] : [];
    const entries = items.map(it => it.webkitGetAsEntry && it.webkitGetAsEntry()).filter(Boolean);
    if (entries.length) {
      const list = [];
      const rels = new Map();
      for (const en of entries) {
        if (en.isDirectory) await walkEntry(en, '', list, rels);
        else await addFileEntry(en, '', list, rels);
      }
      await upload(list, { rels });
      return;
    }
    await upload(dt.files);
  });

  /* entry API：把拖进来的目录树摊平成 (File, 相对路径) 列表 */
  function readAll(reader) {
    return new Promise((res, rej) => reader.readEntries(res, rej));
  }
  async function readFile(entry) {
    return new Promise((res, rej) => entry.file(res, rej));
  }
  async function addFileEntry(entry, prefix, list, rels) {
    const f = await readFile(entry);
    rels.set(f, prefix);
    list.push(f);
  }
  async function walkEntry(dirEntry, prefix, list, rels) {
    const reader = dirEntry.createReader();
    let batch;
    do {
      batch = await readAll(reader);
      for (const en of batch) {
        const path = prefix ? prefix + '/' + en.name : en.name;
        if (en.isDirectory) await walkEntry(en, path, list, rels);
        else await addFileEntry(en, path.split('/').slice(0, -1).join('/'), list, rels);
      }
    } while (batch.length);
  }

  tab.load = load;
  tab.reload = () => load(tab.path);
  addTab(tab);
  load(tab.path || '~');
  return tab;
}

function pickIcon(name) {
  const ext = (name.split('.').pop() || '').toLowerCase();
  if (['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'bmp', 'ico'].includes(ext)) return '🖼';
  if (['zip', 'tar', 'gz', 'tgz', 'bz2', 'xz', '7z', 'rar'].includes(ext)) return '📦';
  if (['mp4', 'mkv', 'avi', 'mov', 'webm'].includes(ext)) return '🎬';
  if (['mp3', 'wav', 'flac', 'ogg'].includes(ext)) return '🎵';
  if (['go', 'py', 'js', 'ts', 'c', 'cpp', 'h', 'rs', 'java', 'sh', 'rb', 'php', 'lua'].includes(ext)) return '⌨';
  return '📄';
}
function shortMode(m) {
  /* -rwxr-xr-x -> 755 */
  if (!m || m.length < 10) return m || '';
  let out = '';
  for (let i = 1; i < 10; i += 3) {
    let n = 0;
    if (m[i] !== '-') n += 4;
    if (m[i + 1] !== '-') n += 2;
    if (m[i + 2] !== '-') n += 1;
    out += n;
  }
  return out;
}

function openEditor(tab, path) {
  const host = tab.host;
  openModal(`<h3>${esc(path.split('/').pop())}</h3>
    <p class="sub mono">${esc(path)}</p>
    <textarea id="edContent" rows="22" spellcheck="false" placeholder="加载中…"></textarea>
    <div class="modal-foot">
      <span class="muted" id="edInfo" style="flex:1"></span>
      <button class="btn" data-close>关闭</button>
      <button class="btn primary" id="edSave">保存</button>
    </div>`, async card => {
    const ta = $('#edContent', card);
    card.classList.add('wide');
    try {
      const q = new URLSearchParams({ host: host.id, path });
      const data = await api('/api/files/read?' + q);
      ta.value = data.content;
      $('#edInfo', card).textContent = `${fmtSize(data.size)} · ${data.mode}`;
    } catch (ex) {
      ta.value = '';
      ta.placeholder = ex.message;
      ta.disabled = true;
    }
    $('#edSave', card).onclick = async () => {
      try {
        await post('/api/files/write', { host: host.id, path, content: ta.value });
        toast('已保存', 'ok');
        closeModal();
        if (tab.reload) tab.reload();
      } catch (ex) { toast(ex.message, 'bad'); }
    };
  });
  /* textarea 里 Ctrl+S 直接存 */
  setTimeout(() => {
    const ta = $('#edContent');
    if (ta) ta.addEventListener('keydown', e => {
      if ((e.ctrlKey || e.metaKey) && e.key === 's') {
        e.preventDefault();
        const b = $('#edSave');
        if (b) b.click();
      }
    });
  }, 50);
}

/* ── permissions ────────────────────────────────────────────────── */
function modeToTriplet(mode) {
  // "0755" 或 "755" -> {u:7,g:5,o:5}；支持 4 位时保留特殊位到 setuid 等
  const s = String(mode || '644').replace(/^0+/, '').padStart(3, '0').slice(-3);
  return { u: +s[0], g: +s[1], o: +s[2] };
}
function tripletToMode(t) {
  return '' + t.u + t.g + t.o;
}
function permBitsBox(name, val) {
  const bits = [
    ['r', 4, '读'], ['w', 2, '写'], ['x', 1, '执行'],
  ];
  return `<div class="perm-col"><div class="perm-head">${name}</div>${bits.map(([b, v, label]) =>
    `<label class="perm-chk"><input type="checkbox" data-perm="${b}" value="${v}" ${val & v ? 'checked' : ''}> <span>${b}</span><em>${label}</em></label>`).join('')
  }</div>`;
}
function openPerm(tab, path, isDirHint) {
  const host = tab.host;
  openModal(`<h3>权限设置</h3>
    <p class="sub mono">${esc(path)}</p>
    <div class="perm-row">
      ${permBitsBox('属主 u', 6)}
      ${permBitsBox('属组 g', 4)}
      ${permBitsBox('其他 o', 4)}
    </div>
    <div class="perm-oct">
      <label>八进制</label>
      <input id="permOct" maxlength="4" value="644" class="mono">
      <label class="perm-chk inline"><input type="checkbox" id="permRec"> <span>递归</span><em>含子目录与文件</em></label>
    </div>
    <div class="perm-hint muted" id="permHint">644 = rw-r--r--</div>
    <div class="modal-foot">
      <button class="btn" data-close>取消</button>
      <button class="btn primary" id="permGo">应用</button>
    </div>`, async card => {
    const oct = $('#permOct', card);
    const rec = $('#permRec', card);
    const hint = $('#permHint', card);
    const syncFromOct = () => {
      const t = modeToTriplet(oct.value);
      const cols = card.querySelectorAll('.perm-col');
      [[t.u], [t.g], [t.o]].forEach(([v], i) => {
        if (!cols[i]) return;
        cols[i].querySelectorAll('input[type=checkbox]').forEach(cb => {
          cb.checked = (v & +cb.value) !== 0;
        });
      });
      hint.textContent = `${tripletToMode(t)} = ` + [t.u, t.g, t.o].map(v =>
        (v & 4 ? 'r' : '-') + (v & 2 ? 'w' : '-') + (v & 1 ? 'x' : '-')
      ).join('');
    };
    const syncFromBoxes = () => {
      const cols = card.querySelectorAll('.perm-col');
      let s = '';
      cols.forEach(col => {
        let v = 0;
        col.querySelectorAll('input[type=checkbox]').forEach(cb => { if (cb.checked) v += +cb.value; });
        s += v;
      });
      oct.value = s;
      syncFromOct();
    };
    // 目录默认带递归；普通文件锁死递归开关
    if (isDirHint) rec.checked = true; else rec.disabled = true;
    // 先按真实权限预填一次八进制
    try {
      const q = new URLSearchParams({ host: host.id, path });
      const st = await api('/api/files/stat?' + q);
      if (st && st.mode) oct.value = String(st.mode).replace(/^0+/, '').padStart(3, '0');
      if (st) {
        if (!st.isDir) { rec.disabled = true; rec.checked = false; }
        else rec.disabled = false;
      }
    } catch (_) { /* 拉不到就用默认值兜底 */ }
    syncFromOct();
    oct.oninput = () => {
      const v = oct.value.replace(/[^0-7]/g, '').slice(0, 4);
      if (v !== oct.value) oct.value = v;
      syncFromOct();
    };
    card.querySelectorAll('.perm-row input[type=checkbox]').forEach(cb => cb.onchange = syncFromBoxes);
    $('#permGo', card).onclick = async () => {
      const mode = oct.value.trim();
      if (!/^[0-7]{1,4}$/.test(mode)) return toast('权限必须是 1–4 位八进制', 'bad');
      try {
        const r = await post('/api/files/chmod', { host: host.id, path, mode, recursive: rec.checked && !rec.disabled });
        const n = r.changed || 1;
        toast(rec.checked && !rec.disabled ? `已修改 ${n} 项为 ${r.mode || mode}` : `已改为 ${r.mode || mode}`, 'ok');
        closeModal();
        if (tab.reload) tab.reload();
      } catch (ex) { toast(ex.message, 'bad'); }
    };
  });
}

/* ── monitor ────────────────────────────────────────────────────── */
function openMonitor(host) {
  const exist = state.tabs.find(t => t.kind === 'mon' && (!host || (t.host && t.host.id === host.id)));
  if (exist && host) { activateTab(exist.id); return; }
  const id = newTabId();
  const tab = { id, kind: 'mon', host: host || null, title: host ? '📊 ' + host.name : '📊 总览', timer: null };

  const panel = document.createElement('div');
  panel.className = 'panel';
  panel.id = 'panel-' + id;
  panel.dataset.panel = id;
  panel.innerHTML = `<div class="mon" id="mon-${id}"></div>`;
  $('#panels').appendChild(panel);

  tab.reload = () => refreshMonitor(tab);
  addTab(tab);
  refreshMonitor(tab);
  tab.timer = setInterval(() => {
    if (state.activeTab === tab.id && document.visibilityState === 'visible') refreshMonitor(tab);
  }, 4000);
  return tab;
}

async function refreshMonitor(tab) {
  if (tab._busy) return;
  tab._busy = true;
  const box = $('#mon-' + tab.id);
  if (!box) { tab._busy = false; return; }
  try {
    const q = new URLSearchParams();
    if (tab.host) q.append('host', tab.host.id);
    const data = await api('/api/stats?' + q);
    let html = '';
    const ids = tab.host ? [tab.host.id] : Object.keys(data);
    if (!ids.length) html = `<div class="mon-empty">还没有主机</div>`;
    else {
      html = `<div class="mon-grid">`;
      for (const hid of ids) {
        const st = data[hid];
        const h = state.hosts.find(x => x.id === hid);
        if (!h) continue;
        html += renderStatCard(h, st);
      }
      html += `</div>`;
    }
    box.innerHTML = html;
  } catch (ex) {
    box.innerHTML = `<div class="mon-empty">${esc(ex.message)}</div>`;
  }
  tab._busy = false;
}

function renderStatCard(h, st) {
  if (!st || !st.ok) {
    return `<div class="card">
      <h4>${esc(h.name)} <span class="addr">${esc(h.addr)}</span></h4>
      <div class="mono" style="color:var(--bad)">${esc((st && st.error) || '无法获取数据')}</div>
    </div>`;
  }
  const cpu = Math.min(100, st.cpuUsage || 0);
  const mem = Math.min(100, st.memPct || 0);
  const cls = v => v > 85 ? 'bad' : v > 65 ? 'warn' : '';
  const disks = (st.disks || []).slice(0, 3).map(d => `
    <div class="row"><span>${esc(d.mount)}</span><b>${fmtSize(d.used)} / ${fmtSize(d.total)} (${d.pct.toFixed(0)}%)</b></div>
    <div class="meter"><i class="${cls(d.pct)}" style="width:${Math.min(100, d.pct)}%"></i></div>`).join('');
  return `<div class="card">
    <h4>${esc(h.name)} <span class="addr">${esc(h.user)}@${esc(h.addr)}</span></h4>
    <div class="row"><span>CPU</span><b>${cpu.toFixed(1)}% · ${st.cpuCores || '?'} 核</b></div>
    <div class="meter"><i class="${cls(cpu)}" style="width:${cpu}%"></i></div>
    <div class="row"><span>内存</span><b>${fmtSize(st.memUsed)} / ${fmtSize(st.memTotal)}</b></div>
    <div class="meter"><i class="${cls(mem)}" style="width:${mem}%"></i></div>
    <div class="row"><span>负载</span><b>${st.loadRaw || '—'}</b></div>
    ${disks}
    <div class="row"><span>网络 ↓/↑</span><b>${fmtRate(st.netInRate)} / ${fmtRate(st.netOutRate)}</b></div>
    <div class="row"><span>运行时长</span><b>${fmtDur(st.uptime)}</b></div>
    <div class="mono" style="margin-top:8px">${esc(st.os || '')} · ${esc(st.kernel || '')}</div>
  </div>`;
}

/* ── host dialog ────────────────────────────────────────────────── */
$('#btnAddHost').onclick = () => hostDialog(null);
$('#btnGroups').onclick = () => groupsDialog();

/* ── groups dialog ──────────────────────────────────────────────── */
/* 列表渲染 + 行内重命名；新增走输入框，删除弹确认（主机回落到「默认」） */
async function groupsDialog() {
  const groups = [...new Set([...(state.groups || []), '默认'])].sort((a, b) => a.localeCompare(b, 'zh'));
  const cnt = g => state.hosts.filter(h => (h.group || '默认') === g).length;
  const rows = groups.map(g => `
    <li data-g="${esc(g)}">
      <span class="gname" data-edit="${esc(g)}" title="点击重命名">${esc(g)}</span>
      <span class="gcnt">${cnt(g)} 台</span>
      <button class="icon sm" data-ren="${esc(g)}" title="重命名">✎</button>
      ${g === '默认' ? '' : `<button class="icon sm" data-gdel="${esc(g)}" title="删除">🗑</button>`}
    </li>`).join('');
  openModal(`<h3>分组管理</h3>
    <p class="sub">删除分组后，组内主机自动移入「默认」。</p>
    <ul class="keylist" id="groupList">${rows}</ul>
    <div class="modal-foot">
      <input id="ngName" placeholder="新分组名" style="flex:1">
      <button class="btn primary" id="ngAdd">添加</button>
    </div>`, card => {
    $('#ngAdd', card).onclick = async () => {
      const name = $('#ngName', card).value.trim();
      if (!name) return toast('请输入分组名', 'bad');
      try {
        await post('/api/groups/add', { name });
        state.groups = [...new Set([...(state.groups || []), name])];
        toast('已添加', 'ok');
        closeModal(); groupsDialog(); renderHosts();
      } catch (ex) { toast(ex.message, 'bad'); }
    };
    $('#ngName', card).onkeydown = e => { if (e.key === 'Enter') { e.preventDefault(); $('#ngAdd', card).click(); } };
    $$('[data-ren]', card).forEach(b => b.onclick = () => {
      const from = b.dataset.ren;
      const span = $(`[data-edit="${CSS.escape(from)}"]`, card);
      const input = document.createElement('input');
      input.value = from; input.className = 'gname-input'; input.maxLength = 40;
      span.replaceWith(input); input.focus(); input.select();
      let closed = false;
      const done = async save => {
        if (closed) return;   /* closeModal 移除 input 会再触发一次 blur, 守住防止重复提交 */
        closed = true;
        const to = input.value.trim();
        if (save && to && to !== from) {
          try {
            await post('/api/groups/rename', { from, to });
            state.groups = state.groups.map(x => x === from ? to : x);
            state.hosts.forEach(h => { if ((h.group || '默认') === from) h.group = to; });
            toast('已重命名', 'ok');
          } catch (ex) { toast(ex.message, 'bad'); }
        }
        closeModal(); groupsDialog(); renderHosts();
      };
      input.onkeydown = e => {
        if (e.key === 'Enter') { e.preventDefault(); e.stopPropagation(); done(true); }
        if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); done(false); }
      };
      input.onblur = () => done(true);
    });
    $$('[data-gdel]', card).forEach(b => b.onclick = () => {
      const name = b.dataset.gdel;
      confirmDel(`删除分组「${name}」？组内 ${cnt(name)} 台主机将移入「默认」。`, async () => {
        try {
          const r = await del('/api/groups/delete?name=' + encodeURIComponent(name));
          state.groups = r.groups || state.groups.filter(x => x !== name);
          state.hosts.forEach(h => { if ((h.group || '默认') === name) h.group = '默认'; });
          toast('已删除', 'ok');
        } catch (ex) { toast(ex.message, 'bad'); }
        renderHosts();
      });
    });
    $$('[data-edit]', card).forEach(sp => sp.ondblclick = () => {
      const b = $(`[data-ren="${CSS.escape(sp.dataset.edit)}"]`, card);
      if (b) b.click();
    });
  });
}
$('#btnKeys').onclick = () => keysDialog();
$('#btnMonitor').onclick = () => openMonitor(null);
$('#btnMenu').onclick = () => {
  $('#sidebar').classList.toggle('open');
};

async function hostDialog(h) {
  h = h || { name: '', group: '默认', addr: '', port: 22, user: 'root', auth: 'password', color: '#3b82f6', note: '' };
  await refreshKeys();
  const groups = [...new Set([...state.groups, '默认'])];
  const keyOpts = state.keys.map(k => `<option value="${k.id}" ${h.keyID === k.id ? 'selected' : ''}>${esc(k.name)}</option>`).join('');
  openModal(`<h3>${h.id ? '编辑主机' : '添加主机'}</h3>
    <p class="sub">${h.id ? '留空密码 = 保留原密码' : '密码 / 私钥会以 AES-GCM 加密后落盘'}</p>
    <div class="grid2">
      <div><label>名称</label><input id="hName" value="${esc(h.name)}" placeholder="prod-web-01"></div>
      <div><label>分组</label><input id="hGroup" value="${esc(h.group)}" list="glist" placeholder="默认">
        <datalist id="glist">${groups.map(g => `<option value="${esc(g)}">`).join('')}</datalist></div>
      <div><label>地址</label><input id="hAddr" value="${esc(h.addr)}" placeholder="1.2.3.4 或 host.example.com"></div>
      <div><label>端口</label><input id="hPort" type="number" value="${h.port || 22}"></div>
      <div><label>用户名</label><input id="hUser" value="${esc(h.user)}"></div>
      <div><label>颜色</label><input id="hColor" type="color" value="${esc(h.color || '#3b82f6')}" style="padding:2px;height:34px"></div>
    </div>
    <label>认证方式</label>
    <div class="radio-row">
      <label><input type="radio" name="auth" value="password" ${h.auth !== 'key' ? 'checked' : ''}> 密码</label>
      <label><input type="radio" name="auth" value="key" ${h.auth === 'key' ? 'checked' : ''}> 私钥</label>
    </div>
    <div id="pwBox" class="${h.auth === 'key' ? 'hidden' : ''}">
      <label>密码</label><input id="hPw" type="password" placeholder="${h.id ? '不修改则留空' : ''}">
    </div>
    <div id="keyBox" class="${h.auth === 'key' ? '' : 'hidden'}">
      <label>选择私钥</label>
      <select id="hKey"><option value="">— 选择 —</option>${keyOpts}</select>
      <div class="hint">没有密钥？点顶栏 🔑 生成或导入</div>
    </div>
    <label>备注</label><input id="hNote" value="${esc(h.note)}">
    <div class="modal-foot">
      <button class="btn" data-close>取消</button>
      <button class="btn" id="hTest">测试连接</button>
      <button class="btn primary" id="hSave">保存</button>
    </div>`, card => {
    $$('input[name=auth]', card).forEach(r => r.onchange = () => {
      const isKey = $('input[name=auth]:checked', card).value === 'key';
      $('#pwBox', card).classList.toggle('hidden', isKey);
      $('#keyBox', card).classList.toggle('hidden', !isKey);
    });
    const collect = () => ({
      id: h.id || '', name: $('#hName', card).value.trim(), group: $('#hGroup', card).value.trim() || '默认',
      addr: $('#hAddr', card).value.trim(), port: +$('#hPort', card).value || 22,
      user: $('#hUser', card).value.trim() || 'root',
      auth: $('input[name=auth]:checked', card).value,
      secret: $('#hPw', card) ? $('#hPw', card).value : '',
      keyID: $('#hKey', card) ? $('#hKey', card).value : '',
      color: $('#hColor', card).value, note: $('#hNote', card).value.trim(),
    });
    $('#hTest', card).onclick = async () => {
      const d = collect();
      toast('测试中…');
      try {
        const r = await post('/api/hosts/test', d);
        toast(`连接成功 · ${r.latency}ms`, 'ok');
      } catch (ex) { toast('失败：' + ex.message.split('\n')[0], 'bad'); }
    };
    $('#hSave', card).onclick = async () => {
      const d = collect();
      if (!d.name) return toast('请填名称', 'bad');
      if (!d.addr) return toast('请填地址', 'bad');
      try {
        await post('/api/hosts', d);
        toast('已保存', 'ok');
        closeModal();
        boot();
      } catch (ex) { toast(ex.message, 'bad'); }
    };
  });
}

/* ── keys dialog ────────────────────────────────────────────────── */
/* state.keys 是 hostDialog 的私钥下拉数据源，任何增删后都要同步，否则新密钥在主机表单里选不到 */
async function refreshKeys() {
  try { state.keys = await api('/api/keys') || []; } catch { state.keys = []; }
  return state.keys;
}
async function keysDialog() {
  const data = await api('/api/keys').catch(() => []);
  const list = data.length ? data.map(k => `
    <li data-k="${k.id}">
      <span class="kn">${esc(k.name)}</span>
      <span class="kp" title="${esc(k.public)}">${esc(k.public)}</span>
      <button class="icon sm" data-cp="${k.id}" title="复制公钥">⧉</button>
      <button class="icon sm" data-kdel="${k.id}" title="删除">🗑</button>
    </li>`).join('') : `<li class="muted">还没有密钥</li>`;

  openModal(`<h3>SSH 密钥</h3>
    <p class="sub">私钥加密存储，公钥可直接复制到服务器 authorized_keys</p>
    <ul class="keylist">${list}</ul>
    <div style="margin-top:16px;display:flex;gap:8px">
      <button class="btn primary" id="kGen">生成新密钥</button>
      <button class="btn" id="kImp">导入私钥</button>
    </div>`, card => {
    $$('[data-cp]', card).forEach(b => b.onclick = () => {
      const k = data.find(x => x.id === b.dataset.cp);
      if (k) navigator.clipboard.writeText(k.public).then(() => toast('公钥已复制', 'ok'));
    });
    $$('[data-kdel]', card).forEach(b => b.onclick = async () => {
      confirmDel('删除该密钥？', async () => {
        await del('/api/keys/delete?id=' + b.dataset.kdel);
        await refreshKeys();
        toast('已删除', 'ok');
        closeModal();
        keysDialog();
      });
    });
    $('#kGen', card).onclick = () => keyGenDialog();
    $('#kImp', card).onclick = () => keyImportDialog();
  });
}

function keyGenDialog() {
  openModal(`<h3>生成密钥</h3>
    <label>名称</label><input id="gkName" value="webssh-${Date.now().toString(36).slice(-5)}">
    <label>类型</label>
    <select id="gkType">
      <option value="ed25519" selected>ED25519（推荐）</option>
      <option value="rsa">RSA 4096</option>
    </select>
    <div class="modal-foot">
      <button class="btn" data-close>取消</button>
      <button class="btn primary" id="gkGo">生成</button>
    </div>`, card => {
    $('#gkGo', card).onclick = async () => {
      const type = $('#gkType', card).value;
      try {
        const r = await post('/api/keys/generate', { name: $('#gkName', card).value.trim(), type, bits: type === 'rsa' ? 4096 : 0 });
        await refreshKeys();
        closeModal();
        openModal(`<h3>密钥已生成</h3>
          <p class="sub">${esc(r.name)}</p>
          <label>公钥（放到服务器 ~/.ssh/authorized_keys）</label>
          <textarea id="pu" rows="4">${esc(r.public)}</textarea>
          <label>私钥（已加密保存，此处仅显示一次）</label>
          <textarea id="pr" rows="10">${esc(r.private)}</textarea>
          <div class="modal-foot"><button class="btn primary" data-close>完成</button></div>`);
        setTimeout(() => { const t = $('#pu'); if (t) { t.select(); } }, 50);
      } catch (ex) { toast(ex.message, 'bad'); }
    };
  });
}

function keyImportDialog() {
  openModal(`<h3>导入私钥</h3>
    <label>名称</label><input id="ikName" placeholder="my-key">
    <label>私钥内容</label>
    <textarea id="ikPriv" rows="12" placeholder="-----BEGIN OPENSSH PRIVATE KEY-----&#10;..."></textarea>
    <div class="hint">支持 OpenSSH / RSA PEM / ECDSA / ED25519，可带口令</div>
    <div class="modal-foot">
      <button class="btn" data-close>取消</button>
      <button class="btn primary" id="ikGo">导入</button>
    </div>`, card => {
    $('#ikGo', card).onclick = async () => {
      try {
        await post('/api/keys', {
          name: $('#ikName', card).value.trim() || 'imported',
          private: $('#ikPriv', card).value,
        });
        await refreshKeys();
        toast('已导入', 'ok');
        closeModal();
        keysDialog();
      } catch (ex) { toast(ex.message, 'bad'); }
    };
  });
}

/* ── modal plumbing ─────────────────────────────────────────────── */
function openModal(html, onReady) {
  const m = $('#modal');
  $('#modalCard').innerHTML = html;
  m.classList.remove('hidden');
  $$('[data-close]', m).forEach(b => b.onclick = () => closeModal());
  m.onclick = e => { if (e.target === m) closeModal(); };
  if (onReady) setTimeout(() => onReady($('#modalCard')), 0);
}
function closeModal() {
  $('#modal').classList.add('hidden');
  $('#modalCard').innerHTML = '';
}

function confirmDel(msg, onYes, onNo) {
  openModal(`<h3>确认</h3>
    <p class="sub" style="white-space:pre-wrap">${esc(msg)}</p>
    <div class="modal-foot">
      <button class="btn" id="cfNo">取消</button>
      <button class="btn primary" id="cfYes">确定</button>
    </div>`, card => {
    $('#cfYes', card).onclick = () => { closeModal(); onYes && onYes(); };
    $('#cfNo', card).onclick = () => { closeModal(); onNo && onNo(); };
  });
}

/* ── global keys / resize ───────────────────────────────────────── */
window.addEventListener('resize', () => {
  const t = state.tabs.find(x => x.id === state.activeTab && x.kind === 'term');
  if (t && t.fit) { try { t.fit.fit(); } catch (_) {} }
});
window.addEventListener('keydown', e => {
  if (e.key === 'Escape') closeModal();
  if ((e.ctrlKey || e.metaKey) && e.key === 'b' && e.shiftKey) {
    $('#sidebar').classList.toggle('open');
  }
});

/* ── start ──────────────────────────────────────────────────────── */
(async () => {
  try {
    const me = await api('/api/me');
    if (me && me.user) { await boot(); return; }
  } catch (_) {}
  showLogin();
})();
