(() => {
  const TOKEN_KEY = 'fluxgate_admin_token';
  let token = localStorage.getItem(TOKEN_KEY) || '';
  let pollTimer = null;
  let autoRefreshTimer = null;
  let activeGuideTab = 'claude';
  let latestRawKey = '';
  let latestRawKeyId = '';
  let currentRouting = {
    defaultProModel: 'qwen3.8max',
    defaultFastModel: 'deepseek-flash',
    fastModelDisableThinking: true,
    customAliases: {}
  };

  const $ = (id) => document.getElementById(id);

  function toast(msg) {
    const el = $('toast');
    el.textContent = msg;
    el.classList.remove('hidden');
    clearTimeout(el._t);
    el._t = setTimeout(() => el.classList.add('hidden'), 2600);
  }

  async function copyText(text, msg = '已复制到剪贴板', triggerBtn = null) {
    try {
      if (navigator.clipboard && navigator.clipboard.writeText) {
        await navigator.clipboard.writeText(text);
      } else {
        const ta = document.createElement('textarea');
        ta.value = text;
        ta.style.position = 'fixed';
        ta.style.opacity = '0';
        document.body.appendChild(ta);
        ta.select();
        document.execCommand('copy');
        document.body.removeChild(ta);
      }
      if (triggerBtn) {
        const prev = triggerBtn.dataset.origLabel || triggerBtn.textContent;
        triggerBtn.dataset.origLabel = prev;
        triggerBtn.textContent = '已复制 ✓';
        clearTimeout(triggerBtn._copyTimer);
        triggerBtn._copyTimer = setTimeout(() => {
          triggerBtn.textContent = prev;
        }, 1400);
      }
      toast(msg);
    } catch {
      toast('复制失败，请手动选中复制');
    }
  }

  function formatAliasesText(aliasMap) {
    if (!aliasMap || typeof aliasMap !== 'object') return '';
    return Object.entries(aliasMap)
      .filter(([k, v]) => k && v)
      .sort(([a], [b]) => a.localeCompare(b))
      .map(([k, v]) => `${k}=${v}`)
      .join('\n');
  }

  function parseAliasesText(raw) {
    const out = {};
    const lines = String(raw || '').split(/\r?\n/);
    for (const rawLine of lines) {
      const line = rawLine.trim();
      if (!line || line.startsWith('#')) continue;
      const eqIdx = line.indexOf('=');
      if (eqIdx <= 0 || eqIdx === line.length - 1) {
        throw new Error(`自定义别名格式无效（需为 alias=target）：${line}`);
      }
      const alias = line.slice(0, eqIdx).trim().toLowerCase();
      const target = line.slice(eqIdx + 1).trim();
      if (!alias || !target) {
        throw new Error(`自定义别名格式无效（需为 alias=target）：${line}`);
      }
      out[alias] = target;
    }
    return out;
  }

  function getProtocolKind(l) {
    if (typeof l === 'string') {
      if (l === 'anthropic') return 'anthropic';
      if (l === 'responses') return 'responses';
      return 'chat';
    }
    if (l.protocol === 'anthropic' || l.type === 'anthropic' || l.type === 'anthropic_error') return 'anthropic';
    if (l.protocol === 'responses' || l.type === 'responses' || l.type === 'responses_error') return 'responses';
    return 'chat';
  }

  function renderProtocolBadge(kind) {
    if (kind === 'anthropic') return `<span class="badge badge-proto-claude">Claude</span>`;
    if (kind === 'responses') return `<span class="badge badge-proto-resp">Responses</span>`;
    return `<span class="badge badge-proto-chat">Chat</span>`;
  }

  function updateRoutingSummaryBadge() {
    const badge = $('routing-summary-badge');
    if (!badge) return;
    const pro = currentRouting.defaultProModel || 'qwen3.8max';
    const fast = currentRouting.defaultFastModel || 'deepseek-flash';
    const fastSuffix = currentRouting.fastModelDisableThinking ? ':nothink' : '';
    const aliasCount = Object.keys(currentRouting.customAliases || {}).length;
    const aliasTag = aliasCount > 0 ? ` · 别名 ×${aliasCount}` : '';
    badge.textContent = `Pro → ${pro} · Fast → ${fast}${fastSuffix}${aliasTag}`;
  }

  function renderClientGuides() {
    const baseOrigin = `${location.protocol}//${location.host}`;
    const baseUrl = `${baseOrigin}/v1`;
    const sampleKey = latestRawKey || 'sk-fg-your_api_key';
    const proModel = currentRouting.defaultProModel || 'qwen3.8max';
    const fastModel = currentRouting.defaultFastModel || 'deepseek-flash';
    const fastDisplay = currentRouting.fastModelDisableThinking ? `${fastModel}:nothink` : fastModel;

    const badge = $('guide-key-badge');
    if (badge) {
      if (latestRawKey) {
        badge.className = 'badge badge-ok';
        badge.textContent = '已自动填入新创建令牌';
      } else {
        badge.className = 'badge badge-neutral';
        badge.textContent = baseOrigin;
      }
    }

    const claudeNote = $('claude-route-note');
    if (claudeNote) {
      claudeNote.innerHTML = `原生兼容 Anthropic Messages 流式协议（含 <code>thinking_delta</code> + <code>signature_delta</code> 多轮思考签名与 <code>/v1/messages/count_tokens</code>）。当前自动将 <code>claude-sonnet / opus</code> 路由至 <code>${esc(proModel)}</code>，<code>claude-haiku</code> 路由至 <code>${esc(fastDisplay)}</code>，并兼容误配 <code>/v1/v1/messages</code> 路径容错！`;
    }

    const claudeShell = [
      `export ANTHROPIC_BASE_URL="${baseOrigin}"`,
      `export ANTHROPIC_API_KEY="${sampleKey}"`,
      'claude'
    ].join('\n');

    const claudeSettingsJson = JSON.stringify({
      env: {
        ANTHROPIC_BASE_URL: baseOrigin,
        ANTHROPIC_API_KEY: sampleKey
      }
    }, null, 2);

    const piConfig = {
      $schema: 'https://pi.dev/schemas/models.schema.json',
      providers: {
        fluxgate: {
          name: 'FluxGate',
          baseUrl,
          api: 'openai-completions',
          apiKey: sampleKey,
          compat: {
            supportsDeveloperRole: true,
            supportsReasoningEffort: true,
            requiresReasoningContentOnAssistantMessages: true
          },
          models: [
            {
              id: 'deepseek-flash',
              name: 'DeepSeek Flash',
              reasoning: true,
              input: ['text', 'image'],
              contextWindow: 131072,
              maxTokens: 16384
            },
            {
              id: 'glm-5.4',
              name: 'GLM-5.4',
              reasoning: true,
              input: ['text', 'image'],
              contextWindow: 131072,
              maxTokens: 16384
            },
            {
              id: 'qwen3.8max',
              name: 'Qwen3.8-Max',
              reasoning: true,
              input: ['text', 'image'],
              contextWindow: 131072,
              maxTokens: 16384
            },
            {
              id: 'qwen4-max',
              name: 'Qwen4-Max',
              reasoning: true,
              input: ['text', 'image'],
              contextWindow: 131072,
              maxTokens: 16384
            }
          ]
        }
      }
    };

    const codexToml = [
      '# ~/.codex/config.toml',
      `# 启动前导出网关令牌: export FLUXGATE_API_KEY="${sampleKey}"`,
      `model = "${proModel}"`,
      'model_provider = "fluxgate"',
      'model_reasoning_effort = "high"',
      '',
      '[model_providers.fluxgate]',
      'name = "FluxGate"',
      `base_url = "${baseUrl}"`,
      'env_key = "FLUXGATE_API_KEY"',
      'wire_api = "responses"'
    ].join('\n');

    const sdkSnippet = [
      'from openai import OpenAI',
      '',
      'client = OpenAI(',
      `    base_url="${baseUrl}",`,
      `    api_key="${sampleKey}",`,
      ')',
      '',
      '# 1) Chat Completions (/v1/chat/completions) + 模型后缀直控思考档位',
      '#    - ":nothink" 关闭思考，追求极致首包响应速度',
      '#    - ":high"    免传额外 SDK 参数，强制拉满深度推理',
      'fast = client.chat.completions.create(',
      '    model="deepseek-flash:nothink",',
      '    messages=[{"role": "user", "content": "提炼这段日志的报错根因"}],',
      ')',
      '',
      'deep = client.chat.completions.create(',
      `    model="${proModel}:high",`,
      '    messages=[{"role": "user", "content": "设计无锁环形缓冲区的并发读写边界"}],',
      '    stream=True,',
      ')',
      '',
      '# 2) 原生 Responses API (/v1/responses) — 兼容 Codex / OpenAI Agent SDK',
      'resp = client.responses.create(',
      '    model="glm-5.4",',
      '    instructions="你是一名严谨的系统架构师。",',
      '    input="对比 epoll 水平触发与边缘触发在高并发网关中的取舍",',
      '    reasoning={"effort": "high"},',
      ')',
      '',
      `# 3) Anthropic SDK (/v1/messages): base_url="${baseOrigin}", api_key="${sampleKey}"`
    ].join('\n');

    const elClaude = $('code-guide-claude');
    const elClaudeJson = $('code-guide-claude-json');
    const elPi = $('code-guide-pi');
    const elCodex = $('code-guide-codex');
    const elSdk = $('code-guide-sdk');
    if (elClaude) elClaude.textContent = claudeShell;
    if (elClaudeJson) elClaudeJson.textContent = claudeSettingsJson;
    if (elPi) elPi.textContent = JSON.stringify(piConfig, null, 2);
    if (elCodex) elCodex.textContent = codexToml;
    if (elSdk) elSdk.textContent = sdkSnippet;
  }

  async function api(path, opts = {}) {
    const headers = { ...(opts.headers || {}) };
    if (token) headers['Authorization'] = `Bearer ${token}`;
    if (opts.body && typeof opts.body === 'object') {
      headers['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(opts.body);
    }
    const res = await fetch(path, { ...opts, headers });
    const data = await res.json().catch(() => ({}));
    if (res.status === 401 && path !== '/admin/api/login' && path !== '/admin/api/boot') {
      showLogin();
      throw new Error(data.error || '会话已过期');
    }
    if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
    return data;
  }

  function showLogin() {
    clearInterval(autoRefreshTimer);
    $('app-view').classList.add('hidden');
    $('login-view').classList.remove('hidden');
  }

  function showApp() {
    $('login-view').classList.add('hidden');
    $('app-view').classList.remove('hidden');
    refreshAll();
    clearInterval(autoRefreshTimer);
    autoRefreshTimer = setInterval(refreshTelemetryOnly, 5000);
  }

  function esc(s) {
    return String(s ?? '').replace(/[&<>"']/g, (c) => ({
      '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'
    }[c]));
  }

  function fmtUs(us) {
    if (!us || us <= 0) return '0µs';
    if (us < 1000) return `${us}µs`;
    return `${(us / 1000).toFixed(1)}ms`;
  }

  async function refreshAll() {
    try {
      const [st, stats, logsResp] = await Promise.all([
        api('/admin/api/state'),
        api('/admin/api/stats'),
        api('/admin/api/logs?n=40')
      ]);
      renderState(st);
      renderStats(stats, st.runtime);
      renderWaterfall(logsResp.logs || []);
    } catch (e) {
      toast(e.message);
    }
  }

  async function refreshTelemetryOnly() {
    if ($('tab-telemetry').classList.contains('hidden')) return;
    try {
      const [stats, logsResp] = await Promise.all([
        api('/admin/api/stats'),
        api('/admin/api/logs?n=40')
      ]);
      renderStats(stats, null);
      renderWaterfall(logsResp.logs || []);
    } catch {}
  }

  function renderState(st) {
    const rt = st.runtime || {};
    const signer = rt.signer || {};
    const badge = $('wasm-badge');
    if (signer.ok) {
      badge.className = 'badge badge-ok';
      badge.textContent = `WASM AOT x${signer.poolSize} · ${(signer.sha256 || '').slice(0, 8)}`;
    } else {
      badge.className = 'badge badge-err';
      badge.textContent = 'WASM 缺失';
    }

    $('base-url-code').textContent = `${location.protocol}//${location.host}/v1`;

    // Populate Probe & Routing Model Selectors
    const populateModelSelect = (selectEl, defaultId) => {
      if (!selectEl || !Array.isArray(st.models) || st.models.length === 0) return;
      if (selectEl.dataset.populated === '1') return;
      selectEl.innerHTML = '';
      st.models.forEach((m) => {
        const opt = document.createElement('option');
        opt.value = m.id;
        opt.textContent = `${m.id} → ${m.upstream} (${m.name})`;
        if (m.id === defaultId) opt.selected = true;
        selectEl.appendChild(opt);
      });
      selectEl.dataset.populated = '1';
    };

    populateModelSelect($('probe-model'), 'deepseek-flash');
    populateModelSelect($('route-pro-model'), 'qwen3.8max');
    populateModelSelect($('route-fast-model'), 'deepseek-flash');

    // Sync Cross-Ecosystem Routing Settings
    if (st.routing && typeof st.routing === 'object') {
      currentRouting = {
        defaultProModel: st.routing.defaultProModel || 'qwen3.8max',
        defaultFastModel: st.routing.defaultFastModel || 'deepseek-flash',
        fastModelDisableThinking: st.routing.fastModelDisableThinking !== false,
        customAliases: st.routing.customAliases || {}
      };
      const proSel = $('route-pro-model');
      const fastSel = $('route-fast-model');
      const fastChk = $('route-fast-nothink');
      const aliasTa = $('route-aliases');
      if (proSel) proSel.value = currentRouting.defaultProModel;
      if (fastSel) fastSel.value = currentRouting.defaultFastModel;
      if (fastChk) fastChk.checked = Boolean(currentRouting.fastModelDisableThinking);
      if (aliasTa && document.activeElement !== aliasTa) {
        aliasTa.value = formatAliasesText(currentRouting.customAliases);
      }
    }
    updateRoutingSummaryBadge();
    renderClientGuides();
    renderOnboarding(st);

    // Account Card
    const accBox = $('account-card');
    const acc = st.account;
    if (!acc) {
      accBox.innerHTML = `<div class="muted">当前尚未绑定账号。点击右上角「扫码授权登录」即可使用固定设备画像安全接入。</div>`;
    } else {
      const rem = acc.quota?.remaining ?? '—';
      const tot = acc.quota?.total ?? '—';
      const bal = acc.balance?.balance ?? '—';
      const stBadge = acc.status === 'ok'
        ? `<span class="badge badge-ok">正常可用</span>`
        : `<span class="badge badge-err">${esc(acc.status)}</span>`;
      accBox.innerHTML = `
        <div class="wf-top">
          <div>
            <strong>${esc(acc.name || acc.email || acc.uid)}</strong>
            <span class="muted">(${esc(acc.email || acc.uid)})</span>
          </div>
          <div class="row-gap">
            ${stBadge}
            <button id="btn-acc-del" class="btn btn-danger btn-xs">解绑</button>
          </div>
        </div>
        <div class="wf-detail" style="margin-top:10px">
          <span>套餐: ${esc(acc.plan || '标准')}</span>
          <span>配额余量: ${esc(rem)} / ${esc(tot)}</span>
          <span>积分余额: ${esc(bal)}</span>
          <span>固定设备: ${esc(acc.machineShort)} (${esc(acc.device?.machineOS || '')})</span>
        </div>
      `;
      const delBtn = $('btn-acc-del');
      if (delBtn) {
        delBtn.onclick = async () => {
          if (!confirm('确认解绑当前千问办公账号？')) return;
          await api('/admin/api/account/delete', { method: 'POST', body: {} });
          toast('已解绑账号');
          refreshAll();
        };
      }
    }

    // Keys List
    const keysBox = $('keys-list');
    const keys = st.keys || [];
    if (latestRawKeyId && !keys.some((k) => k.id === latestRawKeyId)) {
      latestRawKey = '';
      latestRawKeyId = '';
      const alertBox = $('new-key-alert');
      if (alertBox) alertBox.classList.add('hidden');
      renderClientGuides();
    }
    if (!latestRawKey) {
      const firstActive = keys.find((k) => !k.disabled);
      if (firstActive) {
        api('/admin/api/keys/reveal', { method: 'POST', body: { id: firstActive.id } })
          .then((rev) => {
            if (rev && rev.key && !latestRawKey) {
              latestRawKey = rev.key;
              latestRawKeyId = rev.id || firstActive.id;
              renderClientGuides();
            }
          })
          .catch(() => {});
      }
    }
    if (!keys.length) {
      keysBox.innerHTML = `<div class="muted">暂无 API 令牌，请先新建一个令牌供客户端调用。</div>`;
    } else {
      keysBox.innerHTML = keys.map((k) => `
        <div class="key-row">
          <div>
            <div><strong>${esc(k.name)}</strong> <code>${esc(k.key)}</code> ${k.disabled ? '<span class="badge badge-err">已停用</span>' : '<span class="badge badge-ok">启用</span>'}</div>
            <div class="muted">累计调用 ${k.requests || 0} 次</div>
          </div>
          <div class="row-gap">
            <button class="btn btn-xs" data-reveal="${esc(k.id)}">复制密钥</button>
            <button class="btn btn-xs" data-toggle="${esc(k.id)}" data-dis="${!k.disabled}">${k.disabled ? '启用' : '停用'}</button>
            <button class="btn btn-danger btn-xs" data-delkey="${esc(k.id)}">删除</button>
          </div>
        </div>
      `).join('');
      keysBox.querySelectorAll('[data-reveal]').forEach((b) => {
        b.onclick = async () => {
          try {
            const rev = await api('/admin/api/keys/reveal', { method: 'POST', body: { id: b.dataset.reveal } });
            if (rev && rev.key) {
              latestRawKey = rev.key;
              latestRawKeyId = rev.id || b.dataset.reveal;
              renderClientGuides();
              copyText(rev.key, '已复制完整密钥并同步填入下方接入配置', b);
            }
          } catch (err) {
            toast(err.message);
          }
        };
      });
      keysBox.querySelectorAll('[data-toggle]').forEach((b) => {
        b.onclick = async () => {
          await api('/admin/api/keys', { method: 'POST', body: { id: b.dataset.toggle, disabled: b.dataset.dis === 'true' } });
          refreshAll();
        };
      });
      keysBox.querySelectorAll('[data-delkey]').forEach((b) => {
        b.onclick = async () => {
          if (!confirm('确认删除该令牌？')) return;
          const delId = b.dataset.delkey;
          await api('/admin/api/keys/delete', { method: 'POST', body: { id: delId } });
          if (delId === latestRawKeyId) {
            latestRawKey = '';
            latestRawKeyId = '';
            const alertBox = $('new-key-alert');
            if (alertBox) alertBox.classList.add('hidden');
            renderClientGuides();
          }
          refreshAll();
        };
      });
    }

    if (rt.headerTimeoutMs) {
      $('runtime-specs').innerHTML = `
        <div>阶段1缓冲窗口: <code>${rt.earlyKeepaliveMs / 1000}s</code></div>
        <div>阶段2心跳间隔: <code>${rt.keepaliveIntervalMs / 1000}s</code></div>
        <div>首包总超时上限: <code>${rt.headerTimeoutMs / 1000}s</code></div>
        <div>流式空闲超时: <code>${rt.streamIdleMs / 1000}s</code></div>
        <div>令牌桶速率/突发: <code>${rt.rateLimitRps}/s (burst ${rt.rateLimitBurst})</code></div>
        <div>客户端伪装版本: <code>${esc(rt.releaseVersion)}</code></div>
      `;
    }
  }

  function renderOnboarding(st) {
    const card = $('onboarding-card');
    if (!card) return;
    const signer = (st.runtime && st.runtime.signer) || {};
    const hasWasm = Boolean(signer.ok);
    const hasAcc = Boolean(st.account);
    const activeKeys = (st.keys || []).filter((k) => !k.disabled);
    const hasKey = activeKeys.length > 0;

    if (hasWasm && hasAcc && hasKey) {
      card.classList.add('hidden');
      return;
    }

    card.classList.remove('hidden');
    const doneCount = [hasWasm, hasAcc, hasKey].filter(Boolean).length;
    const prog = $('onboard-progress-badge');
    if (prog) prog.textContent = `${doneCount} / 3 已就绪`;

    const setStep = (stepId, badgeId, descId, ok, okLabel, errLabel, descHtml) => {
      const box = $(stepId);
      const b = $(badgeId);
      const d = $(descId);
      if (box) box.classList.toggle('is-ok', ok);
      if (b) {
        b.className = `badge ${ok ? 'badge-ok' : 'badge-err'}`;
        b.textContent = ok ? okLabel : errLabel;
      }
      if (d) d.innerHTML = descHtml;
    };

    setStep(
      'onboard-step-wasm',
      'onboard-wasm-badge',
      'onboard-wasm-desc',
      hasWasm,
      '已加载',
      '缺失',
      hasWasm
        ? `WASM AOT 实例池 x${signer.poolSize || 1} 运行中`
        : `未找到 <code>qoder_auth_wasm_bg.wasm</code>：${esc(signer.error || '请放入 data/ 目录或执行 ./start.sh')}`
    );
    setStep(
      'onboard-step-acc',
      'onboard-acc-badge',
      'onboard-acc-desc',
      hasAcc,
      '已授权',
      '未绑定',
      hasAcc
        ? `当前账号：<strong>${esc(st.account.email || st.account.uid)}</strong>`
        : '点击右上角「去授权千问账号」扫码，或在终端执行 <code>./fluxgate login</code>'
    );
    setStep(
      'onboard-step-key',
      'onboard-key-badge',
      'onboard-key-desc',
      hasKey,
      '已启用',
      '待创建',
      hasKey
        ? `已有 ${activeKeys.length} 个启用令牌（终端运行 <code>./fluxgate claude</code> 即可直连）`
        : '前往「单号设备与令牌」新建 API 令牌'
    );
  }

  function renderStats(s) {
    const cp = s.connPool || { reused: 0, fresh: 0, reuseRate: 0 };
    $('kpi-reuse').textContent = `${(cp.reuseRate * 100).toFixed(1)}%`;
    $('kpi-reuse-sub').textContent = `复用 ${cp.reused} / 新建连接 ${cp.fresh}`;

    $('kpi-latency').textContent = `${s.p50Ms || 0} / ${s.p95Ms || 0} / ${s.p99Ms || 0} ms`;
    $('kpi-requests-sub').textContent = `总请求 ${s.totalRequests || 0} · 成功率 ${((s.successRate ?? 1) * 100).toFixed(1)}%`;

    $('kpi-streams').textContent = `${s.activeStreams || 0} / ${s.heartbeatsSent || 0}`;

    const dns = s.dns || { hits: 0, misses: 0, deduped: 0, staleFallbacks: 0 };
    $('kpi-dns').textContent = `${dns.hits} 命中 / ${dns.misses} 解析`;
    $('kpi-sf-sub').textContent = `DNS合并 ${dns.deduped} · Singleflight合并 ${s.singleflightSaved || 0}`;

    // Merge Breakers & EWMA Latencies
    const bMap = new Map((s.breakers || []).map((b) => [b.model, b]));
    const lats = s.latencies || [];
    const models = new Set([...bMap.keys(), ...lats.map((l) => l.model)]);
    const latMap = new Map(lats.map((l) => [l.model, l]));

    if (models.size === 0) {
      $('breaker-list').innerHTML = `<div class="muted">尚无推理流量记录；发送一次请求后将实时显示 EWMA 平滑延迟与熔断器状态。</div>`;
    } else {
      const rows = [...models].map((m) => {
        const b = bMap.get(m) || { state: 'closed', waitSec: 0, trips: 0 };
        const l = latMap.get(m) || { ewmaTtftMs: 0, ewmaTpotMs: 0, samples: 0, errors: 0 };
        let badge = `<span class="badge badge-ok">CLOSED</span>`;
        if (b.state === 'open') badge = `<span class="badge badge-err">OPEN (${b.waitSec}s)</span>`;
        else if (b.state === 'half_open') badge = `<span class="badge badge-warn">HALF-OPEN</span>`;
        return `
          <tr>
            <td>${esc(m)}</td>
            <td>${badge}</td>
            <td>${l.ewmaTtftMs ? l.ewmaTtftMs + ' ms' : '—'}</td>
            <td>${l.ewmaTpotMs ? l.ewmaTpotMs + ' ms/tok' : '—'}</td>
            <td>${l.samples} / ${l.errors}</td>
          </tr>
        `;
      }).join('');
      $('breaker-list').innerHTML = `
        <table class="data-table">
          <thead><tr><th>模型 / 档位</th><th>三态熔断</th><th>EWMA TTFT</th><th>EWMA TPOT</th><th>成功 / 失败</th></tr></thead>
          <tbody>${rows}</tbody>
        </table>
      `;
    }

    const hourly = s.hourly || [];
    const maxN = Math.max(1, ...hourly.map((h) => h.n || 0));
    $('hourly-bars').innerHTML = hourly.map((h) => {
      const pct = Math.max(4, Math.round(((h.n || 0) / maxN) * 100));
      const dt = new Date(h.t).getHours() + ':00';
      return `<div class="bar-col" style="height:${pct}%" title="${dt} — 请求 ${h.n} 次, 错误 ${h.err} 次, 均耗 ${h.avgMs}ms"></div>`;
    }).join('');
  }

  function renderWaterfall(logs) {
    const chatLogs = logs.filter((l) => (
      l.type === 'chat' ||
      l.type === 'chat_error' ||
      l.type === 'responses' ||
      l.type === 'responses_error' ||
      l.type === 'anthropic' ||
      l.type === 'anthropic_error'
    ));
    const box = $('waterfall-list');
    if (!chatLogs.length) {
      box.innerHTML = `<div class="muted">暂无请求瀑布追踪记录。可前往「在线推理探针」一键发起测试。</div>`;
      return;
    }

    box.innerHTML = chatLogs.map((l) => {
      const p = l.phases || {};
      const totalUs = Math.max(1000, (l.ms || p.totalMs || 1) * 1000);
      const wasmUs = p.wasmUs || 0;
      const netUs = (p.dnsUs || 0) + (p.tcpUs || 0) + (p.tlsUs || 0);
      const ttftUs = Math.max(0, (p.ttftMs || 0) * 1000 - wasmUs - netUs);
      const genUs = Math.max(0, totalUs - wasmUs - netUs - ttftUs);

      const pct = (v) => Math.max(0.5, Math.min(100, (v / totalUs) * 100)).toFixed(1);
      const isErr = String(l.type).endsWith('_error') || (l.status && l.status >= 400);
      const stBadge = !isErr
        ? `<span class="badge badge-ok">200 OK</span>`
        : `<span class="badge badge-err">${l.status || 502} ERR</span>`;
      const protoBadge = renderProtocolBadge(getProtocolKind(l));
      const connBadge = p.connReused
        ? `<span class="badge badge-ok">复用长连接 ${esc(p.proto || '')}</span>`
        : `<span class="badge badge-neutral">新建连接 ${esc(p.proto || '')}</span>`;
      const hbBadge = p.heartbeats > 0
        ? `<span class="badge badge-warn">SSE心跳 ×${p.heartbeats}</span>`
        : '';
      const timeStr = new Date(l.ts).toLocaleTimeString();

      return `
        <div class="wf-item">
          <div class="wf-top">
            <div class="wf-meta">
              ${stBadge}
              <strong>${esc(l.model)}</strong>
              ${protoBadge}
              <span class="muted">${l.stream ? 'SSE 流式' : '聚合非流式'}</span>
              ${connBadge}
              ${hbBadge}
            </div>
            <div class="wf-meta">
              <span>总耗时 <strong>${l.ms} ms</strong></span>
              <span class="muted">${timeStr}</span>
            </div>
          </div>
          <div class="wf-bar">
            <div class="wf-seg c-wasm" style="width:${pct(wasmUs)}%" title="WASM 签名: ${fmtUs(wasmUs)}"></div>
            <div class="wf-seg c-net" style="width:${pct(netUs)}%" title="DNS+TCP+TLS: ${fmtUs(netUs)}"></div>
            <div class="wf-seg c-ttft" style="width:${pct(ttftUs)}%" title="TTFT 等待: ${p.ttftMs || 0}ms"></div>
            <div class="wf-seg c-gen" style="width:${pct(genUs)}%" title="流式吐字: ${Math.max(0, (l.ms || 0) - (p.ttftMs || 0))}ms"></div>
          </div>
          <div class="wf-detail">
            <span>WASM签名: ${fmtUs(wasmUs)}</span>
            <span>DNS: ${fmtUs(p.dnsUs)} ${p.dnsCached ? '(缓存命中)' : ''}</span>
            <span>TCP握手: ${fmtUs(p.tcpUs)}</span>
            <span>TLS握手: ${fmtUs(p.tlsUs)}</span>
            <span>首字节(TTFB): ${fmtUs(p.ttfbUs)}</span>
            <span>首Token(TTFT): ${p.ttftMs || 0}ms</span>
            <span>TPOT: ${p.tpotMs || 0}ms/chunk (${p.chunks || 0}帧)</span>
            ${l.error ? `<span style="color:#f87171">错误: ${esc(l.error)}</span>` : ''}
          </div>
        </div>
      `;
    }).join('');
  }

  // Event bindings
  document.querySelectorAll('.tab').forEach((btn) => {
    btn.onclick = () => {
      document.querySelectorAll('.tab').forEach((x) => x.classList.remove('active'));
      btn.classList.add('active');
      const target = btn.dataset.tab;
      ['telemetry', 'auth', 'probe'].forEach((t) => {
        $('tab-' + t).classList.toggle('hidden', t !== target);
      });
    };
  });

  const onboardOAuthBtn = $('btn-onboard-oauth');
  if (onboardOAuthBtn) {
    onboardOAuthBtn.onclick = () => {
      const authTab = document.querySelector('.tab[data-tab="auth"]');
      if (authTab) authTab.click();
      const startBtn = $('btn-oauth-start');
      if (startBtn) startBtn.click();
    };
  }

  $('login-form').onsubmit = async (e) => {
    e.preventDefault();
    $('login-error').classList.add('hidden');
    try {
      const r = await api('/admin/api/login', {
        method: 'POST',
        body: { password: $('login-password').value }
      });
      token = r.token;
      localStorage.setItem(TOKEN_KEY, token);
      $('login-password').value = '';
      showApp();
    } catch (err) {
      $('login-error').textContent = err.message;
      $('login-error').classList.remove('hidden');
    }
  };

  $('btn-logout').onclick = async () => {
    try { await api('/admin/api/logout', { method: 'POST', body: {} }); } catch {}
    clearInterval(pollTimer);
    token = '';
    latestRawKey = '';
    latestRawKeyId = '';
    localStorage.removeItem(TOKEN_KEY);
    if ($('new-key-alert')) $('new-key-alert').classList.add('hidden');
    if ($('oauth-box')) $('oauth-box').classList.add('hidden');
    showLogin();
  };

  $('btn-refresh-all').onclick = () => { refreshAll(); toast('已刷新最新遥测状态'); };

  $('btn-oauth-start').onclick = async () => {
    try {
      const r = await api('/admin/api/login/start', { method: 'POST', body: {} });
      $('oauth-link').href = r.url;
      const oauthBox = $('oauth-box');
      const statusEl = oauthBox.querySelector('.oauth-status');
      if (statusEl) {
        statusEl.style.color = '';
        statusEl.textContent = '等待浏览器完成授权确认（自动轮询中）…';
      }
      oauthBox.classList.remove('hidden');
      $('btn-copy-oauth').onclick = () => {
        copyText(r.url, '授权链接已复制');
      };
      clearInterval(pollTimer);
      let pollFailures = 0;
      pollTimer = setInterval(async () => {
        try {
          const p = await api(`/admin/api/login/poll?flowId=${encodeURIComponent(r.flowId)}`);
          pollFailures = 0;
          if (statusEl) {
            statusEl.style.color = '';
            statusEl.textContent = '等待浏览器完成授权确认（自动轮询中）…';
          }
          if (p.status === 'ok') {
            clearInterval(pollTimer);
            oauthBox.classList.add('hidden');
            toast('千问办公账号授权成功！');
            refreshAll();
          }
        } catch (err) {
          pollFailures++;
          const expired = err && /过期|不存在/.test(err.message || '');
          if (expired || pollFailures >= 3) {
            clearInterval(pollTimer);
            if (statusEl) {
              statusEl.style.color = '#f87171';
              statusEl.textContent = `授权轮询已停止：${err.message || '网络异常'}，请重新点击「扫码授权登录」。`;
            }
          } else if (statusEl) {
            statusEl.style.color = '#fbbf24';
            statusEl.textContent = `轮询遇到临时网络波动 (${pollFailures}/3)，正在自动重试…`;
          }
        }
      }, 2000);
    } catch (err) {
      toast(err.message);
    }
  };

  $('btn-acc-refresh').onclick = async () => {
    try {
      await api('/admin/api/account/refresh', { method: 'POST', body: {} });
      toast('账号额度与令牌状态已同步');
      refreshAll();
    } catch (err) {
      toast(err.message);
    }
  };

  $('import-form').onsubmit = async (e) => {
    e.preventDefault();
    try {
      await api('/admin/api/account/import', {
        method: 'POST',
        body: {
          access: $('imp-access').value,
          refresh: $('imp-refresh').value,
          email: $('imp-email').value
        }
      });
      $('imp-access').value = '';
      $('imp-refresh').value = '';
      toast('账号凭证导入成功');
      refreshAll();
    } catch (err) {
      toast(err.message);
    }
  };

  $('key-form').onsubmit = async (e) => {
    e.preventDefault();
    try {
      const r = await api('/admin/api/keys', {
        method: 'POST',
        body: { name: $('key-name').value }
      });
      $('key-name').value = '';
      latestRawKey = r.key || '';
      latestRawKeyId = (r.item && r.item.id) || '';
      renderClientGuides();
      const box = $('new-key-alert');
      box.innerHTML = `新令牌已生成（仅完整显示一次，点击复制；下方客户端接入速查已同步填入）：<br/><strong style="cursor:pointer" id="copy-full-key">${esc(r.key)}</strong>`;
      box.classList.remove('hidden');
      $('copy-full-key').onclick = () => {
        copyText(r.key, '完整 API Key 已复制到剪贴板');
      };
      refreshAll();
    } catch (err) {
      toast(err.message);
    }
  };

  $('btn-copy-baseurl').onclick = (e) => {
    copyText($('base-url-code').textContent, 'Base URL 已复制', e.currentTarget);
  };

  // Cross-ecosystem Pro/Fast model routing form
  const routingForm = $('routing-form');
  if (routingForm) {
    routingForm.onsubmit = async (e) => {
      e.preventDefault();
      const btn = $('btn-save-routing');
      try {
        const customAliases = parseAliasesText($('route-aliases') ? $('route-aliases').value : '');
        const payload = {
          defaultProModel: $('route-pro-model').value,
          defaultFastModel: $('route-fast-model').value,
          fastModelDisableThinking: $('route-fast-nothink').checked,
          customAliases
        };
        if (btn) {
          btn.disabled = true;
          btn.textContent = '保存中…';
        }
        const res = await api('/admin/api/routing', {
          method: 'POST',
          body: payload
        });
        const saved = (res && res.routing) ? res.routing : payload;
        currentRouting = {
          defaultProModel: saved.defaultProModel || payload.defaultProModel,
          defaultFastModel: saved.defaultFastModel || payload.defaultFastModel,
          fastModelDisableThinking: saved.fastModelDisableThinking ?? payload.fastModelDisableThinking,
          customAliases: saved.customAliases || payload.customAliases
        };
        if ($('route-aliases')) {
          $('route-aliases').value = formatAliasesText(currentRouting.customAliases);
        }
        updateRoutingSummaryBadge();
        renderClientGuides();
        toast('跨生态模型路由策略已保存并即时生效');
      } catch (err) {
        toast(err.message);
      } finally {
        if (btn) {
          btn.disabled = false;
          btn.textContent = '保存路由策略';
        }
      }
    };
  }

  // Client guide sub-tabs & one-click copy buttons
  document.querySelectorAll('[data-guide-tab]').forEach((tabBtn) => {
    tabBtn.onclick = () => {
      activeGuideTab = tabBtn.dataset.guideTab;
      document.querySelectorAll('[data-guide-tab]').forEach((b) => {
        const isActive = b === tabBtn;
        b.classList.toggle('active', isActive);
        b.setAttribute('aria-selected', isActive ? 'true' : 'false');
      });
      ['claude', 'pi', 'codex', 'sdk'].forEach((k) => {
        const pane = $('guide-pane-' + k);
        if (pane) pane.classList.toggle('hidden', k !== activeGuideTab);
      });
    };
  });

  const btnCopyGuide = $('btn-copy-guide');
  if (btnCopyGuide) {
    btnCopyGuide.onclick = () => {
      const codeEl = $('code-guide-' + activeGuideTab);
      const labelMap = {
        claude: 'Claude Code 终端启动命令已复制',
        pi: 'Pi CLI (models.json) 配置已复制',
        codex: 'Codex CLI (config.toml) 配置已复制',
        sdk: 'SDK 接入示例已复制'
      };
      if (codeEl) {
        copyText(codeEl.textContent, labelMap[activeGuideTab] || '配置已复制', btnCopyGuide);
      }
    };
  }

  document.querySelectorAll('[data-copy-target]').forEach((copyBtn) => {
    copyBtn.onclick = () => {
      const targetEl = $(copyBtn.dataset.copyTarget);
      if (targetEl) {
        copyText(targetEl.textContent, '配置片段已复制到剪贴板', copyBtn);
      }
    };
  });

  $('pw-form').onsubmit = async (e) => {
    e.preventDefault();
    try {
      const r = await api('/admin/api/password', {
        method: 'POST',
        body: { current: $('pw-cur').value, next: $('pw-next').value }
      });
      token = r.token;
      localStorage.setItem(TOKEN_KEY, token);
      $('pw-cur').value = '';
      $('pw-next').value = '';
      toast('控制台密码已更新');
    } catch (err) {
      toast(err.message);
    }
  };

  $('probe-form').onsubmit = async (e) => {
    e.preventDefault();
    const btn = $('btn-probe-run');
    const out = $('probe-output');
    const selectedProto = $('probe-protocol') ? $('probe-protocol').value : 'chat';
    const endpointMap = {
      chat: '/v1/chat/completions',
      responses: '/v1/responses',
      anthropic: '/v1/messages'
    };
    const endpointLabel = endpointMap[selectedProto] || '/v1/chat/completions';
    btn.disabled = true;
    btn.textContent = '推理中…';
    out.classList.remove('hidden');
    out.innerHTML = `<div class="muted">正在通过 <code>${endpointLabel}</code> 执行原生 WASM 签名并等待模型思考返回…</div>`;
    try {
      const r = await api('/admin/api/test', {
        method: 'POST',
        body: {
          model: $('probe-model').value,
          protocol: selectedProto,
          reasoning_effort: $('probe-effort').value,
          prompt: $('probe-prompt').value
        }
      });
      const p = r.phases || {};
      const usedKind = getProtocolKind(r.protocol || selectedProto);
      const protoBadge = renderProtocolBadge(usedKind);
      if (!r.ok) {
        out.innerHTML = `<div class="alert-error">探针请求失败 [${usedKind.toUpperCase()}] (${r.ms}ms): ${esc(r.error)}</div>`;
      } else {
        out.innerHTML = `
          <div class="wf-detail">
            <span class="badge badge-ok">200 OK · ${r.ms}ms</span>
            ${protoBadge}
            <span>WASM签名: ${fmtUs(p.wasmUs)}</span>
            <span>连接复用: ${p.connReused ? '是' : '新建'} (${esc(p.proto || '')})</span>
            <span>TTFT: ${p.ttftMs || 0}ms</span>
            <span>TPOT: ${p.tpotMs || 0}ms/chunk</span>
          </div>
          ${r.reasoning ? `<div class="muted" style="margin-top:10px">思考过程 (Reasoning):</div><div class="probe-pre" style="color:#a1a1aa">${esc(r.reasoning)}</div>` : ''}
          <div class="muted" style="margin-top:10px">模型回答:</div>
          <div class="probe-pre">${esc(r.text)}</div>
        `;
      }
      refreshAll();
    } catch (err) {
      out.innerHTML = `<div class="alert-error">${esc(err.message)}</div>`;
    } finally {
      btn.disabled = false;
      btn.textContent = '发送实测请求';
    }
  };

  // Pre-render dynamic client configuration snippets immediately
  updateRoutingSummaryBadge();
  renderClientGuides();

  // Boot check (supports one-time local ?boot=... auto-login URL)
  (async () => {
    const params = new URLSearchParams(location.search);
    const bootTok = params.get('boot');
    if (bootTok) {
      history.replaceState(null, '', location.pathname);
      try {
        const b = await api('/admin/api/boot', { method: 'POST', body: { boot: bootTok } });
        if (b.ok && b.token) {
          token = b.token;
          localStorage.setItem(TOKEN_KEY, token);
          showApp();
          return;
        }
      } catch (err) {
        toast(err.message || '一次性链接无效或已过期');
      }
    }
    if (!token) return showLogin();
    try {
      const s = await api('/admin/api/session');
      if (s.ok) showApp();
      else showLogin();
    } catch {
      showLogin();
    }
  })();
})();
