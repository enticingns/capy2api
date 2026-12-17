'use strict';

// The key lives in localStorage only. It is never rendered into the page and
// never sent anywhere except this gateway's own /panel/api/* routes.
const KEY_STORE = 'capy2api.key';

const $ = (id) => document.getElementById(id);

function key() { return localStorage.getItem(KEY_STORE) || ''; }

function toast(msg, kind) {
  const el = $('toast');
  el.textContent = msg;
  el.className = 'show ' + (kind || '');
  clearTimeout(toast._t);
  toast._t = setTimeout(() => { el.className = ''; }, 4200);
}

async function api(path, opts) {
  const o = Object.assign({ headers: {} }, opts || {});
  o.headers.Authorization = 'Bearer ' + key();
  if (o.body && typeof o.body !== 'string') {
    o.headers['Content-Type'] = 'application/json';
    o.body = JSON.stringify(o.body);
  }
  const res = await fetch(path, o);
  const text = await res.text();
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch (_) { data = { raw: text }; }
  if (!res.ok) {
    const msg = (data && data.error && data.error.message) || res.status + ' ' + res.statusText;
    const err = new Error(msg);
    err.status = res.status;
    err.data = data;
    throw err;
  }
  return data;
}

// ---- rendering --------------------------------------------------------------

function pill(text, kind) {
  const s = document.createElement('span');
  s.className = 'pill ' + kind;
  s.textContent = text;
  return s;
}

function cell(parent, ...nodes) {
  const td = document.createElement('td');
  for (const n of nodes) td.append(n);
  parent.append(td);
  return td;
}

function text(s, cls) {
  const el = document.createElement('span');
  if (cls) el.className = cls;
  el.textContent = s == null ? '' : String(s);
  return el;
}

function mono(s) {
  const el = document.createElement('span');
  el.className = 'mono';
  el.textContent = s;
  return el;
}

function shortId(id) {
  if (!id) return '';
  return id.length <= 18 ? id : id.slice(0, 10) + '…' + id.slice(-6);
}

function mb(v) {
  if (v === null || v === undefined) return '—';
  return (Number(v) / 1048576).toFixed(1) + ' MB';
}

function renderSummary(o) {
  const el = $('summary');
  el.replaceChildren();
  const sv = o.server || {};
  const q = (o.pool && o.pool.queue) || (sv.pool && sv.pool.queue) || {};
  const st = sv.sticky || {};
  const ms = sv.models || {};
  const wt = o.worktrees || {};
  const tn = sv.tunnel || {};
  let modelVal = '尚未刷新';
  if (ms.free_at) {
    modelVal = hhmmss(ms.free_at) + ' 刷新 · ' + (ms.free_count || 0) + ' 个'
      + (ms.free_stale ? '（已过期）' : '');
  }
  if (ms.free_error) modelVal += ' · 错误: ' + ms.free_error;
  const cs = sv.cache || {};
  const hubs = sv.realtime_hubs || {};
  const hubRows = Object.values(hubs);
  const hubOnline = hubRows.filter((h) => h.connected).length;
  const rows = [
    ['账号', String(o.accounts.length) + ' 个（池内 ' + o.pool.loaded + '）'],
    ['轮转策略', o.pool.strategy],
    ['模型策略', o.models.ads_only ? '仅免费模型' : '全部模型'],
    ['免费模型', String((o.models.free || []).length) + ' 个'],
    ['模型缓存', modelVal],
    ['排队', (q.queue_depth || 0) + '/' + (q.queue_max || 0) + ' 等待 · 入队 ' + (q.queue_enqueued || 0)
      + ' · 超时 ' + (q.queue_timeouts || 0) + ' · 满 ' + (q.queue_full || 0)
      + ' · 平均等待 ' + (q.queue_wait_avg_ms ? Math.round(q.queue_wait_avg_ms) + 'ms' : '—')],
    ['粘性会话', (st.entries || 0) + '/' + (st.max || 0) + ' · 命中率 ' + pct(st.hit_rate || 0)
      + ' · 锁 ' + (st.active_locks || 0)
      + (st.persisted ? ' · 已落盘' : '')],
    ['粘性等待', (q.sticky_wait_count || 0) + ' 次 · 超时 ' + (q.sticky_wait_timeouts || 0)
      + ' · 回退 ' + (q.sticky_wait_fallbacks || 0)
      + ' · 平均 ' + (q.sticky_wait_avg_ms ? Math.round(q.sticky_wait_avg_ms) + 'ms' : '—')],
    ['上下文缓存', (cs.turns || 0) + ' 轮 · 命中率 ' + pct(cs.cache_hit_rate || 0)
      + ' · 读 ' + (cs.cache_read_tokens || 0) + ' / 入 ' + (cs.input_tokens || 0)
      + ' · 新对话首轮命中 ' + pct(cs.fresh_cache_hit_rate || 0) + '（' + (cs.fresh_turns || 0) + ' 轮）'],
    ['上下文窗口', cs.context_used_tokens
      ? ((cs.context_used_tokens || 0) + ' / ' + (cs.context_budget_tokens || 0)
        + ' · 预警 ' + (cs.context_warnings || 0) + ' · 轮换 ' + (cs.context_rotations || 0))
      : '尚无数据'],
    ['实时常驻', hubOnline + '/' + hubRows.length + ' 连接在线 · 预热 jam 就绪 ' + (sv.prewarm_jams_ready || 0)
      + ' · 代际 ' + (sv.cache_generation || '—')],
    ['隧道', sv.tunnel ? ((tn.enabled ? '启用' : '禁用') + ' · 在线 ' + (tn.online || 0)
      + '/' + (tn.active || 0) + ' · 重连 ' + (tn.reconnects || 0)) : '—'],
    ['Worktree', wt.max_bytes ? (mb(wt.bytes) + ' / ' + mb(wt.max_bytes) + ' · ' + (wt.entries || 0) + ' 个目录') : '—'],
    ['auths 目录', o.auth_dir],
  ];
  for (const [k, v] of rows) {
    el.append(text(k), text(v));
  }
  const badge = $('acctBadge');
  const healthy = o.accounts.filter((a) => a.enabled && a.healthy).length;
  badge.textContent = healthy + '/' + o.accounts.length + ' 可用';
  badge.className = 'pill ' + (healthy > 0 ? 'ok' : o.accounts.length ? 'bad' : 'off');
}

function renderAccounts(list) {
  const body = $('acctBody');
  body.replaceChildren();
  if (!list.length) {
    const tr = document.createElement('tr');
    const td = document.createElement('td');
    td.colSpan = 4;
    td.append(text('还没有账号。用下面的两种方式之一添加。', 'muted'));
    tr.append(td);
    body.append(tr);
    return;
  }
  for (const a of list) {
    const tr = document.createElement('tr');

    // account
    const idCell = cell(tr, mono(shortId(a.uid)));
    idCell.title = a.uid;
    const sub = document.createElement('div');
    sub.className = 'muted';
    sub.style.fontSize = '12px';
    sub.textContent = a.email || a.name || '—';
    idCell.append(sub);

    // session / orgs
    const orgWrap = document.createElement('div');
    orgWrap.append(mono(shortId(a.session_id)));
    const orgs = document.createElement('div');
    orgs.className = 'muted';
    orgs.style.fontSize = '12px';
    orgs.textContent = 'org: ' + (a.org_ids && a.org_ids.length ? a.org_ids.map(shortId).join(', ') : '未绑定')
      + (a.device_id ? ' · device ✓' : ' · device ✗');
    orgWrap.append(orgs);
    cell(tr, orgWrap);

    // status
    const st = document.createElement('div');
    if (!a.enabled) st.append(pill('已禁用', 'off'));
    else st.append(pill(a.healthy ? '可用' : '异常', a.healthy ? 'ok' : 'bad'));
    // Which transport this account uses matters to the operator: SSE streams
    // over the documented public API, polling is the slower fallback.
    st.append(document.createTextNode(' '), pill(a.has_api_key ? 'SSE' : '轮询',
      a.has_api_key ? 'ok' : 'warn'));
    // A bound device that is not connected cannot run a thread at all.
    if (a.device_id) {
      st.append(document.createTextNode(' '),
        pill(a.device_online ? '设备在线' : '设备离线', a.device_online ? 'ok' : 'bad'));
    }
    if (a.in_flight) st.append(document.createTextNode(' '), text(a.in_flight + ' 进行中', 'muted'));
    if (a.fails) st.append(document.createTextNode(' '), text('失败 ' + a.fails, 'muted'));
    if (a.auth_invalid) st.append(document.createTextNode(' '), pill('凭据失效', 'bad'));
    if (a.effective_limit) st.append(document.createTextNode(' '), text('并发 ' + a.in_flight + '/' + a.effective_limit, 'muted'));
    if (a.samples) {
      const d = document.createElement('div');
      d.className = 'muted';
      d.style.fontSize = '12px';
      d.textContent = 'p50 ' + ms(Math.round(a.p50_ms || 0)) + ' · p95 ' + ms(Math.round(a.p95_ms || 0))
        + ' · 成功率 ' + pct(a.success_rate || 0) + ' · 样本 ' + a.samples
        + (a.ttft_samples ? ' · 首字 p50 ' + ms(Math.round(a.ttft_p50_ms || 0)) + ' · p95 ' + ms(Math.round(a.ttft_p95_ms || 0)) : '');
      st.append(d);
    }
    if (a.warnings && a.warnings.length) {
      const ul = document.createElement('ul');
      ul.className = 'warnlist';
      for (const w of a.warnings) {
        const li = document.createElement('li');
        li.textContent = w;
        ul.append(li);
      }
      st.append(ul);
    }
    if (a.last_error) {
      const d = document.createElement('div');
      d.className = 'muted';
      d.style.fontSize = '12px';
      d.textContent = a.last_error;
      st.append(d);
    }
    cell(tr, st);

    // actions
    const acts = document.createElement('div');
    acts.className = 'row';
    acts.style.gap = '6px';
    acts.append(
      actionBtn('测试', () => runTest(a.uid)),
      actionBtn('绑定设备', () => enrollDevice(a.uid)),
      actionBtn(a.enabled ? '禁用' : '启用', () => setEnabled(a.uid, !a.enabled)),
      actionBtn('删除', () => removeAccount(a.uid), 'danger'),
    );
    cell(tr, acts);

    body.append(tr);
  }
}

function actionBtn(label, fn, cls) {
  const b = document.createElement('button');
  b.textContent = label;
  if (cls) b.className = cls;
  b.style.flex = '0 0 auto';
  b.onclick = async () => {
    b.disabled = true;
    try { await fn(); } catch (e) { toast(e.message, 'err'); } finally { b.disabled = false; }
  };
  return b;
}

function renderModels(free) {
  const el = $('modelList');
  el.replaceChildren();
  if (!free || !free.length) {
    el.append(text('未发现免费模型（上游可能不可达）。', 'muted'));
    return;
  }
  for (const m of free) {
    const row = document.createElement('div');
    row.style.display = 'flex';
    row.style.gap = '10px';
    row.style.alignItems = 'center';
    row.style.padding = '4px 0';
    row.append(mono(m.id));
    row.append(pill(m.ads ? 'ads' : 'free', m.ads ? 'warn' : 'ok'));
    if (m.name) row.append(text(m.name, 'muted'));
    el.append(row);
  }
}

// ---- usage ------------------------------------------------------------------

function money(v) {
  if (v === null || v === undefined) return '—';
  return '$' + Number(v).toFixed(2);
}

function tokens(v) {
  if (v === null || v === undefined) return '—';
  const n = Number(v);
  if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(1) + 'k';
  return String(n);
}

function renderUsage(rows) {
  const body = $('usageBody');
  body.replaceChildren();
  if (!rows || !rows.length) {
    const tr = document.createElement('tr');
    const td = document.createElement('td');
    td.colSpan = 4;
    td.append(text('没有账号', 'muted'));
    tr.append(td);
    body.append(tr);
    return;
  }
  for (const r of rows) {
    const tr = document.createElement('tr');
    cell(tr, text(r.email || r.uid, 'mono'));

    if (!r.has_api_key) {
      const td = document.createElement('td');
      td.colSpan = 3;
      td.append(text('无 API key，走轮询，无用量数据', 'muted'));
      tr.append(td);
      body.append(tr);
      continue;
    }
    if (r.error) {
      const td = document.createElement('td');
      td.colSpan = 3;
      td.append(text(r.error, 'muted'));
      tr.append(td);
      body.append(tr);
      continue;
    }

    const tot = (r.usage && r.usage.totals) || {};
    cell(tr, text(money(tot.totalDollars)));
    const tk = (r.usage && r.usage.tokens) || {};
    cell(tr, text(tokens(tk.inputTokens) + ' / ' + tokens(tk.outputTokens), 'muted'));

    const bal = r.balance || {};
    // remainingDollars null with unlimited false is Capy's way of saying the
    // org has no spendable balance (a free plan), not that the value is unknown.
    if (bal.unlimited) {
      cell(tr, pill('不限', 'ok'));
    } else if (bal.remainingDollars === null || bal.remainingDollars === undefined) {
      cell(tr, text('无余额（免费额度）', 'muted'));
    } else {
      cell(tr, text(money(bal.remainingDollars)));
    }

    body.append(tr);
  }
}

async function loadUsage() {
  const body = $('usageBody');
  body.replaceChildren();
  const tr = document.createElement('tr');
  const td = document.createElement('td');
  td.colSpan = 4;
  td.append(text('拉取中…', 'muted'));
  tr.append(td);
  body.append(tr);

  const r = await api('/panel/api/usage');
  renderUsage(r.accounts || []);
  const failed = (r.accounts || []).filter((x) => x.error).length;
  toast(failed ? '用量已刷新，' + failed + ' 个账号失败' : '用量已刷新', failed ? 'err' : 'ok');
}

// ---- actions ----------------------------------------------------------------

// ---- logs & metrics ---------------------------------------------------------

function hhmmss(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '—';
  return d.toLocaleTimeString('zh-CN', { hour12: false });
}

function ms(v) {
  if (v === null || v === undefined) return '—';
  if (v >= 1000) return (v / 1000).toFixed(2) + 's';
  return String(v) + 'ms';
}

function pct(v) {
  if (v === null || v === undefined) return '—';
  return (Number(v) * 100).toFixed(1) + '%';
}

function renderMetrics(s) {
  const el = $('metricsSummary');
  el.replaceChildren();
  const a = s.archive || {};
  const rows = [
    ['已完成', String(s.completed) + ' 次'],
    ['进行中', String(s.in_flight)],
    ['成功 / 失败', s.succeeded + ' / ' + s.failed],
    ['成功率', pct(s.success_rate)],
    ['HTTP 成功率', pct(s.http_success_rate)],
    ['平均耗时', ms(Math.round(s.avg_duration_ms || 0))],
    ['首帧 P50 / P95', s.first_frame_samples ? ms(Math.round(s.first_frame_p50_ms || 0)) + ' / ' + ms(Math.round(s.first_frame_p95_ms || 0)) + ' · ' + s.first_frame_samples + ' 次' : '—'],
    ['正文首字 P50 / P95', s.first_content_samples ? ms(Math.round(s.first_content_p50_ms || 0)) + ' / ' + ms(Math.round(s.first_content_p95_ms || 0)) + ' · ' + s.first_content_samples + ' 次' : '—'],
    ['启动时间', hhmmss(s.started_at)],
    ['归档', a.enabled
      ? (a.files + ' 个文件，' + (a.bytes / 1024).toFixed(0) + ' KB' +
         (a.dropped_writes ? '，丢弃 ' + a.dropped_writes : ''))
      : '未启用'],
  ];
  if (a.last_error) rows.push(['归档错误', a.last_error]);
  for (const [k, v] of rows) {
    el.append(text(k));
    el.append(text(v));
  }
  renderRecent(s.recent || []);
}

function renderRecent(events) {
  const body = $('recentBody');
  body.replaceChildren();
  if (!events.length) {
    const tr = document.createElement('tr');
    const td = document.createElement('td');
    td.colSpan = 10;
    td.append(text('暂无请求', 'muted'));
    tr.append(td);
    body.append(tr);
    return;
  }
  // Newest first: the last thing that happened is what an operator wants.
  for (const e of [...events].reverse()) {
    const tr = document.createElement('tr');
    cell(tr, text(hhmmss(e.time), 'muted'));
    cell(tr, pill(e.ok ? '成功' : (e.outcome || '失败'), e.ok ? 'ok' : 'bad'));
    if (e.session_source) {
      const sess = document.createElement('span');
      sess.append(pill(e.sticky ? '复用' : '新对话', e.sticky ? 'ok' : 'warn'));
      if (e.jam_id) sess.title = 'jam ' + e.jam_id + ' · ' + e.session_source + (e.prompt_chars ? ' · ' + e.prompt_chars + ' 字符' : '');
      cell(tr, sess);
    } else {
      cell(tr, text('—', 'muted'));
    }
    const modelCell = document.createElement('span');
    modelCell.append(mono(e.model || '—'));
    // A request that carried tools is bridged through a JSON envelope and
    // validated before returning OpenAI tool_calls; flag it for visibility.
    if (e.had_tools) modelCell.append(document.createTextNode(' '), pill('tools', 'warn'));
    cell(tr, modelCell);
    cell(tr, mono(e.account || '—'));
    cell(tr, text(ms(e.duration_ms), 'num'));
    const ttft = e.ttft_ms || e.ttfb_ms;
    const firstCell = document.createElement('td');
    firstCell.className = 'num';
    firstCell.append(text(ttft ? ms(ttft) : '—'));
    if (e.first_content_ms && e.first_content_ms !== ttft) {
      const sub = document.createElement('div');
      sub.className = 'muted';
      sub.style.fontSize = '11px';
      sub.textContent = '正文 ' + ms(e.first_content_ms);
      firstCell.append(sub);
    }
    const timing = [];
    if (e.first_frame_ms) timing.push('首帧 ' + ms(e.first_frame_ms));
    if (e.first_reasoning_ms) timing.push('思考首字 ' + ms(e.first_reasoning_ms));
    if (e.first_content_ms) timing.push('正文首字 ' + ms(e.first_content_ms));
    if (timing.length) firstCell.title = timing.join(' · ');
    tr.append(firstCell);
    const cacheCell = document.createElement('td');
    cacheCell.className = 'num';
    if (e.cache_input_tokens) {
      cacheCell.append(text(pct(e.cache_hit_rate || 0)));
      const sub = document.createElement('div');
      sub.className = 'muted';
      sub.style.fontSize = '11px';
      sub.textContent = '读 ' + (e.cache_read_tokens || 0) + ' · 入 ' + e.cache_input_tokens
        + (e.context_used_tokens ? ' · 上下文 ' + e.context_used_tokens : '')
        + (e.idle_gap_ms ? ' · 间隔 ' + Math.round(e.idle_gap_ms / 1000) + 's' : '');
      cacheCell.append(sub);
      cacheCell.title = 'cache write ' + (e.cache_write_tokens || 0)
        + ' · reasoning ' + (e.cache_reasoning_tokens || 0);
    } else {
      cacheCell.append(text('—', 'muted'));
    }
    cell(tr, cacheCell);
    cell(tr, text(e.bytes_out ? e.bytes_out + 'B' : '—', 'num'));
    const src = document.createElement('span');
    src.className = 'mono';
    src.textContent = (e.client_ip || '—') + (e.user_agent ? ' · ' + e.user_agent.slice(0, 28) : '');
    cell(tr, src);
    body.append(tr);
  }
}

async function loadMetrics() {
  const s = await api('/panel/api/request_metrics');
  renderMetrics(s);
}

let logChannel = '';

function renderLogs(entries, dropped) {
  const el = $('logView');
  el.replaceChildren();
  if (!entries || !entries.length) {
    el.append(text('暂无日志', 'muted'));
  } else {
    for (const e of entries) {
      const line = document.createElement('span');
      line.className = 'logline ' + (e.ch || 'sys');
      const ts = document.createElement('span');
      ts.className = 'ts';
      ts.textContent = hhmmss(e.ts);
      const msg = document.createElement('span');
      msg.className = 'msg';
      msg.textContent = e.text;
      line.append(ts, msg);
      el.append(line);
    }
    // Stick to the bottom: the newest line is the interesting one.
    el.scrollTop = el.scrollHeight;
  }
  $('logNote').textContent = dropped
    ? '缓冲已满，最早的 ' + dropped + ' 行已丢弃'
    : '';
}

async function loadLogs() {
  const q = logChannel ? '?ch=' + encodeURIComponent(logChannel) : '';
  const r = await api('/panel/api/logs' + q);
  renderLogs(r.entries || [], r.dropped || 0);
}

async function loadArchive() {
  const params = new URLSearchParams();
  const outcome = ($('qOutcome').value || '').trim();
  const model = ($('qModel').value || '').trim();
  const account = ($('qAccount').value || '').trim();
  const clientIp = ($('qClientIp').value || '').trim();
  if (outcome) params.set('outcome', outcome);
  if (model) params.set('model', model);
  if (account) params.set('account', account);
  if (clientIp) params.set('client_ip', clientIp);
  const body = $('archiveBody');
  body.replaceChildren();
  const loading = document.createElement('tr');
  const ltd = document.createElement('td');
  ltd.colSpan = 6;
  ltd.append(text('查询中…', 'muted'));
  loading.append(ltd);
  body.append(loading);

  const r = await api('/panel/api/request_logs?' + params.toString());
  body.replaceChildren();
  if (!r.enabled) {
    const tr = document.createElement('tr');
    const td = document.createElement('td');
    td.colSpan = 6;
    td.append(text('归档未启用：在 config.json 里设 log.archive = true 后重启', 'muted'));
    tr.append(td);
    body.append(tr);
    return;
  }
  if (!r.entries.length) {
    const tr = document.createElement('tr');
    const td = document.createElement('td');
    td.colSpan = 6;
    td.append(text('没有匹配的记录', 'muted'));
    tr.append(td);
    body.append(tr);
    return;
  }
  for (const e of r.entries) {
    const tr = document.createElement('tr');
    cell(tr, text(hhmmss(e.time), 'muted'));
    cell(tr, pill(e.outcome || (e.ok ? 'success' : 'failed'), e.ok ? 'ok' : 'bad'));
    cell(tr, mono(e.model || '—'));
    cell(tr, mono(e.account || '—'));
    cell(tr, text(ms(e.duration_ms), 'num'));
    cell(tr, text((e.client_ip || '—') + (e.user_agent ? ' · ' + e.user_agent.slice(0, 24) : ''), 'mono'));
    body.append(tr);
  }
}

async function load() {
  const o = await api('/panel/api/overview');
  renderSummary(o);
  renderAccounts(o.accounts);
  renderModels(o.models.free);
  await loadConfig();
  await loadKeys(o.server).catch((e) => {
    $('keysMasked').textContent = '密钥接口不可用：' + e.message;
  });
  // Metrics and logs are cheap in-memory reads, so they ride along with a
  // refresh instead of needing their own click. Failure here must not blank the
  // rest of the panel: an old server without these endpoints should still show
  // accounts.
  await Promise.all([
    loadMetrics().catch((e) => { $('metricsSummary').replaceChildren(text('指标不可用：' + e.message, 'muted')); }),
    loadLogs().catch((e) => { $('logView').replaceChildren(text('日志不可用：' + e.message, 'muted')); }),
  ]);
}

async function loadConfig() {
  const c = await api('/panel/api/config');
  $('adsOnly').checked = !!c.models.ads_only;
  $('allowList').value = (c.models.allow || []).join('\n');
  $('hiddenList').value = (c.models.hidden || []).join('\n');
  $('saveCfg').disabled = !c.writable;
  if (!c.writable) $('saveCfg').title = '启动时未指定 -config，配置不可写';
}

async function loadKeys(serverStatus) {
  const r = await api('/panel/api/keys');
  const keys = r.keys || [];
  const info = {};
  for (const k of (serverStatus && serverStatus.keys) || []) info[k.name] = k;
  $('keysMasked').textContent = keys.length
    ? keys.map((k) => {
      const s = info[k.name] || {};
      let stat = '';
      if (s.accepted !== undefined) stat = ' 请求 ' + (s.accepted || 0) + ' 拒 ' + (s.rejected || 0);
      if (s.completed) stat += ' 完成 ' + s.completed + ' 成功率 ' + pct(s.success_rate || 0) + ' 平均 ' + ms(Math.round(s.avg_duration_ms || 0));
      return k.name + '=' + k.key_masked + (k.disabled ? '(禁用)' : '') + stat;
    }).join(' ｜ ')
    : '未配置命名 Key（仅使用 legacy api_key）';
  const lines = keys.map((k) => [
    k.name,
    '',
    k.rpm || 0,
    k.max_concurrent || 0,
    (k.models || []).join(','),
    k.disabled ? 'true' : 'false',
  ].join(' | '));
  $('keysList').value = lines.join('\n');
  $('saveKeysBtn').disabled = !r.writable;
}

async function saveKeys() {
  const keys = [];
  const lines = $('keysList').value.split('\n').map((x) => x.trim()).filter(Boolean);
  for (const line of lines) {
    const parts = line.split('|').map((x) => x.trim());
    const [name, keyVal, rpm, maxc, models, disabled] = parts;
    if (!name) throw new Error('每行必须有名称：' + line);
    keys.push({
      name,
      key: keyVal || '',
      rpm: parseInt(rpm || '0', 10) || 0,
      max_concurrent: parseInt(maxc || '0', 10) || 0,
      models: (models || '').split(',').map((x) => x.trim()).filter(Boolean),
      disabled: (disabled || '').toLowerCase() === 'true',
    });
  }
  await api('/panel/api/keys', { method: 'POST', body: { keys } });
  toast('API Keys 已保存', 'ok');
  await load();
}

async function runTest(uid) {
  const r = await api('/panel/api/accounts/' + encodeURIComponent(uid) + '/test', { method: 'POST' });
  if (r.ok) {
    toast('可用 · ' + r.ms + 'ms · ' + (r.email || '') + (r.free_models != null ? ' · 免费模型 ' + r.free_models : ''), 'ok');
  } else {
    toast('失败于 ' + r.stage + '：' + r.error, 'err');
  }
}

async function setEnabled(uid, on) {
  await api('/panel/api/accounts/' + encodeURIComponent(uid) + '/' + (on ? 'enable' : 'disable'), { method: 'POST' });
  toast(on ? '已启用' : '已禁用', 'ok');
  await load();
}

// enrollDevice runs Capy's binding-code flow for this account.
//
// Enrolling only creates the device record. Capy refuses to run a thread on a
// device with no client attached, so the toast says so explicitly instead of
// implying the account is now usable.
async function enrollDevice(uid) {
  toast('正在生成绑定码并注册设备…', '');
  const r = await api('/panel/api/accounts/' + encodeURIComponent(uid) + '/device/enroll', { method: 'POST' });
  toast('设备已注册 ' + (r.device_id || '') + '，但未在线：需要有客户端连上 Capy 设备隧道才能执行线程', 'err');
  await load();
}

// testAll probes every account in sequence. Sequential on purpose: each probe
// costs a real round trip to Capy, and firing them together makes the failures
// harder to attribute.
async function testAll() {
  const o = await api('/panel/api/overview');
  const list = o.accounts || [];
  if (!list.length) { toast('没有账号', 'err'); return; }
  let ok = 0;
  const bad = [];
  for (let i = 0; i < list.length; i++) {
    const a = list[i];
    toast('测试中 ' + (i + 1) + '/' + list.length + ' · ' + (a.email || a.uid), '');
    try {
      const r = await api('/panel/api/accounts/' + encodeURIComponent(a.uid) + '/test', { method: 'POST' });
      if (r.ok) ok++; else bad.push((a.email || a.uid) + '：' + r.stage + ' ' + r.error);
    } catch (e) {
      bad.push((a.email || a.uid) + '：' + e.message);
    }
  }
  await load();
  if (bad.length) toast(ok + ' 个正常，' + bad.length + ' 个失败 — ' + bad[0], 'err');
  else toast('全部正常（' + ok + ' 个）', 'ok');
}

async function removeAccount(uid) {
  if (!confirm('删除账号 ' + uid + '？\n这只会删除本机 auths 里的文件，不会影响 Capy 账号本身。')) return;
  await api('/panel/api/accounts/' + encodeURIComponent(uid) + '/remove', { method: 'POST' });
  toast('已删除', 'ok');
  await load();
}

function parsePaste() {
  const raw = $('pasteJson').value.trim();
  let base = {};
  if (raw) {
    try { base = JSON.parse(raw); }
    catch (_) { throw new Error('dump 输出不是合法 JSON'); }
  }
  const sid = $('pasteSid').value.trim() || base.session_id || '';
  const jwt = $('pasteJwt').value.trim() || base.client_jwt || '';
  const dev = $('pasteDevice').value.trim() || base.device_id || '';
  if (!sid || !jwt) throw new Error('需要 session_id 和 client_jwt');
  return {
    uid: base.uid || '',
    session_id: sid,
    client_jwt: jwt,
    device_id: dev,
    org_ids: base.org_ids || [],
  };
}

async function addAccount() {
  const body = parsePaste();
  const r = await api('/panel/api/accounts/add', { method: 'POST', body });
  toast('已添加 ' + (r.email || r.uid) + (r.device_id ? '' : '（缺 device_id，创建会话会失败）'), r.device_id ? 'ok' : 'err');
  $('pasteJson').value = '';
  $('pasteSid').value = '';
  $('pasteJwt').value = '';
  $('pasteDevice').value = '';
  await load();
}

async function importLocal() {
  const body = { profile_dir: $('profileDir').value.trim() };
  const r = await api('/panel/api/accounts/import', { method: 'POST', body });
  toast('已导入 ' + (r.email || r.uid), 'ok');
  await load();
}

// ---- email-code sign-in -----------------------------------------------------

let loginID = '';

async function loginWithPassword() {
  const email = $('loginEmail').value.trim();
  const password = $('loginPassword').value;
  if (!email) throw new Error('请填邮箱');
  if (!password) throw new Error('请填密码');
  const r = await api('/panel/api/login/password', { method: 'POST', body: { email, password } });
  $('loginPassword').value = '';
  const warn = r.device_id ? '' : '（该账号没有 device_id，创建会话会失败，请改用本机导入）';
  toast('已添加 ' + (r.email || r.uid) + warn, r.device_id ? 'ok' : 'err');
  await load();
}

async function sendCode() {
  const email = $('loginEmail').value.trim();
  if (!email) throw new Error('请填邮箱');
  const r = await api('/panel/api/login/start', { method: 'POST', body: { email } });
  loginID = r.login_id;
  $('codeRow').classList.remove('hidden');
  $('codeHint').textContent = r.hint || '验证码已发送';
  $('loginCode').focus();
  toast(r.hint || '验证码已发送', 'ok');
}

async function verifyCode() {
  const code = $('loginCode').value.trim();
  if (!code) throw new Error('请填验证码');
  const r = await api('/panel/api/login/verify', {
    method: 'POST',
    body: { login_id: loginID, code },
  });
  const warn = r.device_id ? '' : '（该账号没有 device_id，创建会话会失败，请改用本机导入）';
  toast('已添加 ' + (r.email || r.uid) + warn, r.device_id ? 'ok' : 'err');
  loginID = '';
  $('loginCode').value = '';
  $('codeRow').classList.add('hidden');
  await load();
}

async function saveConfig() {
  const lines = (s) => s.split('\n').map((x) => x.trim()).filter(Boolean);
  const body = {
    models: {
      ads_only: $('adsOnly').checked,
      allow: lines($('allowList').value),
      hidden: lines($('hiddenList').value),
    },
  };
  await api('/panel/api/config', { method: 'POST', body });
  toast('已保存', 'ok');
  await load();
}

// ---- boot -------------------------------------------------------------------

function showGate() {
  $('gate').classList.remove('hidden');
  $('app').classList.add('hidden');
  $('logoutBtn').classList.add('hidden');
  $('keyInput').focus();
}

function showApp() {
  $('gate').classList.add('hidden');
  $('app').classList.remove('hidden');
  $('logoutBtn').classList.remove('hidden');
}

async function boot() {
  if (!key()) { showGate(); return; }
  try {
    await load();
    showApp();
  } catch (e) {
    if (e.status === 401) {
      localStorage.removeItem(KEY_STORE);
      showGate();
      toast('密钥无效', 'err');
    } else {
      showApp();
      toast('加载失败：' + e.message, 'err');
    }
  }
}

$('keySubmit').onclick = async () => {
  const v = $('keyInput').value.trim();
  if (!v) return;
  localStorage.setItem(KEY_STORE, v);
  $('keyInput').value = '';
  await boot();
};
$('keyInput').addEventListener('keydown', (e) => { if (e.key === 'Enter') $('keySubmit').click(); });

$('logoutBtn').onclick = () => { localStorage.removeItem(KEY_STORE); showGate(); };
$('refreshBtn').onclick = async () => {
  try { await load(); toast('已刷新', 'ok'); } catch (e) { toast(e.message, 'err'); }
};
$('testAllBtn').onclick = async () => {
  $('testAllBtn').disabled = true;
  try { await testAll(); } catch (e) { toast(e.message, 'err'); } finally { $('testAllBtn').disabled = false; }
};
$('usageBtn').onclick = async () => {
  $('usageBtn').disabled = true;
  try { await loadUsage(); } catch (e) { toast(e.message, 'err'); } finally { $('usageBtn').disabled = false; }
};
$('addBtn').onclick = async () => {
  $('addBtn').disabled = true;
  try { await addAccount(); } catch (e) { toast(e.message, 'err'); } finally { $('addBtn').disabled = false; }
};
$('importBtn').onclick = async () => {
  $('importBtn').disabled = true;
  try { await importLocal(); } catch (e) { toast(e.message, 'err'); } finally { $('importBtn').disabled = false; }
};
$('saveCfg').onclick = async () => {
  try { await saveConfig(); } catch (e) { toast(e.message, 'err'); }
};
$('saveKeysBtn').onclick = async () => {
  $('saveKeysBtn').disabled = true;
  try { await saveKeys(); } catch (e) { toast(e.message, 'err'); } finally { $('saveKeysBtn').disabled = false; }
};
$('pwdLoginBtn').onclick = async () => {
  $('pwdLoginBtn').disabled = true;
  try { await loginWithPassword(); } catch (e) { toast(e.message, 'err'); } finally { $('pwdLoginBtn').disabled = false; }
};
$('sendCodeBtn').onclick = async () => {
  $('sendCodeBtn').disabled = true;
  try { await sendCode(); } catch (e) { toast(e.message, 'err'); } finally { $('sendCodeBtn').disabled = false; }
};
$('verifyCodeBtn').onclick = async () => {
  $('verifyCodeBtn').disabled = true;
  try { await verifyCode(); } catch (e) { toast(e.message, 'err'); } finally { $('verifyCodeBtn').disabled = false; }
};

$('metricsBtn').onclick = async () => {
  $('metricsBtn').disabled = true;
  try { await loadMetrics(); toast('指标已刷新', 'ok'); } catch (e) { toast(e.message, 'err'); } finally { $('metricsBtn').disabled = false; }
};
$('logBtn').onclick = async () => {
  $('logBtn').disabled = true;
  try { await loadLogs(); } catch (e) { toast(e.message, 'err'); } finally { $('logBtn').disabled = false; }
};
// Channel filter buttons. aria-pressed is the source of truth so the styling
// and the state cannot drift apart.
for (const b of document.querySelectorAll('.logch')) {
  b.onclick = async () => {
    logChannel = b.dataset.ch || '';
    for (const o of document.querySelectorAll('.logch')) {
      o.setAttribute('aria-pressed', String(o === b));
    }
    try { await loadLogs(); } catch (e) { toast(e.message, 'err'); }
  };
}
$('queryBtn').onclick = async () => {
  $('queryBtn').disabled = true;
  try { await loadArchive(); } catch (e) { toast(e.message, 'err'); } finally { $('queryBtn').disabled = false; }
};

for (const tab of document.querySelectorAll('[role="tab"]')) {
  tab.onclick = () => {
    for (const t of document.querySelectorAll('[role="tab"]')) {
      t.setAttribute('aria-selected', String(t === tab));
    }
    $('pane-login').classList.toggle('hidden', tab.dataset.tab !== 'login');
    $('pane-paste').classList.toggle('hidden', tab.dataset.tab !== 'paste');
    $('pane-import').classList.toggle('hidden', tab.dataset.tab !== 'import');
  };
}

boot();
