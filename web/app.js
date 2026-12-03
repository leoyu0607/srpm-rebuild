'use strict';

// ---------- 共用 ----------
const $ = (s, el = document) => el.querySelector(s);
const app = $('#app');
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));

async function api(path, opts = {}) {
  const o = { ...opts, headers: { 'X-Requested-With': 'srpm-rebuild', ...(opts.headers || {}) } };
  if (o.json !== undefined) {
    o.body = JSON.stringify(o.json);
    o.headers['Content-Type'] = 'application/json';
    delete o.json;
  }
  const r = await fetch(path, o);
  let data = null;
  try { data = await r.json(); } catch { /* 非 JSON */ }
  if (!r.ok) throw new Error((data && data.error) || `HTTP ${r.status}`);
  return data;
}

let toastTimer;
function toast(msg, err = false) {
  const t = $('#toast');
  t.textContent = msg;
  t.className = 'toast' + (err ? ' err' : '');
  t.hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => (t.hidden = true), err ? 6000 : 2500);
}

function fmtBytes(n) {
  if (!n) return '0 B';
  const u = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return `${n.toFixed(i >= 2 ? 1 : 0)} ${u[i]}`;
}
function fmtDur(sec) {
  sec = Math.max(0, Math.round(sec));
  const h = Math.floor(sec / 3600), m = Math.floor((sec % 3600) / 60), s = sec % 60;
  return h ? `${h}:${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}` : `${m}:${String(s).padStart(2, '0')}`;
}
function fmtTime(t) {
  if (!t) return '';
  const d = new Date(t);
  if (isNaN(d) || d.getFullYear() < 2000) return '';
  return d.toLocaleString('zh-TW', { hour12: false, month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' });
}
function stateBadge(state, label) {
  const cls = state === 'done' ? 'ok' : state === 'failed' ? 'fail' : state === 'awaiting_confirm' ? 'warn' : 'run';
  return `<span class="badge ${cls}">${esc(label || state)}</span>`;
}
const ACTIVE = new Set(['uploaded', 'preparing_base', 'analyzing', 'installing_deps', 'building', 'verifying']);

async function copyText(text, btn) {
  try {
    await navigator.clipboard.writeText(text);
  } catch {
    const ta = document.createElement('textarea');
    ta.value = text; document.body.appendChild(ta); ta.select(); document.execCommand('copy'); ta.remove();
  }
  if (btn) { const o = btn.textContent; btn.textContent = '已複製'; setTimeout(() => (btn.textContent = o), 1200); }
}
document.addEventListener('click', (e) => {
  const b = e.target.closest('[data-copy]');
  if (b) copyText(b.getAttribute('data-copy'), b);
});

// ---------- 環境檢查狀態 ----------
let doctor = null;
async function loadDoctor(recheck = false) {
  doctor = recheck ? await api('/api/doctor/recheck', { method: 'POST' }) : await api('/api/doctor');
  const dot = $('#doc-dot');
  const hasWarn = doctor.checks.some((c) => c.status === 'warn');
  dot.className = 'dot ' + (doctor.ready ? (hasWarn ? 'warn' : 'ok') : 'fail');
  return doctor;
}

// ---------- 路由 ----------
let cleanup = null;
function route() {
  if (cleanup) { cleanup(); cleanup = null; }
  const h = location.hash.replace(/^#\/?/, '') || (doctor && !doctor.ready ? 'doctor' : 'new');
  const [page, id] = h.split('/');
  document.querySelectorAll('nav a').forEach((a) => a.classList.toggle('active', a.dataset.nav === page || (page === 'job' && a.dataset.nav === 'jobs')));
  const views = { new: viewNew, jobs: viewJobs, job: () => viewJob(id), images: viewImages, doctor: viewDoctor };
  (views[page] || viewNew)().catch((e) => { app.innerHTML = `<div class="banner fail">${esc(e.message)}</div>`; });
}
window.addEventListener('hashchange', route);

// ---------- 新工作 ----------
let osData = null;
async function viewNew() {
  osData = osData || await api('/api/os');
  const disabled = doctor && !doctor.ready;
  const saved = JSON.parse(localStorage.getItem('srpm-rebuild.last') || '{}');
  app.innerHTML = `
    <h1>新工作</h1>
    <p class="sub">上傳 SRPM、選擇客戶的 OS 版本，在相同版本的乾淨容器內重編。</p>
    ${disabled ? `<div class="banner fail"><b>環境檢查未通過</b>，編譯功能暫時停用。請到 <a href="#/doctor">環境檢查</a> 依指示修正後按「重新檢查」。</div>` : ''}
    <form id="f" class="panel">
      <label class="drop" id="drop">
        <input type="file" name="srpm" accept=".rpm" required>
        <div id="drop-text"><b>點選或拖曳 SRPM 到這裡</b><div class="muted small">只接受合法的 SRPM（以檔頭驗證）</div></div>
      </label>
      <div class="row" style="margin-top:16px">
        <label class="field"><span>發行版</span><select id="distro"></select></label>
        <label class="field"><span>版本</span><select name="os" id="ver"></select></label>
        <label class="field"><span>架構</span><select name="arch" id="arch">${osData.arches.map((a) => `<option>${a}</option>`).join('')}</select></label>
      </div>
      <p class="muted small" id="ver-hint" style="margin:-6px 0 8px"></p>
      <details class="adv">
        <summary>進階選項</summary>
        <div>
          <label class="check"><input type="checkbox" name="epel" value="1"> 啟用 EPEL</label>
          <label class="check"><input type="checkbox" name="nocheck" value="1"> 略過 %check（nocheck）</label>
        </div>
        <div class="row" style="margin-top:14px">
          <label class="field"><span>Release 後綴 <span class="hint">例如 .ai3，附加在 Release 後面</span></span><input type="text" name="release_suffix" placeholder=".rebuild1" pattern="[A-Za-z0-9._+~^]*"></label>
          <label class="field"><span>--with <span class="hint">逗號分隔</span></span><input type="text" name="with" placeholder="gssapi"></label>
          <label class="field"><span>--without <span class="hint">逗號分隔</span></span><input type="text" name="without" placeholder="tests"></label>
        </div>
        <label class="field"><span>--define <span class="hint">每行一個「巨集名稱 值」</span></span><textarea name="defines" placeholder="dist .el8_6"></textarea></label>
        <label class="field"><span>額外 BuildRequires <span class="hint">spec 沒宣告、但編譯需要的套件，從目標 repo 安裝（逗號分隔）</span></span><input type="text" name="extra_buildrequires" placeholder="pam-devel, gtk2-devel"></label>
        <label class="field"><span>額外相依 RPM <span class="hint">目標 repo 沒有、但編譯需要的套件（二進位 RPM，可多選）</span></span><input type="file" name="extra" accept=".rpm" multiple></label>
      </details>
      <div class="actions" style="margin-top:8px">
        <button class="primary" type="submit" ${disabled ? 'disabled' : ''}>上傳並分析</button>
        <span class="muted small">分析完成後會先列出相依比對結果，確認後才開始編譯。</span>
      </div>
      <div class="upload-progress" id="up" hidden><div class="bar"><i style="width:0"></i></div><div class="bar-meta"><span id="up-text">上傳中…</span></div></div>
    </form>`;

  const distroSel = $('#distro'), verSel = $('#ver'), archSel = $('#arch');
  distroSel.innerHTML = osData.distros.map((d) => `<option value="${d.Key}">${esc(d.Label)}</option>`).join('');
  const fillVers = () => {
    const ts = osData.targets.filter((t) => t.distro === distroSel.value);
    verSel.innerHTML = ts.map((t) => {
      const ready = t.ready.includes(archSel.value);
      return `<option value="${t.key}">${esc(t.label)}${ready ? '　✓ 已有環境' : ''}</option>`;
    }).join('');
  };
  const hint = () => {
    const t = osData.targets.find((x) => x.key === verSel.value);
    $('#ver-hint').textContent = t && t.ready.includes(archSel.value)
      ? '此版本已有編譯環境，可直接開始。'
      : '首次使用此版本：會先下載官方 image 並建立編譯環境（約數分鐘，之後會沿用）。';
  };
  distroSel.value = saved.distro || 'rocky';
  archSel.value = saved.arch || 'x86_64';
  fillVers();
  if (saved.os && [...verSel.options].some((o) => o.value === saved.os)) verSel.value = saved.os;
  else verSel.selectedIndex = verSel.options.length - 1;
  hint();
  distroSel.onchange = () => { fillVers(); verSel.selectedIndex = verSel.options.length - 1; hint(); };
  archSel.onchange = () => { const v = verSel.value; fillVers(); verSel.value = v; hint(); };
  verSel.onchange = hint;

  const drop = $('#drop'), fileInput = $('input[name=srpm]', drop);
  const showName = () => {
    const f = fileInput.files[0];
    if (f) $('#drop-text').innerHTML = `<div class="name">${esc(f.name)}</div><div class="muted small">${fmtBytes(f.size)} · 點選可更換</div>`;
  };
  fileInput.onchange = showName;
  ['dragenter', 'dragover'].forEach((ev) => drop.addEventListener(ev, (e) => { e.preventDefault(); drop.classList.add('over'); }));
  ['dragleave', 'drop'].forEach((ev) => drop.addEventListener(ev, (e) => { e.preventDefault(); drop.classList.remove('over'); }));
  drop.addEventListener('drop', (e) => { if (e.dataTransfer.files.length) { fileInput.files = e.dataTransfer.files; showName(); } });

  $('#f').onsubmit = (e) => {
    e.preventDefault();
    if (!fileInput.files.length) { toast('請選擇 SRPM 檔案', true); return; }
    localStorage.setItem('srpm-rebuild.last', JSON.stringify({ distro: distroSel.value, os: verSel.value, arch: archSel.value }));
    const fd = new FormData(e.target);
    const xhr = new XMLHttpRequest();
    const up = $('#up'), bar = $('i', up), btn = $('button[type=submit]');
    up.hidden = false; btn.disabled = true;
    xhr.upload.onprogress = (ev) => {
      if (ev.lengthComputable) {
        bar.style.width = (ev.loaded / ev.total * 100).toFixed(1) + '%';
        $('#up-text').textContent = `上傳中 ${fmtBytes(ev.loaded)} / ${fmtBytes(ev.total)}`;
      }
    };
    xhr.onload = () => {
      let data = {};
      try { data = JSON.parse(xhr.responseText); } catch { /* ignore */ }
      if (xhr.status >= 400) {
        toast(data.error || `上傳失敗（HTTP ${xhr.status}）`, true);
        up.hidden = true; btn.disabled = false;
        return;
      }
      location.hash = '#/job/' + data.id;
    };
    xhr.onerror = () => { toast('上傳失敗：連線中斷', true); up.hidden = true; btn.disabled = false; };
    xhr.open('POST', '/api/jobs');
    xhr.setRequestHeader('X-Requested-With', 'srpm-rebuild');
    xhr.send(fd);
  };
}

// ---------- 工作清單 ----------
async function viewJobs() {
  const jobs = await api('/api/jobs');
  app.innerHTML = `
    <h1>工作清單</h1><p class="sub">保留最近的 job；關掉頁面不影響背景執行。</p>
    <div class="panel" style="padding:6px 12px">
    ${jobs.length ? `<table><thead><tr><th>建立時間</th><th>套件</th><th>目標</th><th>狀態</th><th>驗證</th></tr></thead><tbody>
      ${jobs.map((j) => `<tr>
        <td class="muted">${fmtTime(j.created_at)}</td>
        <td><a href="#/job/${j.id}" class="mono">${esc(j.nvr)}</a></td>
        <td>${esc(j.target)} <span class="muted">${esc(j.arch)}</span></td>
        <td>${stateBadge(j.state, j.state_label)}${j.error ? `<div class="small st-missing">${esc(j.error)}</div>` : ''}</td>
        <td>${j.verify_ok === undefined || j.verify_ok === null ? '<span class="muted">—</span>' : j.verify_ok ? '<span class="st-ok">✔ 通過</span>' : '<span class="st-missing">✘ 失敗</span>'}</td>
      </tr>`).join('')}</tbody></table>` : '<p class="muted">還沒有任何工作。<a href="#/new">建立第一個</a></p>'}
    </div>`;
  const t = setInterval(async () => {
    if (jobs.some((j) => ACTIVE.has(j.state))) route();
  }, 5000);
  cleanup = () => clearInterval(t);
}

// ---------- Job 詳細 ----------
async function viewJob(id) {
  let job = await api('/api/jobs/' + id);
  let logLines = [];
  const decisions = {};
  let showAll = false;

  app.innerHTML = `<div id="head"></div><div id="error"></div><div id="progress" class="panel"></div>
    <div id="analysis"></div><div id="result"></div>
    <div class="panel"><details class="logbox" id="logbox"><summary>展開即時 log <a class="small" href="/api/jobs/${id}/log" target="_blank" style="margin-left:10px">完整 log</a></summary><pre class="log" id="log"></pre></details></div>`;

  const renderHead = () => {
    const s = job.srpm;
    const active = ACTIVE.has(job.state);
    $('#head').innerHTML = `
      <div class="actions" style="justify-content:space-between;margin-bottom:16px">
        <div>
          <h1 class="mono" style="font-size:20px">${esc(s.name)}-${esc(s.version)}-${esc(s.release)}</h1>
          <div class="muted">→ ${esc(job.target.label)} · ${esc(job.options.arch)} ${job.options.epel ? '· EPEL' : ''} ${job.options.nocheck ? '· nocheck' : ''} ${job.options.release_suffix ? '· Release 後綴 <code>' + esc(job.options.release_suffix) + '</code>' : ''} ${(job.options.extra_buildrequires || []).length ? '· 額外 BuildRequires <code>' + esc(job.options.extra_buildrequires.join(', ')) + '</code>' : ''}</div>
        </div>
        <div class="actions">${stateBadge(job.state, job.state_label)}
          ${active ? '<button class="sm danger" id="cancel">取消</button>' : '<button class="sm" id="del">刪除</button>'}</div>
      </div>`;
    const c = $('#cancel'), d = $('#del');
    if (c) c.onclick = async () => { if (confirm('確定取消這個工作？')) { try { await api(`/api/jobs/${id}/cancel`, { method: 'POST' }); } catch (e) { toast(e.message, true); } } };
    if (d) d.onclick = async () => { if (confirm('確定刪除這個工作與所有產出檔？')) { try { await api(`/api/jobs/${id}`, { method: 'DELETE' }); location.hash = '#/jobs'; } catch (e) { toast(e.message, true); } } };
    $('#error').innerHTML = job.state === 'failed' && job.error ? `<div class="banner fail"><b>失敗：</b>${esc(job.error)}</div>` : '';
  };

  const stageBar = (st) => {
    const el = (st.started_at ? (Date.now() - new Date(st.started_at)) / 1000 : 0);
    if (st.status !== 'running') return '';
    if (st.unit === 'bytes' && st.total > 0) {
      const pct = Math.min(100, st.current / st.total * 100);
      return `<div class="bar"><i style="width:${pct.toFixed(1)}%"></i></div>
        <div class="bar-meta"><span>${pct.toFixed(0)}% · ${fmtBytes(st.current)} / ${fmtBytes(st.total)}${st.rate ? ' · ' + fmtBytes(st.rate) + '/s' : ''}</span><span class="what">${esc(st.text || '')}</span></div>`;
    }
    if ((st.unit === 'pkgs' || st.unit === 'deps') && st.total > 0) {
      const pct = Math.min(100, st.current / st.total * 100);
      const unit = st.unit === 'pkgs' ? '套件' : '項';
      return `<div class="bar"><i style="width:${pct.toFixed(1)}%"></i></div>
        <div class="bar-meta"><span>${st.current} / ${st.total} ${unit}</span><span class="what">${esc(st.text || '')}</span></div>`;
    }
    if (st.key === 'rpmbuild') {
      const est = st.estimate_sec;
      const pct = est ? Math.min(98, el / est * 100) : 0;
      return `<div class="bar ${est ? '' : 'indet'}"><i style="width:${pct.toFixed(1)}%"></i></div>
        <div class="bar-meta"><span><span data-elapsed="${st.started_at}">${fmtDur(el)}</span>${est ? ' / 上次約 ' + fmtDur(est) : ''}</span><span class="what">rpmbuild：${esc(st.text || '%prep')}</span></div>`;
    }
    return `<div class="bar-meta" style="justify-content:flex-start;gap:10px"><span class="spinner"></span><span data-elapsed="${st.started_at}">${fmtDur(el)}</span><span class="what">${esc(st.text || '')}</span></div>`;
  };

  const renderProgress = () => {
    const groups = [
      { key: 'env', title: `準備 ${esc(job.target.label)} 環境（首次）` },
      { key: 'job', title: `重編 ${esc(job.srpm.name)}-${esc(job.srpm.version)}` },
    ];
    let html = '';
    for (const g of groups) {
      const stages = job.stages.filter((s) => s.group === g.key);
      if (!stages.length) continue;
      const icon = (s) => s.status === 'done' ? '✔' : s.status === 'failed' ? '✘' : '';
      const running = stages.find((s) => s.status === 'running');
      html += `<div class="group"><div class="group-title">${g.title}</div>
        <div class="steps">${stages.map((s) => `<span class="step ${s.status}" title="${esc(s.text || '')}"><span class="ic">${icon(s)}</span>${esc(s.label)}${s.key === 'rpmbuild' && s.status === 'running' && s.text ? '：' + esc(s.text) : ''}</span>`).join('')}</div>
        ${running ? stageBar(running) : ''}
        ${stages.filter((s) => s.status === 'failed' && s.text).map((s) => `<div class="small st-missing">${esc(s.label)}：${esc(s.text)}</div>`).join('')}
      </div>`;
    }
    $('#progress').innerHTML = html;
  };

  const statusIcon = { ok: '<span class="st-ok">✅</span>', version: '<span class="st-version">⚠️</span>', usrmove: '<span class="st-version">⚠️</span>', missing: '<span class="st-missing">❌</span>', rich: '<span class="st-rich">◇</span>' };
  const statusText = { ok: '可滿足', version: '版本不足', usrmove: '目標已將 /bin、/sbin 併入 /usr，改用 /usr 路徑即可滿足', missing: 'repo 找不到', rich: '條件式相依（無法自動判斷）' };
  let extraBR = null; // 「額外 BuildRequires」輸入框目前的內容

  const renderAnalysis = () => {
    const a = job.analysis;
    if (!a) { $('#analysis').innerHTML = ''; return; }
    const editable = !ACTIVE.has(job.state);
    if (extraBR === null) extraBR = (job.options.extra_buildrequires || []).join(', ');
    // 初始決定：沿用上次的決定，否則用建議值
    if (!Object.keys(decisions).length) {
      for (const it of a.items) {
        if (it.added) continue;
        const prev = job.decisions && job.decisions[it.name];
        if (prev) decisions[it.name] = prev;
        else if (it.suggest) decisions[it.name] = it.suggest;
      }
    }
    const items = showAll ? a.items : a.items.filter((x) => x.status !== 'ok');
    const okCount = a.items.filter((x) => x.status === 'ok').length;
    const row = (it) => {
      const d = decisions[it.name] || '';
      let sel;
      if (it.added) {
        sel = '<span class="badge run">額外加入</span>';
      } else if (it.status === 'ok' && !d) {
        sel = '<span class="muted small">—</span>';
      } else {
        sel = `<select data-dep="${esc(it.name)}" ${editable ? '' : 'disabled'}>
          <option value="" ${d === '' ? 'selected' : ''}>不處理</option>
          ${it.status === 'usrmove' || d === 'usrmove' ? `<option value="usrmove" ${d === 'usrmove' ? 'selected' : ''}>改用 /usr 路徑</option>` : ''}
          ${it.op ? `<option value="relax" ${d === 'relax' ? 'selected' : ''}>放寬版本限制</option>` : ''}
          <option value="remove" ${d === 'remove' ? 'selected' : ''}>移除</option></select>`;
      }
      return `<tr><td title="${statusText[it.status] || ''}">${statusIcon[it.status] || ''}</td>
        <td class="dep-req">${esc(it.req)}<div class="small muted">${statusText[it.status] || esc(it.status)}</div></td>
        <td class="dep-req">${it.available ? esc(it.available) : '<span class="muted">—</span>'}</td>
        <td>${sel}</td></tr>`;
    };
    const canBuild = editable && doctor && doctor.ready;
    const btnLabel = job.state === 'awaiting_confirm' ? '開始重編' : '重新編譯';
    $('#analysis').innerHTML = `<div class="panel">
      <div class="actions" style="justify-content:space-between"><h2 style="margin:0">相依分析</h2>
        <span class="muted small">${a.items.length} 項 BuildRequires · ${okCount} 項可滿足 · ${a.issues} 項有問題</span></div>
      ${a.note ? `<div class="banner warn small" style="margin-top:12px">${esc(a.note)}</div>` : ''}
      ${a.issues ? `<p class="muted small">⚠️ 版本不足的項目預設「放寬版本限制」，/bin 等舊路徑預設「改用 /usr 路徑」；❌ 找不到的項目建議啟用 EPEL、上傳額外相依 RPM，或選擇「移除」。放寬無法解決原始碼真的用到新 API 的情況。</p>` : `<p class="st-ok small">所有 BuildRequires 都可由目標 repo 滿足。</p>`}
      ${items.length ? `<table><thead><tr><th style="width:36px"></th><th>BuildRequires</th><th>目標 repo 最新版本</th><th style="width:170px">處理方式</th></tr></thead><tbody>${items.map(row).join('')}</tbody></table>` : ''}
      ${okCount ? `<p style="margin:10px 0 0"><a href="javascript:void 0" id="toggle-all" class="small">${showAll ? '只顯示有問題的項目' : `顯示全部 ${a.items.length} 項`}</a></p>` : ''}
      ${editable && (job.state === 'awaiting_confirm' || job.state === 'done' || job.state === 'failed') ? `
        <label class="field" style="margin:16px 0 0"><span>額外 BuildRequires <span class="hint">spec 沒宣告、但編譯需要的套件，從目標 repo 安裝（逗號分隔，例如 pam-devel）；修改後直接重新編譯即可，不需重新上傳</span></span>
          <input type="text" id="extra-br" value="${esc(extraBR)}" placeholder="pam-devel, gtk2-devel"></label>
        <div class="actions" style="margin-top:12px">
        <button class="primary" id="build" ${canBuild ? '' : 'disabled'}>${btnLabel}</button>
        ${!canBuild ? '<span class="small st-missing">環境檢查未通過</span>' : ''}</div>` : ''}
    </div>`;
    app.querySelectorAll('select[data-dep]').forEach((s) => (s.onchange = () => { decisions[s.dataset.dep] = s.value; }));
    const ebr = $('#extra-br');
    if (ebr) ebr.oninput = () => { extraBR = ebr.value; };
    const tg = $('#toggle-all');
    if (tg) tg.onclick = () => { showAll = !showAll; renderAnalysis(); };
    const b = $('#build');
    if (b) b.onclick = async () => {
      b.disabled = true;
      const clean = {};
      for (const [k, v] of Object.entries(decisions)) if (v) clean[k] = v;
      const br = (extraBR || '').split(/[\s,]+/).filter(Boolean);
      try { job = await api(`/api/jobs/${id}/build`, { method: 'POST', json: { decisions: clean, extra_buildrequires: br } }); renderAll(); }
      catch (e) { toast(e.message, true); b.disabled = false; }
    };
  };

  const renderResult = () => {
    let html = '';
    if (job.spec_changes && job.spec_changes.length || job.spec_not_found && job.spec_not_found.length) {
      html += `<div class="panel"><h2>spec 變更</h2><ul class="plain">
        ${(job.spec_changes || []).map((c) => `<li class="mono small">${esc(c)}</li>`).join('')}
        ${(job.spec_not_found || []).map((n) => `<li class="small st-version">⚠ spec 中找不到 <code>${esc(n)}</code>（可能由巨集產生），未修改</li>`).join('')}</ul></div>`;
    }
    const v = job.verify;
    if (v) {
      const cls = v.skipped ? 'warn' : v.ok ? 'ok' : 'fail';
      const msg = v.skipped ? '沒有可試裝的二進位 RPM' : v.ok ? '✔ 安裝驗證通過：產出的 RPM 可在乾淨的目標環境中解開所有相依' : '✘ 安裝驗證失敗：以下相依在目標環境中解不開';
      html += `<div class="panel"><h2>安裝驗證</h2><div class="banner ${cls}" style="margin-bottom:${v.problems && v.problems.length ? 12 : 0}px">${msg}</div>
        ${v.problems && v.problems.length ? `<ul class="plain">${v.problems.map((p) => `<li class="mono small">${esc(p)}</li>`).join('')}</ul>` : ''}</div>`;
    }
    if (job.artifacts && job.artifacts.length) {
      const kindLabel = { rpm: 'RPM', srpm: '新 SRPM', log: 'build.log', report: '驗證報告' };
      html += `<div class="panel"><div class="actions" style="justify-content:space-between;margin-bottom:10px"><h2 style="margin:0">產出檔案</h2>
        <a class="btn primary sm" href="/api/jobs/${id}/artifacts">⬇ 全部下載（zip）</a></div>
        <table><tbody>${job.artifacts.map((a) => `<tr><td><span class="badge">${kindLabel[a.kind] || a.kind}</span></td>
          <td><a class="mono" href="/api/jobs/${id}/artifacts/${encodeURIComponent(a.name)}">${esc(a.name)}</a></td>
          <td class="num muted">${fmtBytes(a.size)}</td></tr>`).join('')}</tbody></table></div>`;
    }
    $('#result').innerHTML = html;
  };

  const renderAll = () => { renderHead(); renderProgress(); renderAnalysis(); renderResult(); };

  const logEl = $('#log');
  const appendLog = (lines, reset) => {
    if (reset) logLines = [];
    logLines.push(...lines);
    if (logLines.length > 5000) logLines = logLines.slice(-5000);
    const atBottom = logEl.scrollHeight - logEl.scrollTop - logEl.clientHeight < 40;
    logEl.textContent = logLines.join('\n');
    if (atBottom || reset) logEl.scrollTop = logEl.scrollHeight;
  };
  if (ACTIVE.has(job.state)) $('#logbox').open = false;
  renderAll();

  // SSE：關掉頁面再回來，會從目前狀態繼續顯示
  const es = new EventSource(`/api/jobs/${id}/events`);
  let lastAnalysis = JSON.stringify(job.analysis || null);
  const onJob = (j) => {
    const prevState = job.state;
    job = j;
    renderHead(); renderProgress(); renderResult();
    const a = JSON.stringify(job.analysis || null);
    if (a !== lastAnalysis || prevState !== job.state) { lastAnalysis = a; renderAnalysis(); }
  };
  es.addEventListener('stage', (e) => onJob(JSON.parse(e.data)));
  es.addEventListener('done', (e) => onJob(JSON.parse(e.data)));
  es.addEventListener('error', (e) => { if (e.data) { const m = JSON.parse(e.data); toast(m.message, true); } });
  es.addEventListener('progress', (e) => {
    const st = JSON.parse(e.data);
    const i = job.stages.findIndex((s) => s.key === st.key);
    if (i >= 0) { job.stages[i] = st; renderProgress(); }
  });
  es.addEventListener('log', (e) => { const d = JSON.parse(e.data); appendLog(d.lines || [], d.reset); });

  const timer = setInterval(() => {
    app.querySelectorAll('[data-elapsed]').forEach((el) => {
      const t = el.getAttribute('data-elapsed');
      if (t) el.textContent = fmtDur((Date.now() - new Date(t)) / 1000);
    });
    // rpmbuild 估算進度條
    const rb = job.stages.find((s) => s.key === 'rpmbuild' && s.status === 'running');
    if (rb && rb.estimate_sec) renderProgress();
  }, 1000);
  cleanup = () => { es.close(); clearInterval(timer); };
}

// ---------- 映像管理 ----------
async function viewImages() {
  osData = osData || await api('/api/os');
  const load = async () => {
    const v = await api('/api/images');
    const pct = v.limit ? Math.min(100, v.used / v.limit * 100) : 0;
    $('#img-body').innerHTML = `
      ${v.error ? `<div class="banner fail">${esc(v.error)}</div>` : ''}
      <div class="panel">
        <div class="usage"><b>${fmtBytes(v.used)}</b> <span class="muted">已使用${v.limit ? ` / 上限 ${fmtBytes(v.limit)}（超過時依最後使用時間自動清理，使用中的不會刪）` : '（未設定上限）'}</span></div>
        ${v.limit ? `<div class="bar"><i style="width:${pct.toFixed(1)}%;${pct > 90 ? 'background:var(--fail)' : ''}"></i></div>` : ''}
      </div>
      ${v.building && v.building.length ? `<div class="panel"><h2>建立中</h2>${v.building.map((b) => `
        <div style="margin-bottom:12px"><div class="actions" style="justify-content:space-between"><b>${esc(b.label)}</b>
        <span class="small ${b.error ? 'st-missing' : 'muted'}">${b.error ? '失敗：' + esc(b.error) : b.done ? '✔ 完成' : esc(b.stage)}</span></div>
        ${!b.done ? `<div class="bar" style="margin-top:6px"><i style="width:${b.percent.toFixed(1)}%"></i></div><div class="bar-meta"><span class="what">${esc(b.text)}</span></div>` : ''}</div>`).join('')}</div>` : ''}
      <div class="panel" style="padding:6px 12px">
        ${v.images && v.images.length ? `<table><thead><tr><th>環境</th><th>tag</th><th class="num">大小</th><th>建立</th><th>最後使用</th><th></th></tr></thead><tbody>
        ${v.images.map((im) => `<tr>
          <td><b>${esc(im.label.replace('（最新版）', ''))}</b><div class="small">${im.in_use ? '<span class="badge run">使用中</span>' : ''} ${im.vault ? '<span class="badge">vault（內容固定）</span>' : '<span class="badge warn">最新版</span>'}</div></td>
          <td class="mono small">${esc(im.tag)}</td>
          <td class="num">${fmtBytes(im.size)}</td>
          <td class="muted small">${fmtTime(im.created)}</td>
          <td class="muted small">${fmtTime(im.last_used)}</td>
          <td><button class="sm danger" data-del="${esc(im.tag)}" ${im.in_use ? 'disabled' : ''}>刪除</button></td></tr>`).join('')}</tbody></table>`
          : '<p class="muted">還沒有任何 base 環境。第一次編譯某個版本時會自動建立，也可以在下方預先建立。</p>'}
      </div>
      ${v.volumes && v.volumes.length ? `<div class="panel" style="padding:6px 12px"><table><thead><tr><th>dnf 快取 volume</th><th class="num">大小</th><th></th></tr></thead><tbody>
        ${v.volumes.map((vo) => `<tr><td class="mono small">${esc(vo.name)}</td><td class="num">${fmtBytes(vo.size)}</td><td><button class="sm danger" data-del="vol:${esc(vo.name)}">刪除</button></td></tr>`).join('')}</tbody></table></div>` : ''}`;
    app.querySelectorAll('[data-del]').forEach((b) => (b.onclick = async () => {
      if (!confirm(`確定刪除 ${b.dataset.del}？下次使用時會重新建立。`)) return;
      try { await api('/api/images/' + encodeURIComponent(b.dataset.del), { method: 'DELETE' }); toast('已刪除'); load(); }
      catch (e) { toast(e.message, true); }
    }));
    return v;
  };
  app.innerHTML = `<h1>映像管理</h1><p class="sub">每個 OS 小版本的編譯環境（base image）用到才建、建過保存；vault 小版本內容不會再變，cache 永遠有效。</p>
    <div id="img-body"></div>
    <div class="panel"><h2>預先建立／重建環境</h2>
      <div class="row">
        <label class="field"><span>版本</span><select id="p-os">${osData.targets.map((t) => `<option value="${t.key}">${esc(t.label)}</option>`).join('')}</select></label>
        <label class="field" style="flex:0 1 160px"><span>架構</span><select id="p-arch">${osData.arches.map((a) => `<option>${a}</option>`).join('')}</select></label>
        <label class="field" style="flex:0 1 auto;justify-content:center"><label class="check"><input type="checkbox" id="p-force"> 強制重建</label></label>
        <div class="field" style="flex:0 1 auto"><button class="primary" id="p-go">建立</button></div>
      </div>
      <p class="muted small" style="margin:0">「最新版」（尚未進 vault 的小版本）會在設定的天數後自動重建；也可勾選「強制重建」立即更新。</p>
    </div>`;
  $('#p-go').onclick = async () => {
    try {
      await api('/api/images/prepare', { method: 'POST', json: { os: $('#p-os').value, arch: $('#p-arch').value, force: $('#p-force').checked } });
      toast('已開始建立'); load();
    } catch (e) { toast(e.message, true); }
  };
  let v = await load();
  const t = setInterval(async () => {
    if (v.building && v.building.some((b) => !b.done)) v = await load();
  }, 2000);
  cleanup = () => clearInterval(t);
}

// ---------- 環境檢查 ----------
async function viewDoctor(recheck = false) {
  const d = recheck ? await loadDoctor(true) : (doctor || await loadDoctor());
  const icon = { ok: '<span class="st-ok">✔</span>', warn: '<span class="st-version">⚠</span>', fail: '<span class="st-missing">✘</span>', skip: '<span class="muted">–</span>' };
  const env = d.env || {};
  app.innerHTML = `
    <div class="actions" style="justify-content:space-between"><div><h1>環境檢查</h1>
      <p class="sub">${esc(env.os_name || '')}${env.wsl ? ' · WSL2' : ''} · 使用者 ${esc(env.user || '')} · 檢查時間 ${fmtTime(d.checked_at)}</p></div>
      <button id="re">重新檢查</button></div>
    ${d.ready ? `<div class="banner ok"><b>✔ 環境就緒</b>，使用 ${esc(d.engine)}（${esc(d.socket)}）。</div>`
      : `<div class="banner fail"><b>✘ 環境檢查未通過</b>：編譯功能暫時停用。依下方指示修正後按「重新檢查」即可，不需重啟服務。</div>`}
    <div class="panel">${d.checks.map((c) => `
      <div class="check-item"><div class="ic">${icon[c.status] || ''}</div><div>
        <div class="title">${c.id}. ${esc(c.title)}</div>
        <div class="${c.status === 'fail' ? 'st-missing' : 'muted'} small">${esc(c.detail)}</div>
        ${c.notes && c.notes.length ? `<ul class="notes">${c.notes.map((n) => `<li>${esc(n)}</li>`).join('')}</ul>` : ''}
        ${c.fix && c.fix.length ? c.fix.map((f) => f.startsWith('#')
          ? `<div class="cmd comment"><code>${esc(f)}</code></div>`
          : `<div class="cmd"><code>${esc(f)}</code><button class="sm" data-copy="${esc(f)}">複製</button></div>`).join('') : ''}
      </div></div>`).join('')}
    </div>
    <p class="muted small">指令只顯示、不會自動執行（需要 sudo，由你決定）。也可以在終端機執行 <code>srpm-rebuild doctor --fix</code>，確認後才會用 sudo 執行。</p>`;
  $('#re').onclick = async (e) => {
    e.target.disabled = true; e.target.innerHTML = '<span class="spinner"></span> 檢查中…';
    try { await viewDoctor(true); } catch (err) { toast(err.message, true); e.target.disabled = false; }
  };
}

// ---------- 啟動 ----------
(async () => {
  try { await loadDoctor(); } catch (e) { toast('無法取得環境檢查結果：' + e.message, true); }
  route();
})();
