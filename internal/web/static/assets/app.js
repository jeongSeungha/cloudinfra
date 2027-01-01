// cloudinfra 웹 화면. /v1 API만 부른다. 화면에 넣는 값은 모두 textContent로 넣는다 (HTML로 해석하지 않는다).

const app = document.getElementById('app');
const store = window.sessionStorage; // 탭을 닫으면 로그인이 풀린다
let me = null; // {name}
let notice = ''; // 로그인 화면에 한 번 보여 줄 말
let reveal = null; // {key, text}: 방금 발급해서 한 번만 보여 줄 키. 화면에 올린 뒤 지운다.

// ── 도우미 ───────────────────────────────────────────────

function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') el.className = v;
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k === 'value') el.value = v;
    else el.setAttribute(k, v === true ? '' : v);
  }
  for (const c of children.flat()) {
    if (c == null || c === false) continue;
    el.append(c.nodeType ? c : document.createTextNode(String(c)));
  }
  return el;
}

class ApiError extends Error {
  constructor(status, code, message) { super(message); this.status = status; this.code = code; }
}

async function api(method, path, body, raw) {
  const headers = {};
  const token = store.getItem('token');
  if (token) headers.Authorization = 'Bearer ' + token;
  let payload = body;
  if (body != null && !raw) { headers['Content-Type'] = 'application/json'; payload = JSON.stringify(body); }
  let res;
  try {
    res = await fetch('/v1' + path, { method, headers, body: payload });
  } catch {
    throw new ApiError(0, 'network', '서버에 닿지 않습니다. 잠시 후 다시 시도하세요.');
  }
  if (!res.ok) {
    let e = {};
    try { e = (await res.json()).error || {}; } catch { /* 본문이 JSON이 아니다 */ }
    // 세션이 끝난 것(unauthorized)과 비밀번호가 틀린 것(bad_credentials)은 둘 다 401이다. 앞의 것만 로그인 화면으로 보낸다.
    if (res.status === 401 && e.code === 'unauthorized' && token) logout(false, '로그인이 끝났습니다. 다시 로그인하세요.');
    throw new ApiError(res.status, e.code || 'error', e.message || `요청이 실패했습니다 (${res.status}).`);
  }
  if (raw === 'response') return res;
  if (res.status === 204) return null;
  return res.json();
}

const enc = encodeURIComponent;
const objectPath = (bucket, key) => `/buckets/${enc(bucket)}/objects/${key.split('/').map(enc).join('/')}`;

function bytes(n) {
  if (n == null) return '모름';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0, v = n;
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
  return (i === 0 ? v : v.toFixed(v < 10 ? 2 : 1)) + ' ' + units[i];
}
const num = (n) => Number(n).toLocaleString('ko-KR');
function when(ms) {
  if (!ms) return '없음';
  return new Date(ms).toLocaleString('ko-KR', { year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' });
}

function note(text, kind) { return h('div', { class: 'note' + (kind ? ' ' + kind : ''), role: kind === 'error' ? 'alert' : 'status' }, text); }

// busy는 버튼을 누른 동안 다시 누르지 못하게 하고, 실패하면 box에 이유를 보여 준다.
async function busy(button, box, fn) {
  if (box) box.replaceChildren();
  button.disabled = true;
  try { return await fn(); }
  catch (e) { if (box) box.replaceChildren(note(e.message, 'error')); else throw e; }
  finally { button.disabled = false; }
}

function table(columns, rows, emptyText) {
  if (!rows.length) return h('p', { class: 'empty' }, emptyText);
  return h('div', { class: 'scroll' }, h('table', {},
    h('thead', {}, h('tr', {}, columns.map((c) => h('th', { class: c.cls }, c.title)))),
    h('tbody', {}, rows.map((r) => h('tr', {}, columns.map((c) => h('td', { class: c.cls }, c.cell(r))))))));
}

function confirmThen(text, fn) { if (window.confirm(text)) return fn(); }

function page(title, sub, ...content) {
  return [h('h1', {}, title), h('p', { class: 'sub' }, sub), ...content];
}

// 화면의 주소. 고객 화면은 맨 앞에(/databases), 운영자 화면은 /admin 아래에(/admin/accounts) 있다.
// 서버는 이 주소들에 모두 같은 페이지를 주고(internal/web의 screens), 어느 화면을 그릴지는 여기서 정한다.
const ADMIN = '/admin';
const segments = () => location.pathname.split('/').filter(Boolean).map((p) => { try { return decodeURIComponent(p); } catch { return p; } });
const inAdmin = () => segments()[0] === 'admin';

// go는 다른 화면으로 간다. replace를 주면 지금 주소를 기록에 남기지 않는다.
function go(path, replace) {
  if (location.pathname !== path || location.hash) history[replace ? 'replaceState' : 'pushState'](null, '', path);
  render();
}

// ── 로그인과 가입 ────────────────────────────────────────

function logout(call = true, say = '') {
  notice = say;
  if (call && store.getItem('token')) api('DELETE', '/sessions').catch(() => {});
  store.removeItem('token');
  const admin = (me && me.admin) || inAdmin();
  me = null;
  reveal = null;
  go(admin ? ADMIN + '/login' : '/login');
}

// admin이면 운영자 로그인 화면이다. 가입이 없고, 운영자 계정만 들어간다.
function authView(admin) {
  let mode = 'login';
  const box = h('div', {}, notice && note(notice));
  notice = '';
  const name = h('input', { autocomplete: 'username', required: true, autocapitalize: 'none', spellcheck: 'false' });
  const password = h('input', { type: 'password', autocomplete: 'current-password', required: true });
  const invite = h('input', { autocomplete: 'off', autocapitalize: 'none', spellcheck: 'false' });
  const inviteRow = h('label', { class: 'hide' }, '초대 코드', invite);
  const submit = h('button', { class: 'primary', type: 'submit' }, '로그인');
  const tabs = [h('button', { type: 'button', class: 'on' }, '로그인'), h('button', { type: 'button' }, '가입')];
  const set = (m) => {
    mode = m;
    tabs[0].classList.toggle('on', m === 'login');
    tabs[1].classList.toggle('on', m === 'signup');
    inviteRow.classList.toggle('hide', m === 'login');
    password.autocomplete = m === 'login' ? 'current-password' : 'new-password';
    submit.textContent = m === 'login' ? '로그인' : '가입';
    box.replaceChildren();
  };
  tabs[0].addEventListener('click', () => set('login'));
  tabs[1].addEventListener('click', () => set('signup'));

  const form = h('form', { onsubmit: (ev) => {
    ev.preventDefault();
    busy(submit, box, async () => {
      let firstKey = null;
      if (mode === 'signup') {
        const made = await api('POST', '/accounts', { name: name.value.trim(), password: password.value, invite: invite.value.trim() });
        firstKey = made.key;
      }
      const s = await api('POST', '/sessions', { name: name.value.trim(), password: password.value });
      store.setItem('token', s.token);
      me = await api('GET', '/account');
      if (admin && !me.admin) {
        // 운영자 입구로는 고객 계정이 들어가지 못한다. 틀린 비밀번호와 같은 말로 거절한다.
        api('DELETE', '/sessions').catch(() => {});
        store.removeItem('token');
        me = null;
        throw new Error('아이디 또는 비밀번호가 맞지 않습니다.');
      }
      if (firstKey) reveal = { key: firstKey, text: '가입됐습니다. 첫 API 키입니다. 지금만 볼 수 있으니 안전한 곳에 적어 두세요.' };
      go(me.admin ? ADMIN + '/status' : firstKey ? '/keys' : '/');
    });
  } },
    h('label', {}, '아이디', name),
    h('label', {}, '비밀번호 (8자 이상)', password),
    inviteRow, box, submit);

  if (admin) {
    return h('div', { class: 'auth' },
      h('div', { class: 'brand' }, 'cloudinfra', h('small', {}, '운영자 화면')),
      h('div', { class: 'card' }, form),
      h('p', { class: 'muted' }, '운영자 계정으로 로그인합니다. 아이디는 대소문자까지 그대로 넣습니다.'));
  }
  return h('div', { class: 'auth' },
    h('div', { class: 'brand' }, 'cloudinfra', h('small', {}, '데이터베이스와 파일 저장소')),
    h('div', { class: 'card' }, h('div', { class: 'tabs' }, tabs), form),
    h('p', { class: 'muted' }, '가입에는 운영자에게 받은 초대 코드가 필요합니다.'));
}

// ── 개요: 사용량과 한도 ──────────────────────────────────

function meterCard(label, value, unit, used, limit, foot) {
  const ratio = limit > 0 ? Math.min(1, used / limit) : 0;
  const bar = h('i');
  bar.style.width = (ratio * 100).toFixed(1) + '%';
  const cls = ratio >= 0.95 ? ' bad' : ratio >= 0.8 ? ' warn' : '';
  return h('div', { class: 'card stat' },
    h('div', { class: 'label' }, label),
    h('div', { class: 'value' }, value, unit && h('small', {}, unit)),
    h('div', { class: 'meter' + cls, role: 'meter', 'aria-valuemin': 0, 'aria-valuemax': limit, 'aria-valuenow': used, 'aria-label': label }, bar),
    h('div', { class: 'foot' }, foot));
}

const SVG = 'http://www.w3.org/2000/svg';
function s(tag, attrs, text) {
  const el = document.createElementNS(SVG, tag);
  for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, v);
  if (text != null) el.textContent = text;
  return el;
}

// 날짜별 요청 수 막대 그래프. 값이 하나뿐인 계열이라 범례를 두지 않고, 같은 내용을 아래 표로도 보여 준다.
function requestsChart(days) {
  const W = 720, H = 200, L = 44, R = 8, T = 10, B = 24;
  const max = Math.max(1, ...days.map((d) => d.requests));
  const step = niceStep(max / 4);
  const top = Math.ceil(max / step) * step;
  const y = (v) => T + (H - T - B) * (1 - v / top);
  const slot = (W - L - R) / days.length;
  const bw = Math.min(28, slot * 0.6);
  const svg = s('svg', { viewBox: `0 0 ${W} ${H}`, role: 'img', 'aria-label': '날짜별 요청 수' });
  for (let v = 0; v <= top; v += step) {
    svg.append(s('line', { class: 'grid-line', x1: L, x2: W - R, y1: y(v), y2: y(v) }));
    svg.append(s('text', { class: 'axis', x: L - 6, y: y(v) + 4, 'text-anchor': 'end' }, num(v)));
  }
  const wrap = h('div', { class: 'chart' }, svg);
  const tip = h('div', { class: 'tip hide' });
  wrap.append(tip);
  const every = Math.ceil(days.length / 7);
  days.forEach((d, i) => {
    const cx = L + slot * i + slot / 2;
    const top0 = y(d.requests), height = Math.max(d.requests > 0 ? 2 : 0, y(0) - top0);
    const hit = s('rect', { class: 'hit', x: L + slot * i, y: T, width: slot, height: H - T - B });
    // 위쪽 모서리만 둥글게: 막대는 바닥선에 붙어 있다
    const r = Math.min(4, bw / 2, height);
    const x0 = cx - bw / 2, yb = y(0), yt = yb - height;
    const bar = s('path', { class: 'bar', d: `M${x0},${yb} V${yt + r} Q${x0},${yt} ${x0 + r},${yt} H${x0 + bw - r} Q${x0 + bw},${yt} ${x0 + bw},${yt + r} V${yb} Z` });
    hit.addEventListener('mouseenter', () => {
      tip.textContent = `${d.day} · 요청 ${num(d.requests)}회 · 받음 ${bytes(d.bytes_in)} · 보냄 ${bytes(d.bytes_out)}`;
      tip.classList.remove('hide');
      const box = svg.getBoundingClientRect();
      tip.style.left = (cx / W) * box.width + 'px';
      tip.style.top = (Math.min(top0, yb - 8) / H) * box.height - 6 + 'px';
    });
    hit.addEventListener('mouseleave', () => tip.classList.add('hide'));
    svg.append(hit, bar);
    if (i % every === 0 || i === days.length - 1) svg.append(s('text', { class: 'axis', x: cx, y: H - 6, 'text-anchor': 'middle' }, d.day.slice(5)));
  });
  return wrap;
}
function niceStep(raw) {
  const p = Math.pow(10, Math.floor(Math.log10(Math.max(raw, 1))));
  const f = raw / p;
  return Math.max(1, (f <= 1 ? 1 : f <= 2 ? 2 : f <= 5 ? 5 : 10) * p);
}

// 사용량이 없는 날도 0으로 채워 최근 14일을 만든다. 서버가 날짜를 UTC로 나누므로 여기서도 UTC로 센다.
function lastDays(daily, n) {
  const by = new Map(daily.map((d) => [d.day, d]));
  const out = [];
  const now = new Date();
  for (let i = n - 1; i >= 0; i--) {
    const day = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() - i)).toISOString().slice(0, 10);
    out.push(by.get(day) || { day, requests: 0, bytes_in: 0, bytes_out: 0 });
  }
  return out;
}

async function overviewView() {
  const u = await api('GET', '/usage');
  const days = lastDays(u.daily, 14);
  const today = days[days.length - 1];
  const total = days.reduce((a, d) => a + d.requests, 0);
  const used = u.daily.filter((d) => d.requests > 0);
  return page('개요', '지금 쓰고 있는 양과 한도입니다.',
    h('div', { class: 'grid' },
      meterCard('데이터베이스', u.databases.count, `/ ${u.databases.limit_count}개`, u.databases.count, u.databases.limit_count,
        `합계 ${bytes(u.databases.bytes)} · 하나에 ${bytes(u.databases.limit_bytes_each)}까지`),
      meterCard('파일 저장소', bytes(u.storage.bytes), `/ ${bytes(u.storage.limit_bytes)}`, u.storage.bytes, u.storage.limit_bytes,
        `${(u.storage.limit_bytes ? (u.storage.bytes / u.storage.limit_bytes) * 100 : 0).toFixed(1)}% 사용`),
      h('div', { class: 'card stat' },
        h('div', { class: 'label' }, '오늘의 요청'),
        h('div', { class: 'value' }, num(today.requests), h('small', {}, '회')),
        h('div', { class: 'foot' }, `분당 ${num(u.requests.limit_per_minute)}회까지 · 받음 ${bytes(today.bytes_in)} · 보냄 ${bytes(today.bytes_out)}`))),
    h('div', { class: 'card' },
      h('div', { class: 'row between' }, h('h2', {}, '날짜별 요청 수 (최근 14일)'), h('span', { class: 'muted' }, `합계 ${num(total)}회 · 날짜는 UTC 기준`)),
      requestsChart(days)),
    h('div', { class: 'card' },
      h('h2', {}, '날짜별 사용량 (최근 30일)'),
      table([
        { title: '날짜 (UTC)', cell: (d) => d.day },
        { title: '요청', cls: 'num', cell: (d) => num(d.requests) },
        { title: '받은 양', cls: 'num', cell: (d) => bytes(d.bytes_in) },
        { title: '보낸 양', cls: 'num', cell: (d) => bytes(d.bytes_out) },
      ], used, '아직 사용 기록이 없습니다.')));
}

// ── 데이터베이스 ─────────────────────────────────────────

const ENGINE = { sqlite: 'SQLite', mariadb: 'MariaDB' };

async function databasesView() {
  const { databases, engines = ['sqlite'] } = await api('GET', '/databases');
  const box = h('div');
  const engine = h('select', { 'aria-label': '엔진' }, engines.map((e) => h('option', { value: e }, ENGINE[e] || e)));
  const name = h('input', { placeholder: '이름 (소문자, 숫자, -, _)', required: true, autocapitalize: 'none', spellcheck: 'false', 'aria-label': '새 데이터베이스 이름' });
  const add = h('button', { class: 'primary', type: 'submit' }, '만들기');
  // MariaDB 엔진은 만들 때 직접 접속 계정을 함께 정할 수 있다 (선택). 나중에 DB 화면에서 정하거나 바꿔도 된다.
  const user = h('input', { placeholder: '직접 접속 계정 이름 (선택)', autocapitalize: 'none', spellcheck: 'false', autocomplete: 'off', maxlength: 32, 'aria-label': '직접 접속 계정 이름' });
  const pass = h('input', { type: 'password', placeholder: '그 계정의 비밀번호 (8자 이상)', autocomplete: 'new-password', maxlength: 128, 'aria-label': '직접 접속 계정의 비밀번호' });
  const login = h('div', { class: 'row inline gap-y' }, user, pass);
  const sync = () => { login.hidden = engine.value !== 'mariadb'; };
  engine.addEventListener('change', sync);
  sync();
  const create = async () => {
    const body = { name: name.value.trim(), engine: engine.value };
    if (!login.hidden && (user.value.trim() || pass.value)) { body.user = user.value.trim(); body.password = pass.value; }
    await api('POST', '/databases', body);
    render();
  };
  return page('데이터베이스', engines.length > 1 ? '만들 때 엔진을 고릅니다. 엔진마다 SQL 문법이 다릅니다. SQL은 HTTP API로 보내고, MariaDB 엔진은 MySQL 클라이언트로 직접 붙을 수도 있습니다.' : 'SQLite 데이터베이스입니다. SQL을 HTTP API로 보내 씁니다.',
    h('div', { class: 'card' },
      h('form', { onsubmit: (ev) => { ev.preventDefault(); busy(add, box, create); } },
        h('div', { class: 'row inline' }, name, engines.length > 1 ? engine : null), login, h('div', { class: 'row' }, add)),
      box),
    h('div', { class: 'card' }, table([
      { title: '이름', cell: (d) => h('a', { href: '/databases/' + d.id }, d.name) },
      { title: 'ID', cell: (d) => h('code', {}, d.id) },
      { title: '엔진', cell: (d) => h('span', { class: 'tag' }, ENGINE[d.engine] || d.engine) },
      { title: '주 노드', cell: (d) => h('span', { class: 'tag' }, d.node) },
      { title: '크기', cls: 'num', cell: (d) => bytes(d.bytes) },
      { title: '만든 때', cls: 'nw', cell: (d) => when(d.created_at) },
      { title: '', cls: 'act', cell: (d) => h('button', { class: 'danger', onclick: (ev) => confirmThen(`데이터베이스 "${d.name}"을(를) 지웁니다. 안의 데이터가 모두 없어지고 되돌릴 수 없습니다.`, () => busy(ev.target, box, async () => { await api('DELETE', '/databases/' + d.id); render(); })) }, '지우기') },
    ], databases, '아직 데이터베이스가 없습니다. 위에서 이름을 정해 만드세요.')));
}

function cellText(v) {
  if (v === null) return h('span', { class: 'muted' }, 'NULL');
  if (typeof v === 'object' && v.$blob != null) return h('span', { class: 'muted' }, `[이진 값 ${bytes(Math.floor(v.$blob.length * 3 / 4))}]`);
  return String(v);
}

async function databaseView(id) {
  const { databases } = await api('GET', '/databases');
  const db = databases.find((d) => d.id === id);
  if (!db) return page('데이터베이스', '', note('없는 데이터베이스입니다.', 'error'), h('a', { href: '/databases' }, '목록으로'));

  const out = h('div');
  const sql = h('textarea', { spellcheck: 'false', 'aria-label': 'SQL', placeholder: db.engine === 'mariadb' ? 'SHOW TABLES' : "SELECT name FROM sqlite_master WHERE type = 'table'" });
  sql.value = store.getItem('sql:' + id) || '';
  const run = h('button', { class: 'primary' }, '실행');
  const exec = () => busy(run, out, async () => {
    store.setItem('sql:' + id, sql.value);
    const t0 = performance.now();
    const r = await api('POST', `/databases/${id}/query`, { sql: sql.value });
    const took = Math.round(performance.now() - t0);
    if (r.columns.length) {
      out.replaceChildren(
        h('p', { class: 'muted' }, `${num(r.rows.length)}행 · ${took}ms` + (r.truncated ? ' · 결과가 잘렸습니다 (한 번에 1,000행까지)' : '')),
        table(r.columns.map((c, i) => ({ title: c, cell: (row) => cellText(row[i]) })), r.rows, '결과가 없습니다.'));
    } else {
      out.replaceChildren(note(`실행했습니다. 바뀐 행 ${num(r.changes)}개 · ${took}ms`));
    }
  });
  run.addEventListener('click', exec);
  sql.addEventListener('keydown', (ev) => { if ((ev.metaKey || ev.ctrlKey) && ev.key === 'Enter') { ev.preventDefault(); exec(); } });

  const repl = h('div', {}, h('p', { class: 'muted' }, '확인하는 중…'));
  const showRepl = (r) => repl.replaceChildren(
    h('p', { class: 'muted' }, `주 노드 ${r.node} · 세대 ${r.epoch} · 쓰기 ${num(r.seq)}번째까지`),
    table([
      { title: '복제본이 있는 노드', cell: (c) => c.node },
      { title: '노드', cell: (c) => h('span', { class: 'tag ' + (c.alive ? 'good' : 'bad') }, c.alive ? '살아 있음' : '응답 없음') },
      { title: '복제본', cell: (c) => !c.alive ? h('span', { class: 'muted' }, '확인할 수 없음')
        : h('span', { class: 'tag ' + (c.identical ? 'good' : 'warn') }, c.identical ? (db.engine === 'mariadb' ? '주 노드를 따라옴' : '주 노드와 같음') : (c.in_sync ? '내용이 다름' : '뒤처짐')) },
    ], r.copies, '다른 노드가 없습니다. 이 서버는 혼자 돌고 있어 복제하지 않습니다.'),
    db.engine === 'mariadb' ? h('p', { class: 'muted' }, 'MariaDB는 데이터베이스마다가 아니라 서버 전체를 복제합니다. 위의 상태는 MariaDB 전체의 상태입니다.') : null);
  api('GET', `/databases/${id}/replication`).then(showRepl).catch((e) => repl.replaceChildren(note(e.message, 'error')));
  const fix = h('button', { onclick: () => busy(fix, repl, async () => showRepl(await api('POST', `/databases/${id}/replication`))) }, '다시 맞추기');

  return page(db.name, `ID ${db.id} · ${ENGINE[db.engine] || db.engine} · 주 노드 ${db.node} · ${bytes(db.bytes)}`,
    db.engine === 'mariadb' ? directCard(id) : null,
    h('div', { class: 'card' },
      h('h2', {}, 'SQL 실행'),
      sql,
      h('div', { class: 'row' }, run, h('span', { class: 'muted' }, 'Ctrl+Enter 또는 ⌘+Enter · 한 번에 한 문장 · 5초 안에 끝나야 합니다')),
      h('div', {}, h('p', {}), out)),
    h('div', { class: 'card' },
      h('div', { class: 'row between' }, h('h2', {}, '복제'), fix),
      repl));
}

// directCard는 MariaDB 클라이언트로 직접 붙을 때 쓰는 주소와 계정을 보여 주고, 계정의 이름과 비밀번호를 정하게 한다.
// 비밀번호는 사용자가 정하고 서버는 해시만 갖는다. 그래서 다시 보여 줄 수 없고, 잊었으면 새로 정한다.
function directCard(id) {
  const box = h('div');
  const msg = h('div');
  const draw = (c, saved) => {
    const user = h('input', { value: c.user || '', placeholder: '계정 이름 (소문자로 시작, 소문자·숫자·_ 3~32자)', required: true, autocapitalize: 'none', spellcheck: 'false', autocomplete: 'off', maxlength: 32, pattern: '[a-z][a-z0-9_]{2,31}', 'aria-label': '직접 접속 계정 이름' });
    const pass = h('input', { type: 'password', placeholder: c.user ? '새 비밀번호 (8자 이상)' : '비밀번호 (8자 이상)', required: true, minlength: 8, maxlength: 128, autocomplete: 'new-password', 'aria-label': '직접 접속 계정의 비밀번호' });
    const save = h('button', { class: 'primary', type: 'submit' }, c.user ? '바꾸기' : '계정 만들기');
    const drop = c.user ? h('button', { class: 'danger', type: 'button', onclick: () => confirmThen(`직접 접속 계정 "${c.user}"을(를) 지웁니다. 이 계정으로 붙어 있는 연결은 끊깁니다. HTTP API는 그대로 됩니다.`,
      () => busy(drop, msg, async () => { await api('DELETE', `/databases/${id}/connection`); draw({ ...c, user: '' }); })) }, '계정 지우기') : null;
    const form = h('form', { class: 'row inline', onsubmit: (ev) => { ev.preventDefault(); busy(save, msg, async () => {
      draw(await api('PUT', `/databases/${id}/connection`, { user: user.value.trim(), password: pass.value }), true);
    }); } }, user, pass, save, drop);
    const rows = [['주소', c.host], ['포트', String(c.port)], ['데이터베이스', c.database], ['계정', c.user || '(아직 정하지 않음)'],
      ['암호화', c.tls ? 'TLS 필수 (도구에서 SSL/TLS를 켜세요)' : '없음 (내부망에서만 쓰세요)']];
    const ca = c.ca ? h('p', { class: 'muted' }, '이 서버의 인증서는 자체 인증 기관이 서명했습니다. ',
      h('a', { href: '/v1/tls/ca', download: 'cloudinfra-ca.pem' }, '인증 기관의 인증서(cloudinfra-ca.pem)'),
      '를 내려받아 접속 도구의 CA 인증서 칸에 넣으면, 붙는 서버가 진짜인지 도구가 확인합니다.') : null;
    box.replaceChildren(
      table([{ title: '항목', cell: (r) => r[0] }, { title: '값', cell: (r) => h('code', {}, r[1]) }], rows, ''),
      c.user ? secretBox(`mysql://${c.user}@${c.host}:${c.port}/${c.database}`, '접속 URL (비밀번호는 들어 있지 않습니다. 도구에 따로 넣으세요)') : null,
      ca,
      h('p', { class: 'muted' }, c.user
        ? '이름이나 비밀번호를 바꾸면 지금 붙어 있는 연결은 끊깁니다. 비밀번호는 서버가 원문을 갖고 있지 않아 다시 볼 수 없습니다. 잊었으면 새로 정하세요.'
        : '계정 이름과 비밀번호를 정하면 MySQL·MariaDB 드라이버나 DBeaver 같은 도구로 바로 붙을 수 있습니다. 정하기 전에는 직접 붙을 수 없습니다.'),
      form,
      h('p', { class: 'muted' }, '한 문장은 30초 안에 끝나야 하고, 연결은 8개까지 열 수 있습니다. 다른 노드에 복제하지 못한 쓰기는 10초 뒤에 끊깁니다. 어느 노드의 주소로 붙어도 주 노드로 이어집니다.'));
    msg.replaceChildren(saved ? note('저장했습니다. 정한 비밀번호로 붙으세요.') : '');
  };
  api('GET', `/databases/${id}/connection`).then((c) => draw(c), (e) => box.replaceChildren(note(e.message, 'error')));
  return h('div', { class: 'card' }, h('h2', {}, '직접 접속'), box, msg);
}

// ── 파일 저장소 ──────────────────────────────────────────

async function bucketsView() {
  const { buckets } = await api('GET', '/buckets');
  const box = h('div');
  const name = h('input', { placeholder: '이름 (소문자, 숫자, - 로 3~40자)', required: true, autocapitalize: 'none', spellcheck: 'false', 'aria-label': '새 버킷 이름' });
  const add = h('button', { class: 'primary', type: 'submit' }, '만들기');
  return page('파일 저장소', '버킷은 파일을 담는 통입니다. 파일은 모든 노드에 복제됩니다.',
    h('div', { class: 'card' },
      h('form', { class: 'row inline', onsubmit: (ev) => { ev.preventDefault(); busy(add, box, async () => { await api('PUT', '/buckets/' + enc(name.value.trim())); render(); }); } }, name, add),
      box),
    h('div', { class: 'card' }, table([
      { title: '이름', cell: (b) => h('a', { href: '/files/' + enc(b.name) }, b.name) },
      { title: '만든 때', cls: 'nw', cell: (b) => when(b.created_at) },
      { title: '', cls: 'act', cell: (b) => h('button', { class: 'danger', onclick: (ev) => confirmThen(`버킷 "${b.name}"을(를) 지웁니다.`, () => busy(ev.target, box, async () => { await api('DELETE', '/buckets/' + enc(b.name)); render(); })) }, '지우기') },
    ], buckets, '아직 버킷이 없습니다. 위에서 이름을 정해 만드세요.')));
}

async function bucketView(bucket) {
  const list = await api('GET', `/buckets/${enc(bucket)}/objects?limit=200`);
  const box = h('div');
  const file = h('input', { type: 'file', 'aria-label': '올릴 파일' });
  const prefix = h('input', { placeholder: '폴더 (선택, 예: 2026/사진)', autocapitalize: 'none', spellcheck: 'false', 'aria-label': '폴더' });
  const up = h('button', { class: 'primary', type: 'submit' }, '올리기');
  const upload = () => busy(up, box, async () => {
    const f = file.files[0];
    if (!f) throw new Error('올릴 파일을 고르세요.');
    const folder = prefix.value.trim().replace(/^\/+|\/+$/g, '');
    const key = (folder ? folder + '/' : '') + f.name;
    await api('PUT', objectPath(bucket, key), f, true);
    render();
  });
  const download = (o, button) => busy(button, box, async () => {
    const res = await api('GET', objectPath(bucket, o.key), null, 'response');
    const url = URL.createObjectURL(await res.blob());
    const a = h('a', { href: url, download: o.key.split('/').pop() });
    document.body.append(a); a.click(); a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 10_000);
  });

  const repl = h('span', { class: 'muted' }, '복제 상태를 확인하는 중…');
  api('GET', `/buckets/${enc(bucket)}/replication`).then((r) => {
    repl.replaceChildren(...r.nodes.map((n) => h('span', { class: 'tag ' + (!n.alive || n.missing == null ? 'bad' : n.missing === 0 ? 'good' : 'warn') },
      `${n.node}: ` + (!n.alive || n.missing == null ? '응답 없음' : n.missing === 0 ? '모두 있음' : `${n.missing}개 없음`))), ' ');
    repl.className = 'row';
  }).catch((e) => { repl.textContent = e.message; });

  return page(bucket, '',
    h('div', { class: 'crumb' }, h('a', { href: '/files' }, '파일 저장소'), ' / ', bucket),
    h('div', { class: 'card' },
      h('h2', {}, '파일 올리기'),
      h('form', { class: 'row inline', onsubmit: (ev) => { ev.preventDefault(); upload(); } }, file, prefix, up),
      h('p', { class: 'muted' }, '같은 이름으로 올리면 덮어씁니다. 파일 하나는 50MB까지입니다.'),
      box),
    h('div', { class: 'card' },
      h('div', { class: 'row between' }, h('h2', {}, `파일 ${num(list.objects.length)}개` + (list.next ? ' (처음 200개)' : '')), repl),
      table([
        { title: '이름', cell: (o) => o.key },
        { title: '크기', cls: 'num', cell: (o) => bytes(o.size) },
        { title: '종류', cell: (o) => h('span', { class: 'muted' }, o.content_type) },
        { title: '올린 때', cls: 'nw', cell: (o) => when(o.created_at) },
        { title: '', cls: 'act', cell: (o) => h('span', { class: 'row' },
          h('button', { onclick: (ev) => download(o, ev.target) }, '받기'),
          h('button', { class: 'danger', onclick: (ev) => confirmThen(`"${o.key}"을(를) 지웁니다.`, () => busy(ev.target, box, async () => { await api('DELETE', objectPath(bucket, o.key)); render(); })) }, '지우기')) },
      ], list.objects, '아직 파일이 없습니다.')));
}

// ── API 키 ───────────────────────────────────────────────

// copyText는 글자를 클립보드에 넣는다. 넣었으면 참을 돌려준다.
// 브라우저는 navigator.clipboard를 HTTPS와 localhost에서만 연다. 내부망 주소에 HTTP로 열면 없으므로,
// 그때는 화면 밖의 입력 칸에 글자를 넣고 선택해서 복사하는 옛 방식을 쓴다.
async function copyText(text) {
  if (navigator.clipboard && window.isSecureContext) {
    try { await navigator.clipboard.writeText(text); return true; } catch { /* 권한이 없으면 아래로 */ }
  }
  const area = h('textarea', { class: 'offscreen', readonly: true, 'aria-hidden': 'true', tabindex: '-1' });
  area.value = text;
  document.body.append(area);
  area.select();
  area.setSelectionRange(0, text.length);
  let ok = false;
  try { ok = document.execCommand('copy'); } catch { ok = false; }
  area.remove();
  return ok;
}

function secretBox(key, text) {
  const code = h('code', {}, key);
  const copy = h('button', { onclick: async () => {
    if (await copyText(key)) { copy.textContent = '복사됨'; return; }
    // 복사하지 못했다. 글자를 선택해 두고 직접 복사하게 한다. 조용히 넘어가면 다른 값이 붙여넣어진다.
    const range = document.createRange();
    range.selectNodeContents(code);
    const sel = window.getSelection();
    sel.removeAllRanges();
    sel.addRange(range);
    copy.textContent = '복사 실패';
    hint.textContent = '복사하지 못했습니다. 선택된 글자를 직접 복사하세요 (Ctrl+C, 휴대폰은 길게 눌러 복사).';
  } }, '복사');
  const hint = h('div', { class: 'copy-hint', role: 'alert' });
  return h('div', { class: 'note' }, text, h('div', { class: 'secret' }, code, copy), hint);
}

async function keysView() {
  const { keys } = await api('GET', '/keys');
  const box = h('div');
  if (reveal) box.append(secretBox(reveal.key, reveal.text));
  const label = h('input', { placeholder: '용도 (예: 내 블로그 서버)', maxlength: 60, 'aria-label': '키의 용도' });
  const add = h('button', { class: 'primary', type: 'submit' }, '새 키 발급');
  return page('API 키', '프로그램이 이 서비스를 부를 때 쓰는 열쇠입니다. 키를 가진 쪽은 이 계정의 모든 데이터를 읽고 바꿀 수 있습니다.',
    h('div', { class: 'card' },
      h('form', { class: 'row inline', onsubmit: (ev) => { ev.preventDefault(); busy(add, box, async () => {
        const made = await api('POST', '/keys', { label: label.value.trim() });
        reveal = { key: made.key, text: '새 키입니다. 지금만 볼 수 있으니 안전한 곳에 적어 두세요.' };
        render();
      }); } }, label, add),
      box),
    h('div', { class: 'card' }, table([
      { title: '용도', cell: (k) => k.label || h('span', { class: 'muted' }, '(없음)') },
      { title: 'ID', cell: (k) => h('code', {}, k.id) },
      { title: '만든 때', cls: 'nw', cell: (k) => when(k.created_at) },
      { title: '마지막으로 쓴 때', cls: 'nw', cell: (k) => when(k.last_used_at) },
      { title: '', cls: 'act', cell: (k) => h('button', { class: 'danger', onclick: (ev) => confirmThen('이 키를 폐기합니다. 이 키를 쓰는 프로그램은 바로 거절당합니다.', () => busy(ev.target, box, async () => { await api('DELETE', '/keys/' + k.id); render(); })) }, '폐기') },
    ], keys, '키가 없습니다.')));
}

// ── 노드 ─────────────────────────────────────────────────

async function nodesView() {
  const { nodes } = await api('GET', '/nodes');
  const alive = nodes.filter((n) => n.alive).length;
  return page('노드', '이 서비스를 이루는 장비들입니다. 과반수가 살아 있어야 서비스가 됩니다.',
    h('div', { class: 'card' },
      h('p', {}, `${nodes.length}대 가운데 ${alive}대가 살아 있습니다.`),
      table([
        { title: '이름', cell: (n) => n.name + (n.self ? ' (지금 이 화면을 보여 주는 노드)' : '') },
        { title: '상태', cell: (n) => h('span', { class: 'tag ' + (n.alive ? 'good' : 'bad') }, n.alive ? '살아 있음' : '응답 없음') },
        { title: '역할', cell: (n) => n.leader ? h('span', { class: 'tag' }, '합의 리더') : '' },
        { title: '버전', cell: (n) => n.version ? h('code', {}, n.version) : (n.alive ? '알 수 없음' : '') },
      ], nodes, '노드가 없습니다.'),
      versionNote(nodes)));
}

// versionNote는 살아 있는 노드끼리 버전이 다르면 알려 준다. 노드를 하나씩 올리는 도중이 아니라면 모두 같은 버전이어야 한다.
function versionNote(nodes) {
  const versions = new Set(nodes.filter((n) => n.alive).map((n) => n.version || '알 수 없음'));
  if (versions.size < 2) return null;
  return h('p', { class: 'muted' }, '노드마다 버전이 다릅니다. 올리는 중이 아니라면 모든 노드를 같은 버전으로 맞추세요.');
}

// ── 계정 ─────────────────────────────────────────────────

async function accountView() {
  const a = await api('GET', '/account');
  const box = h('div');
  const cur = h('input', { type: 'password', autocomplete: 'current-password', required: true });
  const next = h('input', { type: 'password', autocomplete: 'new-password', required: true, minlength: 8 });
  const save = h('button', { class: 'primary', type: 'submit' }, '비밀번호 바꾸기');
  return page('계정', `아이디 ${a.name} · 가입 ${when(a.created_at)}`,
    h('div', { class: 'card' },
      h('h2', {}, '비밀번호 바꾸기'),
      h('form', { onsubmit: (ev) => { ev.preventDefault(); busy(save, box, async () => {
        await api('POST', '/account/password', { password: cur.value, new_password: next.value });
        logout(false, '비밀번호를 바꿨습니다. 새 비밀번호로 다시 로그인하세요.');
      }); } },
        h('label', {}, '지금 비밀번호', cur),
        h('label', {}, '새 비밀번호 (8자 이상)', next),
        box, save),
      h('p', { class: 'muted' }, me && me.admin ? '바꾸면 모든 기기에서 로그인이 풀립니다. 비밀번호를 잊었으면 서버가 도는 기기에서 cloudinfra operator 명령으로 다시 정합니다.' : '바꾸면 모든 기기에서 로그인이 풀립니다. 이미 발급한 API 키는 그대로 쓸 수 있습니다.')));
}

// ── 관리 (운영자만) ──────────────────────────────────────

const MB = 1024 * 1024;

// securityCard는 막은 주소와 최근에 있었던 일을 보여 주고, 주소를 막고 풀게 한다.
const EVENT_NAMES = {
  direct_denied: '직접 접속 로그인 실패', auto_block: '자동으로 막음', direct_blocked: '막힌 주소의 직접 접속',
  direct_too_many: '직접 접속: 동시 연결 초과', direct_too_fast: '직접 접속: 너무 잦은 접속',
  login_failed: '웹 로그인 실패', http_blocked: '막힌 주소의 웹 접근', admin_block: '관리자가 막음', admin_unblock: '관리자가 풂',
};
function securityCard() {
  const box = h('div', {}, h('p', { class: 'muted' }, '불러오는 중…'));
  const msg = h('div');
  const draw = async () => {
    const s = await api('GET', '/admin/security');
    const d = s.direct;
    const addr = h('input', { placeholder: 'IP 또는 대역 (예: 203.0.113.7, 203.0.113.0/24)', required: true, autocapitalize: 'none', spellcheck: 'false', 'aria-label': '막을 주소' });
    const hours = h('input', { type: 'number', min: 0, step: 1, placeholder: '시간 (비우면 풀 때까지)', 'aria-label': '막을 시간' });
    const reason = h('input', { placeholder: '까닭 (선택)', maxlength: 200, 'aria-label': '막는 까닭' });
    const add = h('button', { class: 'primary', type: 'submit' }, '막기');
    const unblock = (b, button) => confirmThen(`${b.addr}을(를) 풉니다.`,
      () => busy(button, msg, async () => { await api('DELETE', `/admin/blocks?addr=${encodeURIComponent(b.addr)}`); await draw(); }));
    box.replaceChildren(
      h('p', { class: 'muted' }, `직접 접속에서 ${Math.round(d.fail_window_seconds / 60)}분 안에 ${d.fails}번 로그인에 실패한 주소는 ${Math.round(d.ban_seconds / 60)}분 동안 자동으로 막습니다 (직접 접속만). 한 주소는 동시에 ${d.conns_per_ip}개, 1분에 ${d.conns_per_minute}번까지 붙을 수 있습니다. 관리자가 막은 주소는 웹 화면과 API도 막습니다. 지금 접속한 주소: ${s.your_ip}`),
      h('form', { class: 'row inline', onsubmit: (ev) => { ev.preventDefault(); busy(add, msg, async () => {
        await api('POST', '/admin/blocks', { addr: addr.value.trim(), hours: Math.max(0, Math.round(Number(hours.value) || 0)), reason: reason.value.trim() });
        await draw();
      }); } }, addr, hours, reason, add),
      msg,
      h('h2', {}, '막은 주소'),
      table([
        { title: '주소', cls: 'nw', cell: (b) => h('code', {}, b.addr) },
        { title: '막은 쪽', cell: (b) => b.auto ? h('span', { class: 'tag' }, '자동') : b.by },
        { title: '까닭', cell: (b) => b.reason || '' },
        { title: '막은 때', cls: 'nw', cell: (b) => when(b.created * 1000) },
        { title: '풀리는 때', cls: 'nw', cell: (b) => b.until ? when(b.until * 1000) : '풀 때까지' },
        { title: '', cls: 'act', cell: (b) => h('button', { onclick: (ev) => unblock(b, ev.target) }, '풀기') },
      ], s.blocks, '막은 주소가 없습니다.'),
      h('h2', {}, `최근 기록 (노드 ${s.node})`),
      h('p', { class: 'muted' }, '이 노드가 본 것만 나오고, 서버를 다시 띄우면 비워집니다. 같은 내용이 서버의 로그에도 남습니다.'),
      table([
        { title: '때', cls: 'nw', cell: (e) => when(e.at * 1000) },
        { title: '일', cell: (e) => EVENT_NAMES[e.kind] || e.kind },
        { title: '주소', cls: 'nw', cell: (e) => h('code', {}, e.ip) },
        { title: '내용', cell: (e) => e.detail || '' },
        { title: '횟수', cls: 'num', cell: (e) => num(e.count) },
      ], s.events, '기록이 없습니다.'));
  };
  draw().catch((err) => box.replaceChildren(note(err.message || String(err))));
  return h('div', { class: 'card' }, h('h2', {}, '보안'), box);
}

async function adminView() {
  const { accounts } = await api('GET', '/admin/accounts');
  const box = h('div');
  const detail = h('div');
  const customers = accounts.filter((a) => !a.admin);
  const active = customers.filter((a) => !a.suspended).length;
  const dash = () => h('span', { class: 'muted' }, '—');

  const open = (a) => {
    const msg = h('div');
    // 빈칸은 기본값을 쓴다는 뜻이다. 서버에는 0으로 보낸다.
    const field = (label, value, unit) => {
      const input = h('input', { type: 'number', min: 0, step: 1, value: value || '', placeholder: '기본값', 'aria-label': label });
      return [h('label', {}, `${label}${unit ? ' (' + unit + ')' : ''}`, input), input];
    };
    const [l1, dbs] = field('데이터베이스 개수', a.own_limits.databases);
    const [l2, dbMB] = field('데이터베이스 하나의 크기', a.own_limits.database_bytes / MB, 'MB');
    const [l3, stMB] = field('파일 저장소', a.own_limits.storage_bytes / MB, 'MB');
    const [l4, rpm] = field('분당 요청', a.own_limits.requests_per_minute, '회');
    const save = h('button', { class: 'primary', type: 'submit' }, '한도 저장');
    const n = (input) => Math.max(0, Math.round(Number(input.value) || 0));
    const pw = h('input', { type: 'password', autocomplete: 'new-password', minlength: 8, required: true, 'aria-label': '새 비밀번호' });
    const reset = h('button', { type: 'submit' }, '비밀번호 재설정');
    detail.replaceChildren(h('div', { class: 'card' },
      h('div', { class: 'row between' }, h('h2', {}, `${a.name}의 설정`), h('button', { class: 'link', onclick: () => detail.replaceChildren() }, '닫기')),
      ...(a.admin ? [h('p', { class: 'muted' }, '운영자 계정입니다. 데이터베이스와 파일 저장소를 갖지 않아 한도가 없습니다.')] : [
        h('p', { class: 'muted' }, `지금 적용되는 한도: 데이터베이스 ${a.limits.databases}개 · 하나에 ${bytes(a.limits.database_bytes)} · 파일 ${bytes(a.limits.storage_bytes)} · 분당 ${num(a.limits.requests_per_minute)}회. 빈칸은 기본값입니다.`),
        h('form', { onsubmit: (ev) => { ev.preventDefault(); busy(save, msg, async () => {
          await api('PUT', `/admin/accounts/${a.id}/limits`, { databases: n(dbs), database_bytes: n(dbMB) * MB, storage_bytes: n(stMB) * MB, requests_per_minute: n(rpm) });
          render();
        }); } }, h('div', { class: 'grid' }, l1, l2, l3, l4), save),
        h('p', { class: 'muted' }, '한도를 지금 쓰는 양보다 낮춰도 이미 있는 데이터는 지워지지 않습니다. 더 만들거나 올리지 못할 뿐입니다. 다른 노드에는 5초 안에 반영됩니다.')]),
      h('h2', {}, '비밀번호 재설정'),
      h('form', { class: 'row inline', onsubmit: (ev) => { ev.preventDefault(); busy(reset, msg, async () => {
        await api('POST', `/admin/accounts/${a.id}/password`, { new_password: pw.value });
        pw.value = '';
        msg.replaceChildren(note(`${a.name}의 비밀번호를 바꿨습니다. 그 계정의 로그인은 모두 풀렸고 API 키는 그대로입니다. 새 비밀번호를 본인에게 안전하게 전하고, 로그인한 뒤 바꾸라고 알려 주세요.`));
      }); } }, pw, reset),
      msg));
    detail.scrollIntoView({ block: 'nearest' });
  };

  const suspend = (a, button) => confirmThen(
    a.suspended ? `${a.name}의 정지를 풉니다.` : `${a.name}을(를) 정지합니다. 로그인과 API 키가 모두 거절됩니다. 데이터는 지워지지 않습니다.`,
    () => busy(button, box, async () => { await api('POST', `/admin/accounts/${a.id}/suspend`, { suspended: !a.suspended }); render(); }));

  return page('계정', '가입한 고객 계정과 각 계정이 쓰는 양, 그리고 운영자 계정입니다.',
    h('div', { class: 'card' },
      h('p', {}, `고객 계정 ${customers.length}개 · 쓰는 중 ${active}개 · 정지 ${customers.length - active}개 · 운영자 ${accounts.length - customers.length}명`),
      box,
      table([
        { title: '아이디', cell: (a) => h('span', { class: 'row' }, a.name, a.admin && h('span', { class: 'tag' }, '운영자'), a.suspended && h('span', { class: 'tag bad' }, '정지')) },
        { title: '가입', cls: 'nw', cell: (a) => when(a.created_at) },
        { title: 'DB', cls: 'num', cell: (a) => a.admin ? dash() : `${a.databases} / ${a.limits.databases}` },
        { title: '파일', cls: 'num', cell: (a) => a.admin ? dash() : `${bytes(a.storage_bytes)} / ${bytes(a.limits.storage_bytes)}` },
        { title: '키', cls: 'num', cell: (a) => a.admin ? dash() : a.keys },
        { title: '요청 (30일)', cls: 'num', cell: (a) => num(a.requests_30d) },
        { title: '마지막 사용 (UTC)', cls: 'nw', cell: (a) => a.last_active_day || h('span', { class: 'muted' }, '없음') },
        { title: '', cls: 'act', cell: (a) => h('span', { class: 'row' },
          h('button', { onclick: () => open(a) }, '설정'),
          !a.admin && h('button', { class: a.suspended ? '' : 'danger', onclick: (ev) => suspend(a, ev.target) }, a.suspended ? '정지 풀기' : '정지')) },
      ], accounts, '계정이 없습니다.')),
    detail,
    h('p', { class: 'muted' }, '운영자 계정은 가입으로 만들지 않습니다. 서버가 도는 기기에서 cloudinfra operator 명령으로 만들고, 같은 명령으로 비밀번호를 다시 정합니다.'));
}

function securityView() {
  return page('보안', '막은 주소와 최근에 있었던 일입니다.', securityCard());
}

// ── 운영자 화면: 서비스의 상태 ───────────────────────────

function span(ms) {
  const m = Math.floor(ms / 60000);
  if (m < 60) return `${m}분`;
  if (m < 48 * 60) return `${Math.floor(m / 60)}시간 ${m % 60}분`;
  return `${Math.floor(m / 1440)}일 ${Math.floor((m % 1440) / 60)}시간`;
}

function statCard(label, value, unit, foot) {
  return h('div', { class: 'card stat' },
    h('div', { class: 'label' }, label),
    h('div', { class: 'value' }, value, unit && h('small', {}, unit)),
    h('div', { class: 'foot' }, foot || ''));
}

async function statusView() {
  const st = await api('GET', '/admin/status');
  const { service: sv, counts: c, nodes, mariadb: m, relay: r, host: hs } = st;
  const alive = nodes.filter((n) => n.alive).length;
  const engines = Object.entries(c.databases_by_engine).map(([e, n]) => `${ENGINE[e] || e} ${n}개`).join(' · ') || '아직 없음';
  const yes = (ok, good, bad) => h('span', { class: 'tag ' + (ok ? 'good' : 'bad') }, ok ? good : bad);
  const rows = (list) => table([{ title: '항목', cls: 'nw', cell: (x) => x[0] }, { title: '값', cell: (x) => x[1] }], list.filter(Boolean), '');

  const maria = !m.used ? [h('p', { class: 'muted' }, '이 서비스는 MariaDB 엔진을 쓰지 않습니다.')]
    : !m.managed ? [h('p', { class: 'muted' }, '밖에 떠 있는 MariaDB에 붙여 쓰고 있습니다 (MARIADB_DSN). 서비스가 관리하지 않아 상태를 알 수 없습니다.')]
    : [rows([
      ['주 노드', m.primary ? h('code', {}, m.primary) : yes(false, '', '정해지지 않음')],
      [`이 노드(${sv.node})의 MariaDB 프로세스`, yes(m.process_alive, '떠 있음', '죽어 있음')],
      ['이 노드의 복제 상태', m.copies && m.copies.length === 0 && m.healthy ? h('span', { class: 'muted' }, '복제하지 않음') : yes(m.healthy, '정상', '정상이 아님')],
      m.copies && ['쓰기 순번', h('code', {}, String(m.position))],
    ]),
    m.copies && m.copies.length > 0 && table([
      { title: '복제본 노드', cell: (x) => x.node },
      { title: '살아 있음', cell: (x) => yes(x.alive, '살아 있음', '응답 없음') },
      { title: '주 노드와 같은 데까지', cell: (x) => yes(x.in_sync, '따라옴', '뒤처짐') },
    ], m.copies, ''),
    m.copies && m.copies.length === 0 && h('p', { class: 'muted' }, '복제본이 없습니다 (노드가 하나입니다). 이 기기가 고장 나면 데이터를 잃습니다.')];

  return page('서비스 상태', `노드 ${sv.node}에서 본 상태입니다 · ${when(sv.now)}`,
    h('div', { class: 'grid' },
      statCard('버전', sv.version, '', `뜬 지 ${span(sv.now - sv.started_at)} · ${when(sv.started_at)}`),
      statCard('노드', `${alive}`, `/ ${nodes.length}대 살아 있음`, sv.pair ? `이중화 (이 노드: ${sv.pair === 'primary' ? '주 노드' : '대기 노드'})` : nodes.length === 1 ? '노드 하나로 돕니다' : '과반수가 살아 있어야 합니다'),
      statCard('고객 계정', num(c.accounts), '개', `정지 ${c.suspended}개 · 가입 ${sv.signup_open ? '받는 중 (초대 코드)' : '받지 않음'}`),
      statCard('데이터베이스', num(c.databases), '개', engines),
      statCard('파일 저장소', bytes(c.storage_bytes), '', '모든 고객의 합계'),
      statCard('오늘의 요청', num(c.requests_today), '회', `최근 30일 ${num(c.requests_30d)}회 · 날짜는 UTC 기준`)),
    h('div', { class: 'grid' },
      hs.memory_total_bytes
        ? meterCard('기기 메모리', bytes(hs.memory_total_bytes - hs.memory_available_bytes), `/ ${bytes(hs.memory_total_bytes)}`, hs.memory_total_bytes - hs.memory_available_bytes, hs.memory_total_bytes, `쓸 수 있는 양 ${bytes(hs.memory_available_bytes)} · 서비스 프로세스 ${bytes(hs.go_memory_bytes)}`)
        : statCard('서비스 프로세스의 메모리', bytes(hs.go_memory_bytes), '', '기기 전체의 메모리는 이 운영 체제에서 읽지 못합니다'),
      hs.disk_total_bytes
        ? meterCard('저장 공간', bytes(hs.disk_total_bytes - hs.disk_free_bytes), `/ ${bytes(hs.disk_total_bytes)}`, hs.disk_total_bytes - hs.disk_free_bytes, hs.disk_total_bytes, `남은 양 ${bytes(hs.disk_free_bytes)} (데이터 폴더가 있는 저장 장치)`)
        : statCard('저장 공간', '알 수 없음', '', ''),
      statCard('직접 접속', r.on ? num(r.connections) : '꺼짐', r.on ? `/ ${r.max}개 연결` : '', r.on ? `${r.addr} · ${r.tls ? '암호화한 접속만' : '암호화하지 않음'}` : 'MariaDB 클라이언트의 접속을 받지 않습니다')),
    h('div', { class: 'card' },
      h('h2', {}, '노드'),
      table([
        { title: '이름', cell: (n) => n.name + (n.self ? ' (이 화면을 보여 주는 노드)' : '') },
        { title: '상태', cell: (n) => yes(n.alive, '살아 있음', '응답 없음') },
        { title: '역할', cell: (n) => h('span', { class: 'row' }, n.leader && h('span', { class: 'tag' }, '합의 리더'), m.managed && m.primary === n.name && h('span', { class: 'tag' }, 'DB 주 노드')) },
        { title: '버전', cell: (n) => n.version ? h('code', {}, n.version) : (n.alive ? '알 수 없음' : '') },
      ], nodes, '노드가 없습니다.'),
      versionNote(nodes),
      h('p', { class: 'muted' }, '메모리, 저장 공간, MariaDB 프로세스는 이 화면을 보여 주는 노드의 것입니다. 다른 노드의 것은 그 노드로 열어야 보입니다.')),
    h('div', { class: 'card' }, h('h2', {}, '서비스 전용 MariaDB'), ...maria.filter(Boolean)));
}

async function allDatabasesView() {
  const { databases, node } = await api('GET', '/admin/databases');
  const total = databases.reduce((a, d) => a + d.bytes, 0);
  return page('데이터베이스', '모든 고객의 데이터베이스입니다. 안의 내용은 운영자도 여기서 보지 않습니다.',
    h('div', { class: 'card' },
      h('p', {}, `${databases.length}개 · 합계 ${bytes(total)}`),
      table([
        { title: '이름', cell: (d) => d.name },
        { title: '고객', cell: (d) => d.account },
        { title: '엔진', cell: (d) => ENGINE[d.engine] || d.engine },
        { title: '주 노드', cell: (d) => d.node },
        { title: '크기', cls: 'num', cell: (d) => `${bytes(d.bytes)} / ${bytes(d.limit_bytes)}` },
        { title: '직접 접속 계정', cell: (d) => d.direct_login ? h('span', { class: 'tag' }, '있음') : '' },
        { title: '만든 때', cls: 'nw', cell: (d) => when(d.created_at) },
        { title: 'id', cell: (d) => h('code', {}, d.id) },
      ], databases, '아직 데이터베이스가 없습니다.'),
      h('p', { class: 'muted' }, `크기는 노드 ${node}에서 잰 값입니다. 다른 노드에만 있는 SQLite 엔진의 데이터베이스는 0으로 나옵니다.`)));
}

// ── 설명서 ───────────────────────────────────────────────

function guideView() {
  const base = location.origin + '/v1';
  const code = (text) => h('pre', {}, h('code', {}, text));
  return page('시작하기', 'API 키 하나로 데이터베이스와 파일 저장소를 씁니다. 아래 예시에서 <키> 자리에 발급한 API 키를 넣으세요.',
    h('div', { class: 'card' },
      h('h2', {}, '1. 키 준비'),
      h('p', {}, h('a', { href: '/keys' }, 'API 키'), ' 화면에서 키를 발급합니다. 터미널에서는 이렇게 변수로 둡니다.'),
      code(`export B=${base}\nexport KEY=<키>`)),
    h('div', { class: 'card' },
      h('h2', {}, '2. 데이터베이스'),
      h('p', {}, '만들면 id가 나옵니다. 그 id로 SQL을 보냅니다. 값은 SQL에 직접 넣지 말고 params로 보냅니다.'),
      code(`curl -X POST $B/databases -H "Authorization: Bearer $KEY" \\\n  -H 'Content-Type: application/json' -d '{"name":"shop"}'\n\nexport DB=<id>\ncurl -X POST $B/databases/$DB/query -H "Authorization: Bearer $KEY" \\\n  -H 'Content-Type: application/json' \\\n  -d '{"sql":"CREATE TABLE item (id INTEGER PRIMARY KEY, name TEXT, price INTEGER)"}'\n\ncurl -X POST $B/databases/$DB/query -H "Authorization: Bearer $KEY" \\\n  -H 'Content-Type: application/json' \\\n  -d '{"sql":"INSERT INTO item (name, price) VALUES (?, ?)","params":["연필",500]}'\n\ncurl -X POST $B/databases/$DB/query -H "Authorization: Bearer $KEY" \\\n  -H 'Content-Type: application/json' -d '{"sql":"SELECT * FROM item"}'`),
      h('p', {}, '여러 문장을 한꺼번에 하려면 batch로 보냅니다. 하나라도 실패하면 전부 되돌려집니다.'),
      code(`curl -X POST $B/databases/$DB/batch -H "Authorization: Bearer $KEY" \\\n  -H 'Content-Type: application/json' \\\n  -d '{"statements":[{"sql":"UPDATE item SET price = price - 100 WHERE id = 1"},\n                     {"sql":"INSERT INTO item (name, price) VALUES (?, ?)","params":["지우개",300]}]}'`)),
    h('div', { class: 'card' },
      h('h2', {}, '3. 파일'),
      code(`curl -X PUT $B/buckets/photos -H "Authorization: Bearer $KEY"\ncurl -X PUT $B/buckets/photos/objects/2026/cat.jpg -H "Authorization: Bearer $KEY" \\\n  -H 'Content-Type: image/jpeg' --data-binary @cat.jpg\ncurl $B/buckets/photos/objects/2026/cat.jpg -H "Authorization: Bearer $KEY" -o cat.jpg\ncurl "$B/buckets/photos/objects?prefix=2026/" -H "Authorization: Bearer $KEY"`)),
    h('div', { class: 'card' },
      h('h2', {}, '프로그램에서 쓰기'),
      h('p', {}, 'Python (표준 라이브러리만 씁니다)'),
      code(`import json, urllib.request\n\nB, KEY, DB = "${base}", "<키>", "<id>"\n\ndef query(sql, params=()):\n    req = urllib.request.Request(f"{B}/databases/{DB}/query", method="POST",\n        data=json.dumps({"sql": sql, "params": list(params)}).encode(),\n        headers={"Authorization": f"Bearer {KEY}", "Content-Type": "application/json"})\n    with urllib.request.urlopen(req) as res:\n        return json.load(res)\n\nprint(query("SELECT name, price FROM item WHERE price < ?", [1000])["rows"])`),
      h('p', {}, 'JavaScript (Node.js 18 이상)'),
      code(`const B = "${base}", KEY = "<키>", DB = "<id>";\n\nasync function query(sql, params = []) {\n  const res = await fetch(\`\${B}/databases/\${DB}/query\`, {\n    method: "POST",\n    headers: { Authorization: \`Bearer \${KEY}\`, "Content-Type": "application/json" },\n    body: JSON.stringify({ sql, params }),\n  });\n  const body = await res.json();\n  if (!res.ok) throw new Error(body.error.message);\n  return body;\n}\n\nconsole.log((await query("SELECT count(*) FROM item")).rows);`)),
    h('div', { class: 'card' },
      h('h2', {}, '알아 둘 것'),
      table([{ title: '상황', cell: (r) => r[0] }, { title: '어떻게 되나', cell: (r) => r[1] }], [
        ['응답이 503이다', '노드 하나가 꺼졌거나 바뀌는 중입니다. 응답의 Retry-After 헤더만큼 기다렸다 다시 보내면 됩니다. 프로그램에는 이 재시도를 넣어 두세요.'],
        ['503인데 코드가 not_replicated다', '쓰기가 다른 노드에 복제되지 못했습니다. 쓰기는 이미 기록됐을 수 있으니, 다시 보내기 전에 SELECT로 확인하거나 두 번 실행돼도 괜찮은 문장(INSERT OR IGNORE 등)으로 보냅니다.'],
        ['응답이 429다', '요청이 분당 한도를 넘었습니다. Retry-After만큼 기다립니다.'],
        ['질의가 408로 끝난다', '5초 안에 끝나지 않아 중단됐습니다. 쓰던 내용은 되돌려집니다.'],
        ['결과가 잘린다', '한 번에 1,000행까지 나옵니다. LIMIT과 OFFSET, 또는 WHERE id > ? 로 나눠 읽습니다.'],
        ['막혀 있는 SQL', 'ATTACH, 대부분의 PRAGMA, 임시 테이블, BEGIN·COMMIT (batch로 대신합니다).'],
        ['키를 잃어버렸다', '키는 다시 볼 수 없습니다. 그 키를 폐기하고 새로 발급합니다.'],
      ], '')));
}

// ── 뼈대와 길 찾기 ───────────────────────────────────────

// 운영자 계정의 메뉴. 운영자는 서비스를 관리하기만 하고 자기 데이터베이스나 파일 저장소가 없다.
const OP_NAV = [['/admin/status', '서비스 상태'], ['/admin/databases', '데이터베이스'], ['/admin/accounts', '계정'], ['/admin/security', '보안'], ['/admin/account', '내 계정']];

const NAV = [['/', '개요'], ['/databases', '데이터베이스'], ['/files', '파일 저장소'], ['/keys', 'API 키'], ['/nodes', '노드'], ['/guide', '시작하기'], ['/account', '계정']];

const OP_VIEWS = { status: () => statusView, databases: () => allDatabasesView, accounts: () => adminView, security: () => securityView, account: () => accountView };

function missingView() {
  return page('없는 주소입니다', '', h('a', { href: me && me.admin ? ADMIN + '/status' : '/' }, '첫 화면으로'));
}

// route는 지금 주소에 맞는 화면과, 메뉴에서 켜 둘 항목을 돌려준다.
function route() {
  const parts = segments();
  if (me.admin) {
    const name = parts[1] || '';
    return OP_VIEWS[name] && parts.length === 2 ? [OP_VIEWS[name](), ADMIN + '/' + name] : [missingView, ''];
  }
  switch (parts.length > 2 ? 'admin' : parts[0] || '') {
    case '': return [overviewView, '/'];
    case 'databases': return parts[1] ? [() => databaseView(parts[1]), '/databases'] : [databasesView, '/databases'];
    case 'files': return parts[1] ? [() => bucketView(parts[1]), '/files'] : [bucketsView, '/files'];
    case 'keys': return [keysView, '/keys'];
    case 'nodes': return [nodesView, '/nodes'];
    case 'guide': return [guideView, '/guide'];
    case 'account': return [accountView, '/account'];
    default: return [missingView, '']; // 고객에게 /admin은 없는 주소다
  }
}

// settle은 주소를 지금 로그인한 계정에 맞게 고친다. 고쳤으면 true.
function settle() {
  const parts = segments();
  const to = (path) => { if (location.pathname === path) return false; history.replaceState(null, '', path); return true; };
  if (!store.getItem('token')) return to(inAdmin() ? ADMIN + '/login' : '/login');
  if (!me) return false;
  if (me.admin) {
    // 운영자 계정에는 고객 화면이 없다. 고객 주소로 오면 같은 이름의 운영자 화면이나 첫 화면으로 보낸다.
    if (parts[0] !== 'admin') return to(ADMIN + '/' + (OP_VIEWS[parts[0]] ? parts[0] : 'status'));
    if (parts.length === 1 || parts[1] === 'login') return to(ADMIN + '/status');
    return false;
  }
  return parts[0] === 'login' ? to('/') : false;
}

let turn = 0;
async function render() {
  const mine = ++turn;
  if (!store.getItem('token')) {
    me = null;
    settle();
    app.replaceChildren(authView(inAdmin()));
    document.title = (inAdmin() ? '운영자 로그인' : '로그인') + ' · cloudinfra';
    return;
  }
  try {
    if (!me) me = await api('GET', '/account');
    if (mine !== turn) return;
    settle();
    const [view, active] = route();
    const nav = me.admin ? OP_NAV : NAV;
    const main = h('main', { class: 'main' }, h('p', { class: 'loading' }, '불러오는 중…'));
    if (!app.querySelector('.shell')) {
      app.replaceChildren(h('div', { class: 'shell' }, h('aside', { class: 'side' }), main));
    } else {
      app.querySelector('.main').replaceWith(main);
    }
    app.querySelector('.side').replaceChildren(
      h('div', { class: 'brand' }, 'cloudinfra', h('small', {}, me.admin ? '운영자 화면' : '데이터베이스와 파일 저장소')),
      h('nav', { class: 'nav', 'aria-label': '메뉴' }, nav.map(([href, title]) => h('a', { href, class: href === active ? 'on' : '', 'aria-current': href === active ? 'page' : null }, title))),
      h('div', { class: 'who' }, h('span', {}, h('b', {}, me.name), me.admin && h('span', { class: 'tag' }, '운영자')), h('button', { class: 'link', onclick: () => logout() }, '로그아웃')));
    const content = await view();
    if (mine !== turn) return; // 그 사이에 다른 화면으로 넘어갔다
    main.replaceChildren(...content);
    reveal = null;
    document.title = (nav.find(([href]) => href === active) || [, '없는 주소'])[1] + ' · cloudinfra';
  } catch (e) {
    if (mine !== turn || !store.getItem('token')) return;
    const main = app.querySelector('.main');
    const box = [note(e.message, 'error'), h('button', { onclick: render }, '다시 시도')];
    if (main) main.replaceChildren(...box); else app.replaceChildren(h('div', { class: 'auth' }, box));
  }
}

// 화면 안의 링크는 페이지를 다시 받지 않고 주소만 바꾼다. 새 탭으로 여는 것과 내려받기는 브라우저에 맡긴다.
document.addEventListener('click', (ev) => {
  if (ev.defaultPrevented || ev.button !== 0 || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
  const a = ev.target.closest && ev.target.closest('a[href]');
  if (!a || a.target || a.hasAttribute('download') || a.origin !== location.origin) return;
  if (a.pathname.startsWith('/v1/') || a.pathname.startsWith('/assets/')) return;
  ev.preventDefault();
  go(a.pathname);
});
window.addEventListener('popstate', render);

// 예전 주소(/#/accounts)로 들어오면 같은 화면의 새 주소로 바꾼다.
if (location.pathname === '/' && location.hash.startsWith('#/')) history.replaceState(null, '', location.hash.slice(1) || '/');
render();
