/* 小浣熊网关控制台前端
 *
 * 纯原生 JS（无框架、无构建）：面板要跟二进制一起走，多一个构建步骤就多一个
 * 交付环节出错的机会。所有网络请求都经 api()，401 统一回登录框。
 *
 * 状态都放在 state 里，渲染函数只读 state → DOM，不做双向绑定。数据量小
 * （几十个账号、几百条日志），整表重绘比 diff 更简单也更不容易出 bug。
 */
(function () {
  "use strict";

  // 支持 ?key=xxx 直接带密钥打开（省去每次输入；也方便把「去看配置」这类
  // 链接发给同事——链路仍走 HTTPS，密钥不出现在日志里）。
  const urlKey = new URLSearchParams(location.search).get("key") || "";
  if (urlKey) {
    try { localStorage.setItem("xhx_key", urlKey); } catch (e) { /* 隐私模式忽略 */ }
  }
  const state = {
    key: urlKey || localStorage.getItem("xhx_key") || "",
    tab: "accounts",
    overview: null,
    models: null,
    requests: null,
    usage: null,
    logs: [],
    config: null,
    autoRefresh: null,
    sms: { verificationID: "" },
    modelsFilter: { q: "", freeOnly: false },
    configView: "form",
    device: { id: null, timer: null },
    // 账号表的筛选/排序/分页。全是内存态：数据源仍是 overview 快照，
    // 切筛选不发请求，也不改 10 秒轮询节奏。
    // 默认按「最近调用」排序：最近用过的排前面，没调过的沉底。
    // 「异常优先」仍保留为可选项（accRank 只给那个选项用）。
    // group: "all" / "none"（未分组）/ 具体组名。分组是纯展示筛选，
    // 不影响选号；整组开关走 /panel/api/accounts/groups/toggle。
    accView: { q: "", status: "all", group: "all", sort: "last_used", size: 50, page: 1 },
    // 批量操作选中集合（uid）。只存 uid，跨页/跨筛选保留——「先筛出异常号、
    // 再逐个勾选」是这个页面最常见的用法，翻页就清空会让人白勾一遍。
    accSel: new Set(),
  };

  // 账号表的 keyed 行缓存：uid → { el, sig }。轮询时按签名做增量更新，
  // 避免整表 innerHTML 重建（会丢滚动位置、hover tooltip、选中文本）。
  const accRows = new Map();

  // $ 是 querySelector 的薄封装（选择器必须带 # / . / [）。
  // 裸 id 会被当成标签名、静默返回 null——这类手误只会表现成「页面某块空白」，
  // 排查成本很高（踩过：$("models-count") 让模型页整页空白）。所以找不到时
  // 顺手检查同名的 id 是否存在，存在就明确告警。
  const $ = (sel, root) => {
    const el = (root || document).querySelector(sel);
    if (el === null && /^[A-Za-z][\w-]*$/.test(sel) && document.getElementById(sel)) {
      console.warn(`[panel] 选择器 "${sel}" 少了 "#"，实际元素是 #${sel}`);
    }
    return el;
  };
  const $$ = (sel, root) => Array.from((root || document).querySelectorAll(sel));

  // ---------------------------------------------------------------------
  // 主题：跟随系统 → 浅色 → 深色（点一次循环一档）

  const THEME_KEY = "xhx_theme";
  const THEME_ORDER = ["auto", "light", "dark"];
  const THEME_LABEL = { auto: "跟随系统", light: "浅色", dark: "深色" };

  function themePref() {
    const saved = localStorage.getItem(THEME_KEY);
    return THEME_ORDER.indexOf(saved) >= 0 ? saved : "auto";
  }

  function effTheme() {
    const t = themePref();
    if (t !== "auto") return t;
    return matchMedia("(prefers-color-scheme: light)").matches ? "light" : "dark";
  }

  // 只切 <html data-theme>，颜色全交给 CSS 令牌。
  // 图标同步换：浅色显示太阳（代表当前外观），深色显示月亮。
  function applyTheme() {
    const eff = effTheme();
    document.documentElement.dataset.theme = eff;
    const ico = $("#icoTheme");
    if (ico) {
      ico.innerHTML = eff === "light"
        ? '<circle cx="8" cy="8" r="3"/><path d="M8 1.2v1.9M8 12.9v1.9M1.2 8h1.9M12.9 8h1.9M3.2 3.2l1.4 1.4M11.4 11.4l1.4 1.4M12.8 3.2l-1.4 1.4M4.6 11.4l-1.4 1.4"/>'
        : '<path d="M13.2 9.6A5.6 5.6 0 0 1 6.4 2.8a5.6 5.6 0 1 0 6.8 6.8z"/>';
    }
    const btn = $("#btnTheme");
    if (btn) btn.title = "主题：" + THEME_LABEL[themePref()] + "（点击切换）";
  }

  // ---------------------------------------------------------------------
  // 手机端抽屉（桌面端由 CSS 保证 .nav 常驻、.nav-btn 不显示）

  function setNav(open) {
    const drawer = $("#navDrawer");
    if (!drawer) return;
    drawer.classList.toggle("open", open);
    const veil = $("#navVeil");
    if (veil) veil.classList.toggle("on", open);
    const btn = $("#navBtn");
    if (btn) btn.setAttribute("aria-expanded", open ? "true" : "false");
  }

  // 立刻应用一次：脚本在 </body> 前执行，此时 DOM 已就绪，
  // 不会出现「先白一下再变深色」的闪烁。
  applyTheme();

  // ---------------------------------------------------------------------
  // 基础工具

  function fmtNum(n) {
    if (n === null || n === undefined || Number.isNaN(n)) return "-";
    if (typeof n !== "number") return String(n);
    return n.toLocaleString("zh-CN");
  }

  function fmtDur(ms) {
    if (!ms || ms < 0) return "-";
    if (ms < 1000) return ms + "ms";
    if (ms < 60000) return (ms / 1000).toFixed(1) + "s";
    return Math.floor(ms / 60000) + "m" + Math.round((ms % 60000) / 1000) + "s";
  }

  function fmtTime(v) {
    if (!v) return "-";
    const d = typeof v === "string" ? new Date(v) : new Date(v * 1000);
    if (Number.isNaN(d.getTime())) return "-";
    const p = (x) => String(x).padStart(2, "0");
    const now = new Date();
    const sameDay = d.toDateString() === now.toDateString();
    const time = p(d.getHours()) + ":" + p(d.getMinutes()) + ":" + p(d.getSeconds());
    return sameDay ? time : p(d.getMonth() + 1) + "-" + p(d.getDate()) + " " + time;
  }

  function fmtAgo(ts) {
    if (!ts) return "-";
    const sec = Math.round(Date.now() / 1000 - ts);
    if (sec < 60) return sec + " 秒前";
    if (sec < 3600) return Math.round(sec / 60) + " 分钟前";
    if (sec < 86400) return Math.round(sec / 3600) + " 小时前";
    return Math.round(sec / 86400) + " 天前";
  }

  // fmtDue 把「距到期还有多少秒」渲染成粗粒度文案。
  // 天数一律向下取整：还剩 38 小时说「1 天后」，宁可报得保守，也不能让
  // 人以为还有两天结果第二天就被扣掉了。
  function fmtDue(sec) {
    if (!(sec > 0)) return "";
    const h = sec / 3600;
    if (h < 1) return Math.max(1, Math.round(sec / 60)) + " 分钟后";
    if (h < 24) return Math.floor(h) + " 小时后";
    return Math.floor(h / 24) + " 天后";
  }

  // creditExpireLine 是积分列第三行：最近一批每日积分到期的时间与额度。
  // 只提每日批次（`expire_points` 由上游账单按批次汇总），拿可用总额去算会报出
  // 「九千分三天后全没」这种假数——奖励与充值积分不会过期。
  function creditExpireLine(a) {
    const now = Math.floor(Date.now() / 1000);
    if (!a.credit_expire || a.credit_expire <= now) return "";
    return `<div class="uid" title="每日积分有效期 7 天；上游按先到期先扣（FEFO），实际消耗会先吃掉最早到期的那批">` +
      `${fmtNum(a.credit_expire_points)} 分 ${fmtDue(a.credit_expire - now)}到期</div>`;
  }

  function esc(s) {
    return String(s === null || s === undefined ? "" : s)
      .replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;").replace(/'/g, "&#39;");
  }

  function toast(msg, kind) {
    // 极简 toast：顶部中间浮一条，2.6 秒后消失。
    // 样式全在 style.css（#toast.ok/.warn/.bad）：以前写内联，深色主题下是白字压色块。
    let el = $("#toast");
    if (!el) {
      el = document.createElement("div");
      el.id = "toast";
      document.body.appendChild(el);
    }
    el.className = kind === "bad" ? "bad" : kind === "warn" ? "warn" : "ok";
    el.textContent = msg;
    el.style.opacity = "1";
    clearTimeout(el._t);
    el._t = setTimeout(() => { el.style.opacity = "0"; }, 2600);
  }

  // ---------------------------------------------------------------------
  // API

  // GET 的两条防护，都是为「10 秒轮询 + 公网抖动」这个组合：
  //   1) 超时。裸 fetch 在链路半死时会挂几分钟，既不报错也不返回，界面永远停在
  //      旧值上，也没有任何提示。超时必须按方法分档：POST 里有批量签到/保活，
  //      实测要一两分钟，给 8 秒会把「还在正常跑」误报成超时（服务端还在真扣积分）。
  //   2) 同路径防重入。上一轮没回来就跳过本轮（**不排队**）：排队只会让数据更旧，
  //      而乱序返回会让旧响应盖掉新响应。
  // 两条都只对 GET 生效：POST 是用户动作，跳过等于「点了没反应」。
  const GET_TIMEOUT_MS = 8000;
  const POST_TIMEOUT_MS = 300000;
  const apiInflight = new Set();

  async function api(path, opts) {
    opts = opts || {};
    const method = String(opts.method || "GET").toUpperCase();
    const isGet = method === "GET";
    if (isGet && apiInflight.has(path)) return null; // 上一轮还没回来：本轮直接跳过
    if (isGet) apiInflight.add(path);

    const headers = Object.assign({}, opts.headers || {});
    if (state.key) headers["Authorization"] = "Bearer " + state.key;
    if (opts.body && typeof opts.body !== "string") {
      headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(opts.body);
    }

    const timeout = isGet ? GET_TIMEOUT_MS : POST_TIMEOUT_MS;
    const ctl = new AbortController();
    const timer = setTimeout(() => ctl.abort(), timeout);
    let res;
    try {
      res = await fetch(path, Object.assign({}, opts, { headers, signal: ctl.signal }));
    } catch (e) {
      if (e && e.name === "AbortError") {
        throw new Error("请求超时（" + Math.round(timeout / 1000) + " 秒）：" + path);
      }
      throw e;
    } finally {
      clearTimeout(timer);
      if (isGet) apiInflight.delete(path);
    }

    if (res.status === 401) {
      showLogin("密钥无效，请重新输入");
      throw new Error("unauthorized");
    }
    const text = await res.text();
    let data = null;
    try { data = text ? JSON.parse(text) : null; } catch (e) { data = { raw: text }; }
    if (!res.ok) {
      const msg = (data && (data.error || (data.error && data.error.message))) || res.statusText;
      throw new Error(typeof msg === "string" ? msg : JSON.stringify(msg));
    }
    return data;
  }

  // ---------------------------------------------------------------------
  // 登录

  function showLogin(msg) {
    $("#app").hidden = true;
    $("#modal-login").hidden = false;
    $("#login-msg").textContent = msg || "";
    setTimeout(() => $("#login-key").focus(), 30);
  }

  function showApp() {
    $("#modal-login").hidden = true;
    $("#app").hidden = false;
  }

  async function tryEnter(key) {
    state.key = key || "";
    localStorage.setItem("xhx_key", state.key);
    try {
      await api("/panel/api/overview");
      showApp();
      await refreshAll();
      const initial = location.hash.slice(1);
      if (initial) await activateTab(initial, false);
      // ?import=sms / ?import=device 直接打开「添加账号」的对应页
      // （分享「去加个号」的链接用；也让无头截图能验证弹层里的内容）。
      const params = new URLSearchParams(location.search);
      const wantImport = params.get("import");
      if (wantImport) {
        // 顺手支持 ?phone=：把手机号填好，用户只需要过一次人机验证
        // （人机验证必须真人点，代码里没法代劳）。
        const phone = params.get("phone");
        if (phone) $("#sms-phone").value = phone;
        const inviter = params.get("inviter");
        if (inviter) $("#sms-inviter").value = inviter;
        openModal("modal-import");
        switchImportMode(wantImport);
      }
      return true;
    } catch (e) {
      if (e.message !== "unauthorized") showLogin(e.message);
      return false;
    }
  }

  // ---------------------------------------------------------------------
  // 数据加载

  // 每个 loadXxx 都先判 null：api() 在「同路径上一轮还没回来」时会直接返回 null
  // 表示本轮跳过。不判的话要么把 null 赋进 state（后续 render 崩），要么白刷一遍。
  async function loadOverview() {
    const data = await api("/panel/api/overview");
    if (!data) return;
    state.overview = data;
    renderCards();
    renderAccounts();
    renderScheduler();
    $("#ver").textContent = data.version || "dev";
  }

  async function loadModels() {
    const data = await api("/panel/api/models");
    if (!data) return;
    state.models = data;
    renderModels();
  }

  async function loadRequests() {
    const data = await api("/panel/api/requests?limit=100");
    if (!data) return;
    state.requests = data;
    renderRequests();
  }

  async function loadUsage() {
    const data = await api("/panel/api/usage");
    if (!data) return;
    state.usage = data;
    // 每日积分单独一个端点：它是按（日期 × 账号）展开的明细，塞进 /usage
    // 会让那个接口在账号多、天数长时变得很大，而用量页之外没人需要它。
    try {
      state.daily = await api("/panel/api/accounts/daily?days=14");
    } catch (e) {
      state.daily = null;
    }
    renderUsage();
  }

  async function loadLogs() {
    const date = ($("#logs-date") || {}).value || "";
    const q = date ? `&date=${encodeURIComponent(date)}` : "";
    const data = await api(`/panel/api/logs?limit=300${q}`);
    if (!data) return;
    state.logs = data.lines || [];
    const hint = $("#logs-source");
    if (hint) {
      if (data.source === "file") {
        hint.textContent = data.error ? `历史 · ${data.error}` : `历史 · ${data.date}（落盘文件）`;
      } else {
        hint.textContent = "实时 · 内存";
      }
    }
    renderLogs();
  }

  async function loadConfig() {
    const data = await api("/panel/api/config");
    if (!data) return;
    state.config = data;
    $("#config-path").textContent = data.path || "";
    $("#config-editor").value = JSON.stringify(data.config, null, 2);
    renderConfigForm();
  }

  async function refreshAll() {
    try {
      await loadOverview();
      if (state.tab === "models") await loadModels();
      if (state.tab === "requests") await loadRequests();
      if (state.tab === "usage") await loadUsage();
      if (state.tab === "logs") await loadLogs();
      if (state.tab === "config" && !state.config) await loadConfig();
    } catch (e) {
      if (e.message !== "unauthorized") toast(e.message, "bad");
    }
  }

  // ---------------------------------------------------------------------
  // 渲染：账号

  function accountState(a) {
    const now = Date.now() / 1000;
    // 「在途 / 成功率 / 平均延迟」三列已从表里删掉，信息不能跟着丢：
    // 统一拼进状态标签的 tip，四个分支都带，鼠标停在状态上就能看到。
    const tip = (a.cooldown_note ? a.cooldown_note + " · " : "")
      + "在途 " + (a.in_flight || 0)
      + " · 成功率 " + (a.total ? Math.round(((a.success || 0) / a.total) * 100) + "%" : "-")
      + " · 平均延迟 " + fmtDur(a.avg_latency_ms);
    if (a.disabled) return { text: "已禁用", cls: "bad", tip };
    if (a.paused) return { text: "已暂停", cls: "warn", tip };
    if (a.breaker_until > now) return { text: "熔断中", cls: "bad", tip };
    // 封号要按小时算，和十几秒的限流冷却不是一回事：用 bad 让它在一屏里
    // 能被一眼看到，否则「冷却 · 封号」混在一堆 warn 里跟限流没区别。
    if (a.cooldown_until > now && a.cooldown_kind === "account_locked") {
      // 不套「冷却 · X」的前缀：封禁是账号级故障，和秒级限流不是同类，
      // 文案上要一眼分开（「上游封禁」vs「冷却 · 限流」）。
      return { text: "上游封禁", cls: "bad", tip };
    }
    if (a.cooldown_until > now) return { text: "冷却 · " + coolKind(a.cooldown_kind), cls: "warn", tip };
    if (a.in_flight > 0) return { text: "使用中", cls: "blue", tip };
    return { text: "空闲", cls: "ok", tip };
  }

  function coolKind(kind) {
    return { plan_limit: "额度", soft_rate: "限流", session_dead: "登录态", gateway: "网关", busy: "排队", not_found: "404" }[kind] || "冷却";
  }

  // last_error 只有在仍是「当前故障」时才进状态列：熔断期间一直显示；
  // 其它错误（典型是空闲账号最后一次 499 客户端中止）只显示 10 分钟。
  function showLastError(a, nowSec) {
    if (!a.last_error) return false;
    const now = nowSec === undefined ? Date.now() / 1000 : nowSec;
    return a.breaker_until > now
      || (a.last_error_at > 0 && now - a.last_error_at < LAST_ERROR_TTL_SEC);
  }

  // 状态归类：筛选、异常条、排序分组三处必须用同一个口径，
  // 否则会出现「条上数了 3 个冷却、点进去只有 2 行」这种自相矛盾。
  // 优先级与 accountState() 一致：禁用 > 暂停 > 熔断/冷却 > 可用。
  function accStatus(a) {
    const now = Date.now() / 1000;
    if (a.disabled) return "off";
    if (a.paused) return "paused";
    if (a.breaker_until > now || a.cooldown_until > now) return "cool";
    return "ok";
  }

  function accMatch(a, v) {
    if (v.group && v.group !== "all") {
      const g = groupOf(a);
      if (v.group === "none") {
        if (g) return false;
      } else if (g !== v.group) {
        return false;
      }
    }
    if (v.status !== "all") {
      if (v.status === "issue") {
        if (accStatus(a) === "ok") return false;
      } else if (accStatus(a) !== v.status) {
        return false;
      }
    }
    if (!v.q) return true;
    const q = v.q.toLowerCase();
    return String(a.nickname || "").toLowerCase().includes(q) ||
      String(a.uid || "").toLowerCase().includes(q);
  }

  // 排序分组：异常优先。0 禁用 / 1 冷却 / 2 暂停 / 3 正常，组内按导入顺序（列表原序）。
  function accRank(a) {
    // 只有「冷却 / 熔断」置顶（这是需要人去处理的状态）。
    //
    // 「已禁用 / 已暂停」刻意**不参与排序**：它们是用户点开关产生的状态，
    // 一旦参与排序，点开关的瞬间那一行就会换位置——先是被排到最前（看着像
    // 关错了号），改成沉底后仍然会跳（2026-12-13 两次反馈）。同 rank 时
    // Array.sort 稳定，保持服务端下发的顺序，行就原地不动。
    return accStatus(a) === "cool" ? 0 : 1;
  }

  function accSortList(list, sort) {
    const arr = list.slice();
    // custom = 用户自己排的顺序，服务端已按它下发，前端原样保留（别再做任何排序，
    // 否则「我刚上移的号又跳回去」）。
    if (sort === "custom") return arr;
    if (sort === "default" || !sort) {
      // 稳定排序靠「只比 rank」+ slice 保持原序（现代 V8 的 sort 本身稳定，
      // 但显式依赖它比依赖实现细节更安全）。
      return arr.sort((a, b) => accRank(a) - accRank(b));
    }
    const byNum = (f) => (a, b) => (f(b) || 0) - (f(a) || 0);
    if (sort === "credits_desc") return arr.sort(byNum((x) => x.credits));
    if (sort === "credits_asc") return arr.sort((a, b) => (a.credits || 0) - (b.credits || 0));
    if (sort === "fails_desc") return arr.sort(byNum((x) => (x.total || 0) - (x.success || 0)));
    if (sort === "success_desc") return arr.sort(byNum((x) => x.success));
    if (sort === "last_used") return arr.sort(byNum((x) => x.last_used));
    if (sort === "name") {
      return arr.sort((a, b) => String(a.nickname || a.uid).localeCompare(String(b.nickname || b.uid), "zh-CN"));
    }
    if (sort === "today_desc") return arr.sort(byNum((x) => x.today_requests));
    if (sort === "net_desc") return arr.sort(byNum((x) => x.today_net));
    return arr;
  }

  function renderCards() {
    const o = state.overview;
    if (!o) return;
    const c = o.counts || {};
    // 侧栏状态灯：有账号且有可用号 = 运行中；有号但全冷却 = 降级；没号 = 待配置。
    const pulse = $("#navPulse");
    const navState = $("#navState");
    if (pulse && navState) {
      if (!c.total) {
        pulse.className = "pulse warn";
        navState.textContent = "待配置";
      } else if (!c.healthy) {
        pulse.className = "pulse bad";
        navState.textContent = "全部冷却";
      } else {
        pulse.className = "pulse";
        navState.textContent = "运行中";
      }
    }
    const r = o.requests || {};
    const todayReq = o.today_requests || 0;
    const todayFail = o.today_failures || 0;
    const todayTokens = o.today_tokens || 0;
    const todayUnique = o.today_unique || 0;
    const todaySuccess = Math.max(todayReq - todayFail, 0);
    // 卡片一律按「东八区自然日」口径：进程累计数（reqlog）从启动算起，跨天就对不上
    // 账号表的「今日调用」，所以这里改用 usage 的按天表（overview 下发的 today_*）。
    const successRate = todayReq ? ((todaySuccess / todayReq) * 100).toFixed(1) + "%" : "-";
    // 今日请求含客户端失败后的原样重发；去重数小于总数时把两者都露出来。
    const reqFoot = todayUnique > 0 && todayUnique < todayReq
      ? `去重 ${fmtNum(todayUnique)} · 失败 ${fmtNum(todayFail)}`
      : `失败 ${fmtNum(todayFail)}`;
    const ps = o.credit_summary || {};
    const spent = ps.spent || 0;
    const sampledAccounts = ps.real_accounts || 0;
    const totalAccounts = ps.total_accounts || 0;
    const creditFoot = !totalAccounts
      ? "今日消耗"
      : ps.real
        ? `真实消耗 · ${sampledAccounts}/${totalAccounts} 号有采样`
        : "估算 · 尚无余额采样";
    const creditTip = ps.real
      ? `今日真实消耗 ${fmtInt(spent)}：优先取上游今日消费流水（每 6 小时刷新），流水缺失时用余额差反推；${sampledAccounts}/${totalAccounts} 个账号有真实采样，未采样账号不计入。上游流水是账号级合计，含该号在 Magpie/官方客户端等其它入口的消耗，不能除以本网关的请求数当作单次价格。`
      : `今日估算消耗 ${fmtInt(spent)}：token × 假设单价（0.25 分/千），尚未取得余额采样，仅供参考。`;
    const cards = [
      { label: "账号总数", value: c.total || 0, foot: `可用 ${c.healthy || 0} · 冷却 ${c.cooling || 0} · 禁用 ${c.disabled || 0}` },
      { label: "在途请求", value: c.in_flight || 0, foot: `RPM ${r.rpm ? r.rpm.toFixed(1) : "-"}`, cls: "accent",
        title: "实时值：当前正在处理中的请求数（不是今日累计）" },
      { label: "今日请求", value: fmtNum(todayReq), foot: reqFoot,
        title: "今日 0 点（东八区）起累计；含客户端失败后按重试策略原样重发的请求" },
      { label: "今日成功率", value: successRate, foot: `成功 ${fmtNum(todaySuccess)} · 失败 ${fmtNum(todayFail)}`, cls: "ok" },
      // 今日 Token 只统计上游给了 usage 的请求——未记账的请求不计入，脚注写明口径。
      { label: "今日 Token", value: fmtNum(todayTokens), foot: "今日累计 · 输入 + 输出（仅上游记账的请求）" },
      { label: "今日消耗积分", value: fmtInt(spent), foot: creditFoot, title: creditTip },
    ];
    $("#cards").innerHTML = cards.map((card) => `
      <div class="card ${card.cls || ""}"${card.title ? ` title="${esc(card.title)}"` : ""}>
        <div class="label">${esc(card.label)}</div>
        <div class="value">${esc(card.value)}</div>
        <div class="foot">${esc(card.foot || "")}</div>
      </div>`).join("");
    // 顶栏副标题跟着账号概览走：一眼看到「几个能用、几个在途」。
    const meta = $("#subMeta");
    if (meta) {
      meta.textContent = c.total
        ? `可用 ${c.healthy || 0}/${c.total} · 在途 ${c.in_flight || 0} · 今日成功率 ${successRate}`
        : "账号池为空";
    }
  }

  // ── 账号表：行签名 + 增量更新 ─────────────────────────────────────────
  // 原来每 10 秒一次 innerHTML 重建整表。号一多后果很具体：滚动位置回弹、
  // hover 的 title 消失、正在看的行跳到别处、选中文本被清空。
  // 现在：首次全量建表；之后签名相同就一个字节都不写，不同才重建那一行；
  // 新 uid 建行、消失的删行、顺序变化用 insertBefore 移动（保留节点身份）。
  // 行内按钮走 tbody 的事件委托 + data-uid，所以重建单行不会丢事件绑定。
  // 今日积分：主数字是今天真实扣掉的积分（余额差），副数字是净增（签到到账 − 扣分）。
  //
  // 为什么不用估算值当主数字：EstimateCredits 按「token × 假设单价（0.25 分/千）」
  // 算，而 2026-12-07 实测同一天估算 635 分、余额只掉 7 分，差 90 倍；单价至今
  // 没有证据。余额差是唯一有实证的口径，所以它当主数字，估算只在没有采样时兜底
  // 并标注「估」。
  // 今日积分的副行「获 X · 耗 Y」：获得与消耗并列，净增放主行。

  function fmtNet(a) {
    const v = Math.round(a.today_net || 0);
    if (!v) return fmtInt(0);
    return (v > 0 ? "+" : "-") + fmtInt(Math.abs(v));
  }

  function todayCreditTip(a) {
    const real = a.today_spent_real === true;
    const spent = real ? (a.today_spent || 0) : (a.today_credits || 0);
    const income = a.today_income || 0;
    const parts = [
      real
        ? `今天真实消耗 ${fmtInt(spent)}（优先取上游今日消费流水，每 6 小时刷新；流水拉不到时用余额差反推${a.today_spent_from ? `，余额自 ${a.today_spent_from} 起算` : ""}）`
        : `今天消耗 ${fmtInt(spent)}（估算：token × 假设单价，尚未取到余额采样）`,
      `签到/礼包到账 ${fmtInt(income)}`,
      `净增 ${fmtNet(a)}`,
      `剩余 ${fmtNum(a.credits)}`,
    ];
    if (!real) parts.push("取两次余额（刷新余额/签到）后自动切换成真实值");
    else if (a.today_spent_from && a.today_spent_from !== "00:00") parts.push("开盘采样不是零点，该时段之前的花费未计入");
    return parts.join(" · ");
  }

  // fmtInt 只留整数：积分是整数分，估算值的小数只会让表格难读。
  function fmtInt(v) {
    const n = Math.round(v || 0);
    return n.toLocaleString("zh-CN");
  }

  // 今日调用口径：优先用折叠重发后的「实际调用数」，历史数据没有指纹
  // （unique_requests 字段是后加的，重启前的记录里是 0）时退回原始请求数，
  // 不能显示 0 —— 那会让人以为今天一次都没调。
  function callCount(a) {
    const uniq = a.today_unique || 0;
    if (uniq > 0) return uniq;
    return a.today_requests || 0;
  }

  function todayCallTip(a) {
    const uniq = a.today_unique || 0;
    const raw = a.today_requests || 0;
    const rep = a.today_repeats || 0;
    const parts = [`东八区今天 00:00 起共 ${fmtNum(raw)} 次请求`];
    if (uniq > 0 && rep > 0) {
      parts.push(`其中重发 ${fmtNum(rep)} 次已折叠（同 body 10 分钟内重复）`);
      parts.push(`实际调用 ${fmtNum(uniq)} 次`);
    } else if (uniq === 0 && raw > 0) {
      parts.push("尚未积累重发指纹（新记录起生效）");
    }
    // 最近一次用「今天」的时间戳：last_used 是跨天统计，某号昨天调过、
    // 今天一次没调时，用它会显示成「最近 5 小时前」，与列里「今天还没调用」矛盾。
    const lastTxt = a.today_last_at ? `最近 ${fmtAgo(a.today_last_at)}` : "今天还没调用";
    parts.push(`累计 ${fmtNum(a.total || 0)} 次 · ${lastTxt}`);
    return parts.join(" · ");
  }

  function accRowSig(a, maxCred) {
    const st = accountState(a);
    // fmtAgo 的文本随时间变。把「距今多少分钟」做成桶放进签名：
    // 完全不进签名 → 「3 分钟前」会冻住；按秒进签名 → 每轮都全表重建。
    const agoBucket = a.last_used ? Math.floor((Date.now() / 1000 - a.last_used) / 60) : -1;
    const errFresh = showLastError(a, Date.now() / 1000) ? 1 : 0;
    return [
      a.uid, a.nickname, a.credits, maxCred, a.checked_in === todayStr() ? 1 : 0,
      st.text, st.cls, st.tip || "", a.cooldown_note || "", a.last_error || "", a.last_error_at || 0, errFresh,
      a.in_flight || 0, a.total || 0, a.success || 0, a.avg_latency_ms || 0,
      agoBucket, a.has_refresh ? 1 : 0, a.has_password ? 1 : 0, a.disabled ? 1 : 0, a.paused ? 1 : 0,
      a.device_bound || "",
      // 今日调用 / 权重三件套：少了它们，勾了「今日调用」排序或调了权重之后
      // 数据变了但行不重绘（签名是行内容的唯一判据）。
      a.today_requests || 0, a.weight_manual || 1, a.credit_due_tier || 0, a.weight || 0,
      a.today_credits || 0, a.today_net || 0,
      // 真实扣分与到账金额、以及「是否有余额采样」：采样到位后主数字要切换口径。
      a.today_spent || 0, a.today_spent_real ? 1 : 0, a.today_income || 0,
      a.today_spent_from || "", a.today_unique || 0, a.today_repeats || 0,
      // 最近一次调用的时刻：新请求到达时行要重绘（文案是「最近 X 秒前」，
      // 时间流逝另行由 1 秒 tick 更新 data-ago，不进签名）。
      a.today_last_at || 0,
      // 手机号是后补的（user_info 查回来才落盘），不进签名就会一直显示空。
      a.phone || "",
      // 备注改了要立刻重绘；到期额度与时刻是余额刷新才变的观察值。
      a.note || "", a.credit_expire || 0, a.credit_expire_points || 0,
      // 速率与有效期：新列的可见内容。旧实现按「天」进签名
      // （Math.floor(expires_at / 86400000)），现在文案细到 0.1 天、还多了进度条与
      // 续期副行，统一交给 expirySig 一个口径，两套粒度并存会让同一次变化触发两次判定。
      a.speed_samples || 0, fmtSpeed(a).text, expirySig(a),
      a.refreshed_at || "", a.session_capped ? 1 : 0, a.session_dead ? 1 : 0,
      // 分组名显示在账号列第二行，改了要立刻重绘。
      groupOf(a),
      // 排序模式也在签名里：自定义顺序下每行多两个 ↑↓ 按钮，
      // 不进签名就会「切了自定义顺序，按钮不出现」。
      state.accView.sort === "custom" ? 1 : 0,
    ].join("\u0001");
  }

  // 凭证有效期：`expires_at` 是 access_token 的到期时刻（unix 毫秒，0 = 未知）。
  // 以前面板完全不显示它，「这个号还能撑多久」只能翻 auths/ 里的 json 猜——
  // 而裸 token / 客户端目录导入的号只有一个月的票，到期当天直接开始 401。
  const pad2 = (n) => (n < 10 ? "0" + n : "" + n);

  // 上游正常续期周期实测 30 天。进度条拿它当满格基准：用一个「理想满值」而不是
  // 池内最大值，条才代表「这一张票还剩多少寿命」，而不是「跟别的号比谁更长」。
  const EXPIRY_FULL_DAYS = 30;
  // 状态列里的 last_error 只当「当前告警」显示；空闲账号上最后一次 499 若没有
  // 成功请求来覆盖，会一直挂着。超过 10 分钟就按历史记录处理（数据仍留在
  // overview 与日志里供排障），冷却/熔断期间则始终显示。
  const LAST_ERROR_TTL_SEC = 600;

  // 绝对时刻统一成「YYYY-MM-DD HH:mm」：tip 里的时刻要能直接对上游账单和
  // 客户端日志，相对时间（还剩 1.2 天）只放正文。
  function fmtStamp(ms) {
    if (!(ms > 0)) return "未记录";
    const d = new Date(ms);
    if (Number.isNaN(d.getTime())) return "未记录";
    return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} `
      + `${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
  }

  // 续期副行：有值就走 data-ago 让 1 秒 tick 自己走秒；解析失败（老数据写了非
  // RFC3339 的字符串）退化成纯文本时刻，不能显示成「未记录」——那等于把
  // 「续期过但格式不认识」谎报成「从没续期」。
  function refreshSubHtml(a) {
    const raw = a.refreshed_at || "";
    if (!raw) return "未记录续期";
    const ms = Date.parse(raw);
    if (!(ms > 0)) return `最后续期 ${esc(raw)}`;
    const ts = Math.floor(ms / 1000);
    return `最后续期 <span data-ago="${ts}">${fmtAgo(ts)}</span>`;
  }

  // fmtExpiry 收账号对象（旧签名收毫秒：只能出文案，出不了进度条与续期副行）。
  // 四种形态各自的含义：
  //   capped = refresh_token 还在、但会话已被上游判到顶，换不出新票（「残票」）
  //   未知   = 凭证里压根没有 expires_at（裸 token / 客户端目录导入）
  //   已过期 = 上游会直接 401，必须重新登录
  //   正常   = 剩余天数 + 进度条
  function fmtExpiry(a) {
    a = a || {};
    const capped = !!a.session_capped;
    const expMs = Number(a.expires_at) || 0;
    const expAbs = fmtStamp(expMs);
    // 解析失败时与 refreshSubHtml 的副行口径一致：显示原文，不能把「续期过但格式
    // 不认识」谎报成「未记录」。
    const refMs = a.refreshed_at ? Date.parse(a.refreshed_at) : 0;
    const refAbs = a.refreshed_at ? (refMs > 0 ? fmtStamp(refMs) : a.refreshed_at) : "未记录";
    const cappedNote = "残票：refresh_token 还在，但会话已被上游判到顶，不会再签出新票，只能重新登录";
    if (capped) {
      return {
        text: "会话到顶（残票）", cls: "bad", pct: 0, capped: true,
        tip: `到期 ${expAbs} · 最后续期 ${refAbs} · ${cappedNote}`,
        subHtml: refreshSubHtml(a),
      };
    }
    if (!(expMs > 0)) {
      return {
        text: "未知", cls: "muted", pct: 0, capped,
        tip: `凭证里没有 expires_at（裸 token / 客户端目录导入常见）：到期前重新登录或导入一次即可 · 最后续期 ${refAbs}`,
        subHtml: refreshSubHtml(a),
      };
    }
    const remain = expMs - Date.now();
    if (remain <= 0) {
      return {
        text: "已过期", cls: "bad", pct: 0, capped,
        tip: `access_token 已于 ${expAbs} 过期：上游会直接拒绝，重新登录或导入一次恢复 · 最后续期 ${refAbs}`,
        subHtml: refreshSubHtml(a),
      };
    }
    const days = remain / 86400000;
    const pct = Math.max(0, Math.min(100, (days / EXPIRY_FULL_DAYS) * 100));
    // 颜色档按 Math.ceil(days)：还剩 20 小时算「1 天内」转黄，与正文「1.0 天」自洽。
    const cls = Math.ceil(days) <= 3 ? "warn" : "";
    return {
      text: days.toFixed(1) + " 天", cls, pct, capped,
      tip: `到期 ${expAbs}（还剩 ${days.toFixed(1)} 天）· 最后续期 ${refAbs}`,
      subHtml: refreshSubHtml(a),
    };
  }

  // 速率：最近几次流式对话的 completion ÷ 上游生成耗时（TTFB），后端取中位数。
  // 样本不足 3 个一律不出数：单次调用受提示词长度和模型影响极大，一个样本
  // 足够把人误导成「这个号突然变快了」。非流式与生图没有可比的分母，不入样。
  function fmtSpeed(a) {
    const samples = a.speed_samples || 0;
    const rate = a.speed_tok_per_sec || 0;
    const tip = `最近 ${samples} 次流式对话的 completion÷上游生成耗时（取中位数）；非流式与生图调用不参与统计`
      + "。本网关上游是非增量 SSE，单次请求的首字节时间本来就是整段生成时间，所以这个数值就是真实生成速率";
    if (samples < 3 || rate <= 0) return { text: "—", cls: "muted", samples, tip };
    // 阈值按本网关自己的实测分布定：上游非增量 SSE，2026-12-14 连发 7 个流式样本
    // 落在 4.7–29.6 tok/s、中位数 10。参考项目那套 120/60 是给真增量模型（≈300 tok/s）
    // 定的，直接搬过来这一列会永远是红的。
    const cls = rate >= 25 ? "" : rate >= 10 ? "warn" : "bad";
    return { text: rate.toFixed(1) + " tok/s", cls, samples, tip };
  }

  // 调度开关单独成一列：它表达的是「这个号长期参不参与选号」，在操作列里和一群
  // 一次性动作（签到/测连通/移除）混排时几乎看不出当前是开是关；开关把手的位置
  // 本身就在表达状态。关掉只影响选号，账号与凭证都保留。
  function renderSchedCell(a) {
    const schedOn = !a.disabled;
    return `<td class="sched-cell" data-label="参与调度">`
      + `<button class="switch${schedOn ? " on" : ""}" data-act="toggle-sched" data-uid="${esc(a.uid)}" `
      + `role="switch" aria-checked="${schedOn}" title="${schedOn
        ? "调度开启中（点一下关掉：账号保留，不再参与选号）"
        : "调度已关闭（点一下恢复参与选号）"}">`
      + `<i></i></button></td>`;
  }

  // 进 accRowSig 的「有效期指纹」。text 里是 1 位小数的剩余天数，约 2.4 小时才变
  // 一次，因此只有跨过那个点才重绘一行——比按天进签名细，又不会每轮都重建整表。
  // 但颜色档 cls 由 Math.ceil(days) <= 3 决定：从 3.05 天走到 2.99 天时 text 仍是
  // 「3.0 天」、floor(pct) 与 refreshed_at 也不变，cls 若不进签名，黄/默认色最长会
  // 滞后约 2.4 小时才重绘，所以 cls 必须参与签名。
  function expirySig(a) {
    const ex = fmtExpiry(a);
    return ex.text + "|" + ex.cls + "|" + Math.floor(ex.pct) + "|" + (a.session_capped ? 1 : 0) + "|" + (a.refreshed_at || "");
  }

  // 操作列图标：内联 SVG（lucide 风格，15px、currentColor、描边 1.8）。
  // 为什么不用文字：十几个动作挤在固定宽的操作列里，中文标签既占宽又把行高顶高，
  // 一屏能扫的账号数明显变少；图标 + title 悬停提示更省地方，也不丢可读性。
  const ICON_PATHS = {
    checkin: '<rect x="3" y="4" width="18" height="18" rx="2"/><path d="M8 2v4M16 2v4M3 10h18"/><path d="m9 16 2 2 4-4"/>',
    note: '<path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/>',
    loginClient: '<path d="M15 3h4a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2h-4"/><path d="m10 17 5-5-5-5"/><path d="M15 12H3"/>',
    refresh: '<polyline points="23 4 23 10 17 10"/><polyline points="1 20 1 14 7 14"/><path d="M3.51 9a9 9 0 0 1 14.85-3.36L23 10M1 14l4.64 4.36A9 9 0 0 0 20.49 15"/>',
    test: '<path d="M13 2 3 14h9l-1 8 10-12h-9l1-8z"/>',
    resume: '<polygon points="6 3 20 12 6 21 6 3"/>',
    revive: '<path d="M21 12a9 9 0 1 1-9-9"/><path d="M21 3v6h-6"/>',
    weight: '<line x1="4" y1="21" x2="4" y2="14"/><line x1="4" y1="10" x2="4" y2="3"/><line x1="12" y1="21" x2="12" y2="12"/><line x1="12" y1="8" x2="12" y2="3"/><line x1="20" y1="21" x2="20" y2="16"/><line x1="20" y1="12" x2="20" y2="3"/><line x1="1" y1="14" x2="7" y2="14"/><line x1="9" y1="8" x2="15" y2="8"/><line x1="17" y1="16" x2="23" y2="16"/>',
    remove: '<path d="M3 6h18"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6"/><path d="M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/>',
    up: '<path d="m18 15-6-6-6 6"/>',
    down: '<path d="m6 9 6 6 6-6"/>',
  };
  function iconBtn(act, uid, icon, title, extra = "", cls = "") {
    const path = ICON_PATHS[icon] || "";
    return `<button class="icon-btn${cls ? " " + cls : ""}" data-act="${act}" data-uid="${esc(uid)}"${extra} `
      + `title="${esc(title)}" aria-label="${esc(title)}">`
      + `<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" `
      + `stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">${path}</svg></button>`;
  }
  function accRowHtml(a, maxCred) {
    const now = Date.now() / 1000;
    const st = accountState(a);
    const signed = a.checked_in === todayStr();
    // 账号列的未绑提示：放在第一列是因为它决定「这个号有没有资格拿每日积分」，
    // 比签到状态更该被先看到；用标签而不是纯文字，扫视时不会漏掉。
    const devTag = a.device_bound === "unbound"
      ? `<span class="tag warn" title="上游只给已绑定可信设备的账号发每日积分；账号池点「补绑设备」，或到官方客户端登录一次即可绑定">未绑设备</span> `
      : "";
    // 积分条：剩余 / 池内最高。表达的是「这个号还剩多少额度」的绝对量，
    // 基准取全池最大值、不跟筛选走——否则同一个号切筛选前后百分比会变，
    // 「筛到只剩低分号时显示满格」会被误读成额度健康。
    const pct = Math.min(100, Math.round(((a.credits || 0) / maxCred) * 100));
    const pctCls = pct < 15 ? "bad" : pct < 40 ? "warn" : "";
    const actions = [];
    // 调度开关已移交第二列「参与调度」（renderSchedCell）：那是它的语义位置，
    // 操作列只留一次性动作，一排图标里混一个常驻开关看不出当前状态。
    const checkinTip = signed ? "今日已签到" : "签到：先查今天领没领，没领就调官方客户端自动领取（会重启客户端）";
    actions.push(iconBtn("checkin", a.uid, "checkin", checkinTip, "", signed ? "ok" : "bad"));
    // 备注：改一次就写进账号文件（换机器打开面板也还在），显示在账号列第二行。
    actions.push(iconBtn("note", a.uid, "note", "设置备注（显示在账号列第二行，留空即清除）", ` data-note="${esc(a.note || "")}"`));
    // 手写权重是低频设置动作，和备注一样属于一次性操作；留在权重列会把数字列
    // 撑成三行，进而顶高整张账号表。
    actions.push(iconBtn("weight", a.uid, "weight", "改手写权重（0.1–10，1 = 不干预）", ` data-weight="${a.weight_manual || 1}"`));
    // 登录到客户端：把该号凭证写进官方客户端的登录态文件并重启它。
    // 这条路的用处是去客户端里点「领取积分」——每日 300 只能在客户端里领
    // （验证码票据只能由客户端渲染进程内的 SDK 签发，面板复刻不出来）。
    actions.push(iconBtn("login-client", a.uid, "loginClient", "把该账号凭证写进官方客户端并重启（会替换客户端当前登录，原登录态自动备份）"));
    // 续期凭证：账号密码登录的号用本机保存的账号密码重新登录换新票（IAM 票没有
    // 独立 refresh_token，重登是唯一续期方式）；其余号仍用独立 refresh_token 换票。
    // 2026-12-21 真机实测：浏览器授权 login_with_authorization_code 换票返回的
    // refresh_token 与 access_token 是同一串，/refresh 原样退回，当前签发的账号都
    // 不可用 refresh 续期；上游未来若下发独立票会自动可用。
    // 按钮对每一行都显示：不可续期的号点下去由后端 400 给出原因。
    const refreshTip = a.has_password
      ? "续期凭证：用本机保存的账号密码重新登录一次，换取新票并落盘"
      : a.session_capped
        ? "续期凭证：该账号会话已到顶（残票），续期签不出新票，需重新登录或从官方客户端同步"
        : a.has_refresh === false
          ? "续期凭证：该账号不可续期（没有独立 refresh_token），点击会提示原因；重新用「添加账号 → 账号密码」登录并保存密码后可用续期"
          : "续期凭证：立即用独立 refresh_token 向上游换票并落盘";
    actions.push(iconBtn("refresh", a.uid, "refresh", refreshTip));
    // 测连通：真发一次最小对话走网关同一条上游路径。列表状态来自本地历史，
    // 一个刚导入、从没发过请求的号即使已被吊销也显示正常；user_info 又测不出
    // 「对话域被限流」，只有真的发一次 chat 才能回答「这个模型现在能不能用」。
    const testModel = (state.overview && state.overview.default_model) || "";
    actions.push(iconBtn("test", a.uid, "test", "测连通：真发一次对话（默认模型 " + (testModel || "未配置") + "，会弹窗让你指定模型）"));
    if (!a.disabled && a.paused) {
      // 「暂停」按钮已按需求移除，但已暂停的号仍要能恢复：否则那一行没有任何
      // 入口能把它放回调度，只能去改状态文件。
      actions.push(iconBtn("resume", a.uid, "resume", "恢复调度（该号已暂停）"));
    } else if (!a.disabled) {
      if (a.cooldown_until > now || a.breaker_until > now) {
        actions.push(iconBtn("revive", a.uid, "revive", "解除冷却/熔断，立即回到可调度"));
      }
    }
    actions.push(iconBtn("remove", a.uid, "remove", "移除账号（凭证备份到 auths/removed/）", "", "danger"));
    // 权重 = (1 + 到期积分档加成 + 闲置补偿) × 手写权重。手写值放小字后缀：
    // 只显示最终值会看不出「我设的 3 怎么变成 18 了」，只显示手写值又看不出
    // 到期加成在起作用。到期档位来自后端 credit_due_tier（0 = 未落档）。
    const wm = a.weight_manual || 1;
    const dueTier = a.credit_due_tier || 0;
    const DUE_LABEL = { 6: "6 小时内", 24: "1 天内", 72: "3 天内", 168: "7 天内" };
    const dueTag = DUE_LABEL[dueTier] || "";
    const weightTip = `最终权重 ${(a.weight || 0).toFixed(2)} = (1 + 到期加成 + 闲置补偿) × 手写权重 ${wm}`
      + (dueTag ? `；最近一批积分${dueTag}到期，已按对应档位加成` : "；最近没有临近到期的积分批次");
    const weightCell = `<div class="n" title="${esc(weightTip)}">${(a.weight || 0).toFixed(2)}</div>`;
    // 自定义顺序下才给上移/下移：默认排序里「上移」没有意义（位置由排序决定）。
    if (state.accView.sort === "custom") {
      actions.unshift(iconBtn("ord-up", a.uid, "up", "上移一位"));
      actions.push(iconBtn("ord-down", a.uid, "down", "下移一位"));
    }
    // data-label 是手机端「卡片化」用的：≤760px 时表头隐藏、每个 td 前面
    // 用 ::before 打出字段名，否则一屏数字看不出哪列是哪列。
    // 主行放手机号：昵称撞名时它是唯一能一眼分清是谁的信息；没有手机号才退昵称。
    // 第二行小字放备注（没设备注就退 uid），所以 uid 不再单独占一行。
    const nowSec = Math.floor(Date.now() / 1000);
    // 积分条只表达「池内占比」，绝对量（剩余多少、池内最高多少）与到期批次一起
    // 挂在条的 tip 上：格子里已经要放余额、今日净增、到期批次三行，再塞数字会糊掉。
    const barTip = `剩余 ${fmtNum(a.credits)}（池内最高 ${fmtNum(maxCred)}，占比 ${pct}%）` +
      (a.credit_expire > nowSec
        ? `；${fmtNum(a.credit_expire_points)} 分 ${fmtDue(a.credit_expire - nowSec)}到期`
        : "");
    const sp = fmtSpeed(a);
    const ex = fmtExpiry(a);
    // 「今日 +N/-N」紧跟在余额下面：余额是存量、净增是流量，只看余额看不出今天
    // 是在涨还是在掉；0 也照显，否则会被读成「今天没数据」。
    const net = Math.round(a.today_net || 0);
    const netCls = net > 0 ? "ok" : net < 0 ? "bad" : "";
    return `<tr data-uid="${esc(a.uid)}">
      <td class="chk-col"><input type="checkbox" class="acc-chk" data-uid="${esc(a.uid)}" ${state.accSel.has(a.uid) ? "checked" : ""} aria-label="选中 ${esc(a.uid)}"></td>
      <td class="who" data-label="账号">
        <div class="acct-name" title="${esc(a.note ? a.nickname || a.uid : "")}">${esc(a.phone || a.nickname || a.uid)}</div>
        <div class="uid">${devTag}<button class="grp${groupOf(a) ? " set" : ""}" type="button" data-act="group" data-uid="${esc(a.uid)}" data-group="${esc(groupOf(a))}"
          title="设置账号分组（留空移出分组；输入新名字会自动建组）">${groupOf(a) ? esc(groupOf(a)) : "未分组"}</button>${esc(a.note || a.uid)}${a.has_password ? " · 可密码续期" : a.has_refresh ? "" : " · 不可续期"}</div>
      </td>
      ${renderSchedCell(a)}
      <td data-label="状态" title="${esc(st.tip || "")}"><span class="tag ${st.cls}">${esc(st.text)}</span>
        ${a.cooldown_note && (a.cooldown_until > now) ? `<div class="uid">${esc(a.cooldown_note)}</div>` : ""}
        ${showLastError(a, nowSec) ? `<div class="uid" title="${esc(a.last_error)}">${esc(a.last_error.slice(0, 40))}</div>` : ""}
      </td>
      <td class="num" data-label="权重">${weightCell}</td>
      <td class="num" data-label="速率" title="${esc(sp.tip)}"><span class="${sp.cls}">${esc(sp.text)}</span></td>
      <td class="cred-cell" data-label="积分余额" title="${esc(todayCreditTip(a))}">
        <div class="n">${fmtNum(a.credits)}</div>
        <div class="bar" title="${esc(barTip)}"><i class="${pctCls}" style="width:${pct}%"></i></div>
        <div class="uid"><span class="${netCls}">今日 ${fmtNet(a)}</span></div>
        ${creditExpireLine(a)}
      </td>
      <td class="num" data-label="本日调用" title="${esc(todayCallTip(a))}">${fmtNum(callCount(a))}
        <div class="uid muted" title="${a.today_last_at ? "" : "时间戳从本次升级起记录，历史调用没有这一项"}">${a.today_last_at
          ? `最近 <span data-ago="${a.today_last_at}">${fmtAgo(a.today_last_at)}</span>`
          : "最近 —"}</div>
      </td>
      <td class="num exp-cell" data-label="Token 有效期" title="${esc(ex.tip)}">
        <span class="${ex.cls}">${esc(ex.text)}</span>
        ${ex.pct > 0 ? `<div class="bar"><i class="${ex.cls}" style="width:${ex.pct}%"></i></div>` : ""}
        <div class="uid">${ex.subHtml}</div>
      </td>
      <td class="acts" data-label="操作"><div class="rowacts">${actions.join("")}</div></td>
    </tr>`;
  }

  // <template> 解析成节点：不执行脚本、不加载资源，
  // 也不像往活 DOM 里插字符串那样触发整表重排。
  function trFromHtml(html) {
    const tpl = document.createElement("template");
    tpl.innerHTML = html;
    return tpl.content.firstElementChild;
  }

  const ACC_STATUS = [
    { k: "all", label: "全部" },
    { k: "issue", label: "异常" },
    { k: "ok", label: "可用" },
    { k: "cool", label: "冷却" },
    { k: "paused", label: "暂停" },
    { k: "off", label: "禁用" },
  ];

  function renderAccChips(all) {
    const box = $("#accStatusChips");
    if (!box) return;
    const n = { all: all.length, issue: 0, ok: 0, cool: 0, paused: 0, off: 0 };
    all.forEach((a) => {
      const s = accStatus(a);
      n[s]++;
      if (s !== "ok") n.issue++;
    });
    const v = state.accView;
    // 签名没变就不写 DOM：10 秒轮询里绝大多数轮次计数都不变，
    // 白写一次 innerHTML 等于让整条工具栏重排一次。
    const sig = ACC_STATUS.map((s) => s.k + n[s.k]).join("|") + v.status;
    if (box.dataset.sig === sig) return;
    box.dataset.sig = sig;
    box.innerHTML = ACC_STATUS.map((s) => {
      const tone = s.k === "issue" && n.issue ? " bad" : (s.k === "cool" && n.cool) ? " warn" : "";
      return `<button class="chip${v.status === s.k ? " on" : ""}${tone}" data-status="${s.k}" type="button">` +
        `${s.label}<span class="n">${n[s.k]}</span></button>`;
    }).join("");
  }

  // 账号分组：组名与归属存在后端（DataDir/account-groups.json），这里只做筛选与
  // 整组开关。分组是展示偏好，不进凭证文件——换台机器打开面板分组仍在。
  function groupOf(a) {
    return String((a && a.group) || "").trim();
  }

  function accGroupList() {
    return ((state.overview && state.overview.account_groups) || []).map(String);
  }

  // renderAccGroups 渲染分组条：每组一个筛选 chip + 一个整组调度开关。
  // 「全部 / 未分组」只做筛选，不给开关——没有明确组成员时不该有批量动作。
  function renderAccGroups(all) {
    const box = $("#accGroupChips");
    if (!box) return;
    const names = accGroupList();
    const v = state.accView;
    // 组被删/改名后把选中项收回「全部」，否则会停在一个不存在的筛选上空表。
    if (v.group !== "all" && v.group !== "none" && !names.includes(v.group)) v.group = "all";
    const counts = {};
    names.forEach((n) => { counts[n] = { total: 0, off: 0 }; });
    let unassigned = 0;
    let unassignedOff = 0;
    all.forEach((a) => {
      const g = groupOf(a);
      if (!g) {
        unassigned++;
        if (a.disabled) unassignedOff++;
        return;
      }
      if (counts[g]) {
        counts[g].total++;
        if (a.disabled) counts[g].off++;
      }
    });
    // 每 10 秒轮询都会走到这里：签名不变就不写 DOM，避免分组条反复重排。
    const sig = names.join("\u0001") + "|" + JSON.stringify(counts) + "|" + v.group + "|" + all.length;
    if (box.dataset.sig !== sig) {
      box.dataset.sig = sig;
      const chip = (value, label, n) =>
        `<button class="chip grp-pick${v.group === value ? " on" : ""}" type="button" data-group-pick="${esc(value)}">`
        + `${esc(label)}<span class="n">${n}</span></button>`;
      const groupChip = (name) => {
        const c = counts[name] || { total: 0, off: 0 };
        const allOff = c.total > 0 && c.off === c.total;
        const on = c.total === 0 ? false : !allOff;
        return `<span class="grp-item">`
          + `<button class="chip grp-pick${v.group === name ? " on" : ""}" type="button" data-group-pick="${esc(name)}">`
          + `${esc(name)}<span class="n">${c.total}</span></button>`
          + `<button class="switch mini${on ? " on" : ""}" type="button" role="switch"`
          + ` aria-checked="${on}" data-group-toggle="${esc(name)}" data-disabled="${allOff ? 1 : 0}"`
          + ` aria-label="整组开关：${esc(name)}" title="${c.total === 0
            ? "分组内没有账号"
            : on
              ? `整组关闭调度（${c.total} 个账号；账号与凭证保留）`
              : `整组开启调度（${c.total} 个账号；同时清冷却/熔断并恢复暂停）`}"`
          + `${c.total === 0 ? " disabled" : ""}><i></i></button></span>`;
      };
      box.innerHTML = chip("all", "全部", all.length)
        + names.map(groupChip).join("")
        + chip("none", "未分组", unassigned);
    }
    // 改名/删除只对「选中的具体组」有意义；选全部或未分组时藏起来。
    const selected = v.group !== "all" && v.group !== "none" && names.includes(v.group) ? v.group : "";
    const rename = $("#accGroupRename");
    const del = $("#accGroupDel");
    if (rename) rename.hidden = !selected;
    if (del) del.hidden = !selected;
  }

  // refreshGroups 只重拉 overview：分组文件是后端读盘状态，改完必须重新取一份，
  // 否则分组条还按旧名字渲染。
  async function refreshGroups(select) {
    await loadOverview();
    if (select !== undefined) state.accView.group = select;
    renderAccounts();
  }

  // 异常汇总条：全池健康时整条 hidden，0 高 0 边距，不占位。
  // 留一条常驻空条既浪费高度，又会被读成「装饰」——异常真出现时反而不显眼。
  function renderAlertBar(all) {
    const bar = $("#alertBar");
    if (!bar) return;
    const n = { off: 0, cool: 0, paused: 0 };
    all.forEach((a) => {
      const s = accStatus(a);
      if (n[s] !== undefined) n[s]++;
    });
    const parts = [];
    if (n.off) parts.push(n.off + " 个已禁用");
    if (n.cool) parts.push(n.cool + " 个冷却 / 熔断");
    if (n.paused) parts.push(n.paused + " 个已暂停");
    if (!parts.length) {
      bar.hidden = true;
      return;
    }
    bar.hidden = false;
    const txt = $("#alertText");
    if (txt) txt.textContent = "需要关注：" + parts.join(" · ");
    const dot = $("#alertDot");
    if (dot) dot.className = "pulse " + (n.off || n.cool ? "bad" : "warn");
    const chips = $("#alertChips");
    if (chips) {
      chips.innerHTML = [
        n.off ? `<button class="chip on bad" data-status="off" type="button">查看禁用 ${n.off}</button>` : "",
        n.cool ? `<button class="chip on warn" data-status="cool" type="button">查看冷却 ${n.cool}</button>` : "",
        n.paused ? `<button class="chip on warn" data-status="paused" type="button">查看暂停 ${n.paused}</button>` : "",
      ].join("");
    }
  }

  function renderAccPager(total, pages, start, shown) {
    const info = $("#accPageInfo");
    const num = $("#accPageNum");
    const prev = $("#accPrev");
    const next = $("#accNext");
    if (info) {
      info.textContent = total ? `第 ${start + 1}–${start + shown} 条 · 共 ${total} 条` : "共 0 条";
    }
    if (num) num.textContent = pages > 1 ? `${state.accView.page} / ${pages}` : "";
    if (prev) prev.disabled = state.accView.page <= 1;
    if (next) next.disabled = state.accView.page >= pages;
  }

  function renderAccounts() {
    const tbody = $("#accounts-table tbody");
    if (!tbody) return;
    const list = (state.overview && state.overview.accounts) || [];
    const v = state.accView;

    if (!list.length) {
      accRows.clear();
      tbody.innerHTML = `<tr><td colspan="10"><div class="empty">
        <div class="big">账号池是空的</div>
        点右上角「添加账号」批量导入凭证，或用「浏览器授权」「手机号」登录。</div></td></tr>`;
      renderAccGroups(list);
      renderAccChips(list);
      renderAlertBar(list);
      renderAccPager(0, 1, 0, 0);
      state.accPageUIDs = [];
      renderBatchBar();
      return;
    }

    const maxCred = Math.max(1, ...list.map((a) => a.credits || 0));
    // ① 过滤 → ② 排序 → ③ 分页，全在内存里完成。
    // 顺序不能换：先分页再排序会让「第 2 页」的含义随排序变，翻页时内容乱跳。
    const filtered = list.filter((a) => accMatch(a, v));
    // 排序下拉要跟 state 保持一致：默认值改成 last_used 后，下拉框若不回写
    // 会一直显示第一项「异常优先」，与实际排序不符。
    const sortSel = $("#accSort");
    if (sortSel && sortSel.value !== v.sort) sortSel.value = v.sort;
    const sorted = accSortList(filtered, v.sort);
    const total = sorted.length;
    const size = v.size > 0 ? v.size : Math.max(1, total);
    const pages = Math.max(1, Math.ceil(total / size));
    // 页码夹紧：筛选后总数变少时，停在原来第 5 页会看到空表（最容易被当成 bug）。
    if (v.page > pages) v.page = pages;
    if (v.page < 1) v.page = 1;
    const start = (v.page - 1) * size;
    const rows = sorted.slice(start, start + size);

    renderAccGroups(list);
    renderAccChips(list);
    renderAlertBar(list);
    renderAccPager(total, pages, start, rows.length);
    // 选中集合自动瘦身：账号被删掉后 uid 不该在批量条里继续计数。
    const alive = new Set(list.map((a) => a.uid));
    for (const uid of [...state.accSel]) {
      if (!alive.has(uid)) state.accSel.delete(uid);
    }
    state.accPageUIDs = rows.map((a) => a.uid);
    renderBatchBar();

    if (!rows.length) {
      accRows.clear();
      // 两种空态要分开：「池子空」和「筛选没命中」的下一步动作完全不同。
      tbody.innerHTML = `<tr><td colspan="10"><div class="empty">
        <div class="big">没有匹配的账号</div>
        当前筛选下 ${list.length} 个号里没有命中的。
        <button class="btn mini" id="accClearFilter" type="button">清除筛选</button></div></td></tr>`;
      state.accPageUIDs = [];
      renderBatchBar();
      return;
    }

    const items = rows.map((a) => ({
      key: a.uid,
      sig: accRowSig(a, maxCred),
      html: () => accRowHtml(a, maxCred), // 惰性求值：签名没变的行连字符串都不拼
    }));

    // 首次（或刚从空态回来）：一次 innerHTML 建全表，比逐行 append 快得多。
    if (!accRows.size) {
      tbody.innerHTML = items.map((it) => it.html()).join("");
      items.forEach((it, i) => accRows.set(it.key, { el: tbody.children[i], sig: it.sig }));
      return;
    }

    // ① 删掉本轮不该存在的行
    const seen = new Set(items.map((it) => it.key));
    for (const [key, row] of accRows) {
      if (seen.has(key)) continue;
      row.el.remove();
      accRows.delete(key);
    }
    // ② 一个游标走完新顺序：对得上就不动，对不上就 insertBefore 拽过来。
    //    处理过的行总在游标之前，所以游标之后剩下的必然是这轮不该存在的节点。
    let cursor = tbody.firstElementChild;
    for (const it of items) {
      let row = accRows.get(it.key);
      const atCursor = !!row && row.el === cursor;
      if (!row) {
        row = { el: trFromHtml(it.html()), sig: it.sig };
        accRows.set(it.key, row);
      } else if (row.sig !== it.sig) {
        const fresh = trFromHtml(it.html());
        row.el.replaceWith(fresh);
        row.el = fresh;
        row.sig = it.sig;
      }
      if (atCursor) cursor = row.el.nextElementSibling;
      else tbody.insertBefore(row.el, cursor);
    }
    while (cursor) {
      const next = cursor.nextElementSibling;
      cursor.remove();
      cursor = next;
    }
  }

  // ── 批量操作 ────────────────────────────────────────────────────────
  // 选中集合跨页保留（翻页、切筛选都不清），批量条只在有选中时出现。
  function renderBatchBar() {
    const bar = $("#accBatchBar");
    if (!bar) return;
    const n = state.accSel.size;
    bar.hidden = n === 0;
    const cnt = $("#accSelCount");
    if (cnt) cnt.textContent = String(n);
    // 表头全选只反映「当前页是否全选」：跨页的选中集合没有可表达的中间态，
    // 硬要显示 indeterminate 反而让人以为全池都选了。
    const all = $("#accCheckAll");
    if (all) {
      const page = state.accPageUIDs || [];
      const picked = page.filter((uid) => state.accSel.has(uid)).length;
      all.checked = page.length > 0 && picked === page.length;
      all.indeterminate = picked > 0 && picked < page.length;
    }
    // 批量归组下拉每次按最新分组重建；保留「加入分组…」占位和「移出分组」，
    // 分组改名/删除后不会留下失效选项。
    const groupSel = $("#accBatchGroup");
    if (groupSel) {
      const names = accGroupList();
      const sig = names.join("\u0001");
      if (groupSel.dataset.groupsSig !== sig) {
        groupSel.dataset.groupsSig = sig;
        groupSel.innerHTML = '<option value="">加入分组…</option>'
          + names.map((name) => `<option value="${esc(name)}">${esc(name)}</option>`).join("")
          + '<option value="__none__">移出分组</option>';
      }
    }
  }

  const BATCH_LABELS = {
    enable: "启用", disable: "禁用", pause: "暂停", resume: "恢复",
    checkin: "签到", balance: "刷新余额", remove: "删除", group: "加入分组",
  };

  async function runBatch(action, extra) {
    const uids = [...state.accSel];
    if (!uids.length) return;
    if (action === "remove" && !confirm(`确定删除 ${uids.length} 个账号？凭证会备份到 auths/removed/，误删可从服务器取回。`)) return;
    const bar = $("#accBatchBar");
    const btns = bar ? [...bar.querySelectorAll("button[data-batch], #accBatchGroup")] : [];
    btns.forEach((b) => { b.disabled = true; });
    const label = action === "group"
      ? (extra && extra.group ? `加入分组「${extra.group}」` : "移出分组")
      : (BATCH_LABELS[action] || action);
    try {
      const r = await api("/panel/api/accounts/batch", { method: "POST", body: { action, uids, ...(extra || {}) } });
      const failed = (r.results || []).filter((x) => !x.ok);
      if (action === "remove") {
        // 成功的从选中集合摘掉；失败的留着，用户能看清是哪些没删掉。
        (r.results || []).forEach((x) => { if (x.ok) state.accSel.delete(x.uid); });
      }
      if (!failed.length) {
        toast(`${label}：${r.succeeded} 个已完成`, "ok");
      } else {
        const first = failed[0];
        toast(`${label}：成功 ${r.succeeded} / ${r.total}，首个失败 ${first.uid}：${first.error}`, "bad");
      }
      await loadOverview();
    } catch (err) {
      if (err.message !== "unauthorized") toast(err.message, "bad");
    } finally {
      btns.forEach((b) => { b.disabled = false; });
    }
  }

  function todayStr() {
    const d = new Date();
    const p = (x) => String(x).padStart(2, "0");
    return d.getFullYear() + "-" + p(d.getMonth() + 1) + "-" + p(d.getDate());
  }

  function renderScheduler() {
    const o = state.overview;
    const box = $("#scheduler-body");
    if (!o || !o.scheduler) {
      box.innerHTML = `<div class="kv"><span class="k">调度器</span><span class="v">未启用</span></div>`;
      return;
    }
    const cfg = o.scheduler.config || {};
    const results = o.scheduler.results || {};
    const rows = [
      ["签到时点", (cfg.CheckinHours || []).map((h) => h + ":00").join(" / ") + (cfg.CheckinEnabled ? "" : "（已关闭）")],
      // 说清楚「签到」到底做什么：它不是发分入口（grant 恒幂等空操作），
      // 而是观测当天有没有 daily_grant 到账。不写这句会被当成「点了就该加分」。
      ["签到做什么", "观测当日 daily_grant 是否到账（发放由上游按天触发，时点不固定）"],
      ["保活时点", ((cfg.KeepaliveHours || []).length >= 24 ? "每小时" : (cfg.KeepaliveHours || []).map((h) => h + ":00").join(" / ")) + (cfg.KeepaliveEnabled ? "" : "（已关闭）")],
      ["余额刷新", (cfg.BalanceRefreshMinutes || 0) + " 分钟一次"],
      // 签到与保活/刷余额的覆盖口径不同：禁用只表示不参与选号，签到是拿每日
      // 积分的动作，禁用号漏一天就永久少 300 分（解禁时额度已清零）。
      ["签到范围", "全部账号（含已禁用）"],
      ["含已禁用账号（保活/刷余额）", cfg.IncludeDisabled ? "是" : "否"],
      ["新号静默期", (cfg.NewAccountGraceDays || 0) + " 天"],
    ];
    const resultRows = Object.keys(results).map((job) => {
      const r = results[job];
      const name = { checkin: "签到", keepalive: "保活", balance: "余额" }[job] || job;
      return [name + " 最近一次", `${r.ok || 0} 成功 / ${r.skipped || 0} 跳过 / ${r.failed || 0} 失败 · ${fmtTime(r.ended_at)}`];
    });
    box.innerHTML = rows.concat(resultRows).map(([k, v]) =>
      `<div class="kv"><span class="k">${esc(k)}</span><span class="v">${esc(v)}</span></div>`).join("") +
      sessionStickyRow(o.session);
  }

  // sessionStickyRow 渲染「绑定 N / 容量 · 命中率 X%」。
  //
  // 为什么不直接拼 `/ ${max_bindings}`：max_bindings=0 是「粘性未启用」的零值形态
  // （Router 未建），渲染成「绑定 0 / 0」会让人以为容量真的配成 0，然后跑去查配置。
  // 淘汰数只在真的顶穿过上限时出现——常态挂个「已淘汰 0」纯属噪音。
  function sessionStickyRow(sess) {
    if (!sess) return "";
    const cap = Number(sess.max_bindings || 0);
    const capText = cap > 0 ? ` / ${cap}` : "";
    const evicted = Number(sess.evicted || 0);
    const evictText = evicted > 0 ? ` · 已淘汰 ${evicted}` : "";
    const hits = ((sess.hit_rate || 0) * 100).toFixed(0);
    return `<div class="kv"><span class="k">会话粘性</span><span class="v">绑定 ${sess.bindings || 0}${capText} · 命中率 ${hits}%${evictText}</span></div>`;
  }

  // ---------------------------------------------------------------------
  // 渲染：模型

  // 模型卡片：一屏看清「能不能用、贵不贵、多大上下文」。
  //
  // 原来是七列表格，ID 和名称各占一列、上下文是 1000000 这种原始数字，
  // 扫一眼分不出哪个免费、哪个上下文大。改成卡片 + 人读的数值格式。
  // 单价换算：2026-12-22 受控实测 x1 约 0.25 分/千 token（x0.5 模型 25,604 输入 +
  // 156 输出对应账单 −3 分反推），每请求下限 1 分。
  // 上游目录只给倍率不给单价，所以这里用「实测拟合的基准 × 目录倍率」估，
  // 界面上必须标「≈」，别让用户当账单。
  const RATE_X1_PER_KTOKEN = 0.25;

  function multiplierOf(m) {
    const n = parseFloat(String(m.credits || "").replace("x", ""));
    return Number.isFinite(n) ? n : null;
  }

  function estCost(m) {
    const free = m.billing_status === "limited_free" || m.credits === "x0";
    if (free) return '<span>单价 <b>免费</b></span>';
    const mult = multiplierOf(m);
    if (mult == null) return "";
    const rate = mult * RATE_X1_PER_KTOKEN;
    return `<span>≈ <b>${rate >= 0.1 ? rate.toFixed(2) : rate.toFixed(3)}</b> 分/千token</span>`;
  }

  function fmtCount(n) {
    if (!n) return "—";
    if (n >= 10000) {
      const wan = n / 10000;
      return (wan >= 100 ? Math.round(wan) : Math.round(wan * 10) / 10) + " 万";
    }
    return String(n);
  }

  function modelCard(m) {
    const free = m.billing_status === "limited_free" || m.credits === "x0";
    const tags = [];
    // 「免费」已经在右上角的价格位显示，标签行里不再重复一次。
    if (m.default) tags.push('<span class="tag ok">默认</span>');
    if (m.reasoning) tags.push('<span class="tag">思考</span>');
    if (m.vision) tags.push('<span class="tag">视觉</span>');
    if (m.category) tags.push('<span class="tag">' + esc(m.category) + '</span>');
    // 上游 visible=false：官网模型选择器里看不到，但**可调用**（默认模型就在这类里）。
    if (m.unlisted) tags.push('<span class="tag warn" title="上游目录未在官网选择器里展示，但实测可调用">上游未列出</span>');
    if (m.hidden) tags.push('<span class="tag bad">已拉黑</span>');
    const price = free
      ? '<span class="pill ok">免费</span>' + (m.base_credits ? ' <s>' + esc(m.base_credits) + '</s>' : '')
      : (m.credits ? esc(m.credits) : '');

    // 别名是网关侧的概念，上游目录里没有——不显示出来，用户根本不知道
    // 自己还能用 gpt-4o / o3 这类名字调这个模型。
    const aliasChips = (m.aliases || []).map((a) =>
      `<button class="tag alias" data-copy="${esc(a)}" title="点击复制别名">${esc(a)}</button>`).join("");

    // 上游的 name 其实是一句「适合做什么」的描述，不是名字；ID 才是要填进请求的。
    // 所以标题用 ID（等宽、可选中），描述放第二行——原来的表格里这两列正好反了。
    return `<div class="model-card${free ? " free" : ""}${m.hidden ? " off" : ""}">
      <div class="mc-head">
        <button class="mc-title" data-copy="${esc(m.id)}" title="点击复制模型 ID">${esc(m.id)}</button>
        <div class="mc-price">${price}</div>
      </div>
      ${m.name ? `<div class="mc-desc" title="${esc(m.name)}">${esc(m.name)}</div>` : ""}
      <div class="mc-tags">${tags.join("") || '<span class="tag">标准</span>'}</div>
      ${aliasChips ? `<div class="mc-aliases"><span class="hint">别名</span>${aliasChips}</div>` : ""}
      ${m.free_note ? `<div class="mc-note">${esc(m.free_note)}</div>` : ""}
      <div class="mc-stats">
        <span>上下文 <b>${fmtCount(m.context_length)}</b></span>
        <span>输出 <b>${fmtCount(m.max_output_tokens)}</b></span>
        ${m.recent_ms ? `<span title="最近成功对话请求的中位耗时（实时统计）">实测 <b class="${m.recent_ms >= 60000 ? "lat-slow" : m.recent_ms >= 25000 ? "lat-warn" : ""}">${fmtDur(m.recent_ms)}</b></span>` : ""}
        ${m.recent_failures ? `<span title="最近窗口内该模型的失败/超时次数">失败 <b class="lat-slow">${m.recent_failures}</b></span>` : ""}
        ${estCost(m)}
      </div>
    </div>`;
  }

  // groupOrphans 把「别名 → 目标」按目标聚成 {目标: [别名]}。
  function groupOrphans(orphans) {
    const byTarget = {};
    orphans.forEach((o) => { (byTarget[o.target] = byTarget[o.target] || []).push(o.alias); });
    return byTarget;
  }

  function renderModels() {
    const d = state.models;
    if (!d) return;
    const all = d.models || [];
    const f = state.modelsFilter;
    const q = (f.q || "").trim().toLowerCase();
    const list = all.filter((m) => {
      if (f.freeOnly && !(m.billing_status === "limited_free" || m.credits === "x0")) return false;
      if (!q) return true;
      // 别名也参与搜索：用户往往记着「我平时用 gpt-4o」，而不是上游模型 id。
      return (m.id || "").toLowerCase().includes(q)
        || (m.name || "").toLowerCase().includes(q)
        || (m.aliases || []).some((a) => a.toLowerCase().includes(q));
    });
    // 免费优先，然后按倍率从便宜到贵，最后按名字——这样「该用哪个」一眼可见。
    const priceOf = (m) => {
      const raw = (m.credits || "").replace("x", "");
      const n = parseFloat(raw);
      return Number.isFinite(n) ? n : 999;
    };
    // 同价按 id 排：上游的 name 是中文描述，按它排出来的顺序对用户不可预测。
    list.sort((a, b) => priceOf(a) - priceOf(b) || a.id.localeCompare(b.id));

    let meta = d.refreshed_at
      ? `目录更新于 ${fmtTime(d.refreshed_at)}　·　按倍率从低到高排列　·　点模型 ID 或别名可复制`
      : "尚未拉取过目录（当前可能是兜底清单）";
    if (d.default_model) meta += `　·　默认模型 ${d.default_model}`;
    $("#models-meta").textContent = meta;
    $("#models-billing").textContent =
      "计费口径（实测）：每请求最低 1 分（2026-12-08 账单 99 条：96 条就是 1 分）；x1 约 0.25 分/千 token，倍率线性缩放；缓存命中的输入不计费。"
      + "卡片上的单价是按目录倍率推算的估值，实际以积分流水为准。"
      + "　生图：POST /v1/images/generations（模型 raccoon-image-gen，实测不扣分、单张 20-200s，4K 档 136-148s）。"
      + "实测上游生图接口忽略 model 字段：gpt-image-1/2/2.5、dall-e-2/3 只是客户端别名，"
      + "走的还是同一条通道、同一个模型；真正生效的是 size 与 quality"
      + "（省略 size 时上游给 1254×1254 而不是 1024，quality 默认 low）。"
      + "尺寸有两条上限——最长边 ≤3840、总像素 ≤3840×2160（方形最多 2880×2880），超了网关自动等比压，"
      + "并在响应头 X-XHX-Image-Size 标注实际提交的尺寸。"
      + "单账号并发上限 10（与对话共用），超出会 429，网关会自动等 2 秒原地重试。"
      + "垫图（image/mask）收三种载体：http(s) URL、data URI、裸 base64；"
      + "一次最多 16 张，单张 20MB、合计 48MB。";

    const grid = $("#models-grid");
    let html = list.map(modelCard).join("");

    // 目录外的别名目标：上游目录里没有、但实测仍可调用（如 raccoon-chat-ml-5-5）。
    // 不列出来，用户看到「gpt-4o 映射到一个列表里不存在的模型」只会以为配错了。
    // 它们也要跟着搜索过滤，否则「搜个不存在的词还冒出一张卡」很奇怪。
    const orphans = (d.orphans || []).filter((o) => {
      if (f.freeOnly) return false; // 目录外没有倍率信息，不能声称免费
      if (!q) return true;
      return o.alias.toLowerCase().includes(q) || o.target.toLowerCase().includes(q);
    });
    if (orphans.length) {
      const byTarget = groupOrphans(orphans);
      html += Object.entries(byTarget).map(([target, aliases]) => `
        <div class="model-card ghost">
          <div class="mc-head">
            <button class="mc-title" data-copy="${esc(target)}" title="点击复制模型 ID">${esc(target)}</button>
            <div class="mc-price"><span class="tag warn">目录外</span></div>
          </div>
          <div class="mc-desc">上游目录里没有条目，但别名指向它——实测可调用。
            倍率未在目录中公布；同规模请求实测与 <code>raccoon-8c4485</code>（x1）扣分相同，按 x1 估算。</div>
          <div class="mc-aliases"><span class="hint">别名</span>${aliases.sort().map((a) =>
            `<button class="tag alias" data-copy="${esc(a)}">${esc(a)}</button>`).join("")}</div>
        </div>`).join("");
    }
    // 生图通道：上游 model_catalog 里没有它（只有对话模型），但确实能出图。
    // 不列出来，用户只会以为「这里不能生图」。
    const imageModels = d.image_models || [];
    const imgMatch = !q || "生图".includes(q) || imageModels.some((m) => m.toLowerCase().includes(q));
    if (imageModels.length && imgMatch && !f.freeOnly) {
      const [main, ...aliases] = imageModels;
      html += `
        <div class="model-card">
          <div class="mc-head">
            <button class="mc-title" data-copy="${esc(main)}" title="点击复制模型 ID">${esc(main)}</button>
            <div class="mc-price"><span class="tag ok">生图</span></div>
          </div>
          <div class="mc-desc">文生图 <code>POST /v1/images/generations</code>；图生图 <code>POST /v1/images/edits</code>
            （<code>image</code> 收 URL / data URI / 裸 base64，指向本网关 <code>/v1/images/&lt;id&gt;</code> 的链接直接读盘）。
            默认返回 <code>url</code>（不传 response_format 就是 url；要 base64 传 <code>b64_json</code>）。
            实测 20-200s，不扣积分（不保证长期）。
            上游只有这一个模型组——<b>model 字段不参与路由</b>，真正生效的是 size 与 quality。</div>
          ${aliases.length ? `<div class="mc-aliases"><span class="hint">客户端别名</span>${aliases.map((a) =>
            `<button class="tag alias" data-copy="${esc(a)}">${esc(a)}</button>`).join("")}</div>` : ""}
        </div>`;
    }
    // 统计：前半段始终描述「目录里有什么」，筛选时再补一个「筛出几个」——
    // 否则筛完还是那串数字，看不出过滤生效没有。
    const freeCount = all.filter((m) => m.billing_status === "limited_free" || m.credits === "x0").length;
    const aliasCount = all.reduce((n, m) => n + (m.aliases || []).length, 0) + ((d.orphans || []).length);
    const unlistedCount = all.filter((m) => m.unlisted).length;
    const filtering = !!(q || f.freeOnly);
    $("#models-count").textContent = `${all.length} 个 · ${freeCount} 个免费`
      + (aliasCount ? ` · ${aliasCount} 个别名` : "")
      + (unlistedCount ? ` · ${unlistedCount} 个上游未列出` : "")
      + (filtering ? ` · 筛出 ${list.length + Object.keys(groupOrphans(orphans)).length} 个` : "");

    if (!html) {
      grid.innerHTML = `<p class="hint" style="padding:18px 0">${all.length ? "没有匹配的模型" : "目录为空（上游不可达？点「从上游刷新」重试）"}</p>`;
      return;
    }
    grid.innerHTML = html;

    grid.querySelectorAll("[data-copy]").forEach((el) => {
      el.addEventListener("click", async () => {
        const text = el.dataset.copy;
        try {
          await navigator.clipboard.writeText(text);
          toast("已复制 " + text, "ok");
        } catch (e) {
          prompt("复制这个模型名：", text);
        }
      });
    });
  }

  // ---------------------------------------------------------------------
  // 配置：表单 ⇄ JSON
  //
  // 表单是「按 schema 生成」的，不是手写 60 个 input——加字段只改这张表。
  // 保存时只提交表单里出现的键（服务端 merge），所以没被表单覆盖的高级键
  // 不会因为「保存一下」就丢掉。

  const CONFIG_SCHEMA = [
    {
      title: "基础",
      group: "gateway",
      fields: [
        { path: "listen", label: "监听地址", hint: "如 0.0.0.0:7867", restart: true },
        { path: "api_key", label: "API Key", type: "password", hint: "空 = 不鉴权（仅限本机/私网）" },
        { path: "default_model", label: "默认模型", hint: "请求未带 model 时使用" },
        { path: "auth_dir", label: "账号目录", restart: true },
        { path: "state_file", label: "状态文件", restart: true },
        // 「登录到客户端」要知道客户端在哪。留空时后端从正在运行的客户端进程反查，
        // 客户端没开着就会提示先填这里——比猜安装目录可靠。
        { path: "panel.client_path", label: "官方客户端路径", wide: true, hint: "exe 全路径，如 D:\\xiaohuanxiong\\@raccoonoffice-desktop\\商汤小浣熊.exe；留空 = 从运行中的客户端进程自动识别" },
      ],
    },
    {
      title: "账号池",
      group: "pool",
      fields: [
        { path: "pool.strategy", label: "选号策略", type: "select", options: [
          ["round_robin", "轮转（默认）"], ["priority", "优先级"], ["weighted_random", "加权随机"],
          ["smooth_weighted", "平滑加权轮询"], ["weight_priority", "权重优先"], ["least_inflight", "最少在途"],
        ] },
        { path: "pool.max_in_flight", label: "单号在途上限", type: "number", hint: "上游单号硬上限 5（第 6 个起立即 429，跨模型共享）；别调高" },
        { path: "pool.queue_wait", label: "名额等待", hint: "全部号都满时最多等多久，如 2s；0 = 不等" },
        { path: "pool.breaker_threshold", label: "熔断阈值", type: "number", hint: "连续失败几次触发熔断" },
        { path: "pool.breaker_cooldown", label: "熔断冷却", hint: "如 10m" },
        { path: "pool.degrade_threshold", label: "降权阈值", type: "number" },
        { path: "pool.degrade_cooldown", label: "降权冷却", hint: "如 10m" },
        // 到期积分优先级加权（移植自 workbuddy2api 的四档加成）：命中最紧迫的一档加固定分，
        // 四档互斥不叠加，0 = 关闭该档。判档窗口固定 6h/24h/72h/168h，与每日积分 7 天有效期一致。
        { path: "pool.due_weight_6h", label: "到期加成·6 小时内", type: "number", hint: "默认 12；0 = 关闭该档" },
        { path: "pool.due_weight_1d", label: "到期加成·1 天内", type: "number", hint: "默认 8；0 = 关闭该档" },
        { path: "pool.due_weight_3d", label: "到期加成·3 天内", type: "number", hint: "默认 5；0 = 关闭该档" },
        { path: "pool.due_weight_7d", label: "到期加成·7 天内", type: "number", hint: "默认 3；0 = 关闭该档" },
      ],
    },
    {
      title: "冷却",
      group: "pool",
      fields: [
        { path: "cooldown.plan_credit", label: "额度不足冷却", hint: "如 12h；0 = 到次日 04:00" },
        { path: "cooldown.soft_rate", label: "限流冷却基数", hint: "如 60s，连续触发指数退避" },
        { path: "cooldown.soft_rate_max", label: "限流冷却封顶", hint: "如 2h" },
        { path: "cooldown.account_lock", label: "封号冷却基数", hint: "上游风控封禁（200109）冷却，如 4h；上游说「几小时后自动解除」，别调到分钟级" },
        { path: "cooldown.account_lock_max", label: "封号冷却封顶", hint: "重复封禁每次翻倍，如 12h" },
      ],
    },
    {
      title: "封号告警",
      fields: [
        { path: "alert.webhook_url", label: "Webhook 地址", hint: "账号被上游风控封禁时推送；留空 = 不告警" },
        { path: "alert.format", label: "消息格式", type: "select", options: [
          ["wecom", "企业微信群机器人"], ["feishu", "飞书自定义机器人"], ["json", "原始 JSON"],
        ] },
        { path: "alert.timeout_seconds", label: "投递超时（秒）", type: "number" },
        { path: "alert.repeat_minutes", label: "重复抑制（分钟）", type: "number", hint: "同一账号在该窗口内只推一次" },
      ],
    },
    {
      title: "定时任务",
      group: "ops",
      fields: [
        { path: "schedule.checkin_enabled", label: "开启签到", type: "bool" },
        { path: "schedule.checkin_via_client", label: "签到走客户端领取", type: "bool", hint: "开启后自动切号并驱动官方客户端点「领取积分」（会重启客户端，约 30 秒/号；关闭时只提示去客户端领）" },
      { path: "schedule.checkin_gap_min_seconds", label: "签到间隔下限", type: "number", hint: "两个账号的客户端领取之间至少停多少秒，0 = 不停" },
      { path: "schedule.checkin_gap_max_seconds", label: "签到间隔上限", type: "number", hint: "上限；与下限相同即固定间隔" },
        { path: "schedule.keepalive_enabled", label: "开启保活", type: "bool" },
        { path: "schedule.balance_refresh_enabled", label: "定时刷余额", type: "bool" },
        { path: "schedule.checkin_hours", label: "签到小时", type: "list", hint: "逗号分隔，如 9" },
        { path: "schedule.keepalive_hours", label: "保活小时", type: "list", hint: "默认 0-23 每小时检查一次；间隔必须小于 6h 续期窗口，收窄会漏号" },
        { path: "schedule.concurrency", label: "任务并发", type: "number" },
        { path: "schedule.balance_refresh_minutes", label: "刷余额间隔（分钟）", type: "number" },
        { path: "schedule.new_account_grace_days", label: "新号静默期（天）", type: "number" },
      ],
    },
    {
      title: "会话粘性",
      group: "pool",
      fields: [
        { path: "session_sticky.enabled", label: "启用", type: "bool", restart: true },
        { path: "session_sticky.ttl", label: "绑定有效期", restart: true, hint: "如 30m" },
        { path: "session_sticky.gc_interval", label: "清理间隔", restart: true, hint: "如 5m" },
        // 不加 omitIfEmpty：留空下发 0 才是「回到默认 4096」这条意图本身；
        // 省略这个键会让服务端 merge 保留旧值，等于「清空再保存」不生效。
        { path: "session_sticky.max_bindings", label: "绑定表容量上限", type: "number", restart: true, hint: "绑定表与前缀表共用的上限；0 = 默认 4096，无上限语义" },
        { path: "session_sticky.prefix_affinity", label: "前缀也粘性", type: "bool", restart: true, hint: "同 system 的请求钉在一个号（多号池会退化）" },
      ],
    },
    {
      title: "服务",
      group: "gateway",
      fields: [
        { path: "server.read_timeout", label: "请求读超时", restart: true, hint: "如 300s" },
        { path: "server.min_output_tokens", label: "max_tokens 下限", type: "number", hint: "思考 token 算在额度里，太小会正文回空（实测要 2000+）；负数 = 不抬升" },
      ],
    },
    {
      title: "上游连接与身份",
      group: "upstream",
      fields: [
        { path: "upstream.timeout_seconds", label: "短请求超时（秒）", type: "number", restart: true },
        { path: "upstream.header_timeout_seconds", label: "等响应头超时（秒）", type: "number", restart: true },
        { path: "upstream.idle_timeout_seconds", label: "流内空闲上限（秒）", type: "number", restart: true },
        { path: "upstream.user_agent", label: "User-Agent", restart: true, hint: "空 = 内置" },
        { path: "upstream.client_version", label: "客户端版本", restart: true, hint: "空 = 内置" },
        { path: "upstream.llm_base", label: "LLM 基址", restart: true, hint: "空 = 官方" },
        { path: "upstream.auth_base", label: "认证基址", restart: true, hint: "空 = 官方" },
        { path: "upstream.points_base", label: "积分基址", restart: true, hint: "空 = 官方" },
        { path: "upstream.origin", label: "站点 Origin", restart: true, hint: "空 = 官方" },
      ],
    },
    {
      title: "代理出口",
      group: "upstream",
      fields: [
        { path: "upstream.proxy.enabled", label: "按账号走代理", type: "bool", hint: "每个账号固定一个出口，避免同 IP 批量查积分被风控" },
        { path: "upstream.proxy.template", label: "代理模板", wide: true, hint: "socks5h://user-{account}:pass@host:port；{account} 换成 uid" },
        { path: "upstream.proxy.scope", label: "代理作用域", type: "select", options: [["points", "points（仅积分域，默认）"], ["account", "account（账号级全量，登录除外）"], ["all", "all（含登录域）"]], hint: "points = 只积分域走代理（推荐）；account = 账号级全量、登录直连；all = 全部走，代价是登录身份变成代理出口 IP" },
        { path: "upstream.proxy.egress_ttl_minutes", label: "出口 IP 缓存（分钟）", type: "number" },
        { path: "upstream.proxy.egress_check_url", label: "出口探测地址", hint: "空 = 内置兜底列表" },
        // 出站请求形状：五个纯热更新键（改完下一个请求就生效，不提示重启）。
        // 两个头名是**三态**：null = 未配置（用默认名）/ "" = 这个头一个字节都不发 /
        // 其他 = 换头名。defaultHeader 决定 fieldHTML 怎么把 null 渲染成「生效中的
        // 默认名」，以及提交时怎么折回 null。
        { path: "upstream.session_header", label: "会话 id 头名", defaultHeader: "X-Session-Id", hint: "三态：保持默认值 = 未配置（发 X-Session-Id）；清空 = 完全不发这个头；填别的名字 = 换头名" },
        { path: "upstream.request_header", label: "请求 id 头名", defaultHeader: "X-Request-Id", hint: "三态同上，默认 X-Request-Id；清空 = 不发" },
        { path: "upstream.request_gzip", label: "压缩请求体（gzip）", type: "bool", hint: "默认关：压缩本身是多出来的「非官方客户端」特征；短请求压了也不省" },
        { path: "upstream.request_gzip_min_bytes", label: "gzip 阈值（字节）", type: "number", hint: "请求体小于该值不压缩；默认 1024，<=0 自动归一为 1024" },
        { path: "upstream.reasoning_fallback", label: "正文空时的思考兜底", type: "select", options: [["promote", "promote（思考原文当正文发，默认）"], ["error", "error（直接报错给客户端）"]], hint: "上游偶尔只回思考不回正文；promote 让客户端至少拿到内容，error 让问题显式暴露" },
        // 官方出站形状（Tier A）：对话路径按官方 box-agent 的传输层特征发出。
        // 三个纯热更新键，改完下一个请求就生效——灰度因此不需要重启。
      ],
    },
    {
      title: "官方出站形状",
      group: "upstream",
      fields: [
        { path: "upstream.official_shape", label: "官方出站形状", type: "select", options: [["off", "off（默认，原样发出）"], ["http", "http（对齐官方 26 项头）"], ["full", "full（+ 自写 h1，字节序同官方）"]], hint: "http = 对话路径按官方头集合与值发出；full = 再加自写 HTTP/1.1 传输层，头的大小写与顺序也逐字节对齐；某账号命中 200109 会自动降一级、30 分钟后复位" },
        { path: "upstream.shape_capture", label: "记录出站形状", type: "bool", hint: "把网关实际发出的对话请求头按官方抓包同结构落盘，供 diff_requests.py 比对" },
        { path: "upstream.shape_capture_file", label: "形状落盘路径", wide: true, hint: "默认 ./data/wire/gateway/chat.jsonl" },
        { path: "upstream.shape_capture_body", label: "连正文一起落盘", type: "bool", hint: "默认关：请求正文属用户内容，只有显式取证才开" },
      ],
    },
    {
      title: "登录与导入",
      group: "gateway",
      fields: [
        { path: "login.enabled", label: "允许浏览器授权", type: "bool" },
        { path: "login.app_name", label: "授权页客户端名" },
        { path: "login.callback_base", label: "回调基址", hint: "本机留空；线上填 https://你的域名" },
        { path: "import.client_dirs", label: "额外扫描目录", type: "lines", wide: true, hint: "仅 /panel/api/accounts/scan 接口用；面板已改成上传文件，不再扫服务器目录" },
      ],
    },
    {
      title: "日志与归档",
      group: "ops",
      fields: [
        { path: "logging.request_archive_enabled", label: "记录请求", type: "bool" },
        { path: "logging.request_retention_days", label: "保留天数", type: "number" },
        { path: "logging.request_archive_max_mb", label: "上限（MB）", type: "number" },
        { path: "logging.request_client_info", label: "记录客户端信息", type: "bool" },
        { path: "logging.app_log_enabled", label: "运行日志落盘", type: "bool", restart: true, hint: "写 data/logs/app-YYYY-MM-DD.log；关闭后改完需重启" },
        { path: "logging.app_log_retention_days", label: "日志保留天数", type: "number" },
        { path: "logging.app_log_max_mb", label: "日志上限（MB）", type: "number" },
      ],
    },
    {
      title: "生图通道",
      group: "model",
      fields: [
        // 这一组的默认值都在代码里，配置里没有对应键时表单必须显示「默认的样子」，
        // 否则用户什么都没改、一保存就把生图关掉了（undefined 当 false 是最常见的坑）。
        { path: "images.enabled", label: "开启生图通道", type: "bool", defaultTrue: true, restart: true, hint: "默认开；关掉后 /v1/images/generations 直接拒绝" },
        { path: "images.timeout_seconds", label: "单张超时（秒）", type: "number", restart: true, hint: "实测 49-267s（267s 是 4096x4096 压到 2880 那次），默认 600" },
        // 没有「上游图片模型」：上游一条通道只有一个模型组、model 被忽略，
        // 生图只按端点路由（客户端填什么都出同一张模型的图，见 /v1/models 的别名）。
        {
          path: "images.aliases", label: "图片模型别名", type: "lines", wide: true, omitIfEmpty: true,
          hint: "一行一个，默认 gpt-image-1 / gpt-image-1-mini / gpt-image-2 / gpt-image-2.5 / dall-e-2 / dall-e-3。"
            + "实测上游生图忽略 model，别名只是让客户端能选中；留空 = 用默认表，要彻底禁用请到 JSON 视图写 []",
        },
        {
          path: "images.response_format", label: "默认返回形态", type: "select", restart: true,
          options: [["url", "url（只回链接，默认）"], ["b64_json", "b64_json（只回 base64）"], ["both", "both（链接 + base64）"]],
          hint: "客户端没传 response_format（或传 null/None）时用这个；显式传了以客户端为准",
        },
        {
          path: "images.return_url", label: "提供可访问 url", type: "bool", defaultTrue: true, restart: true,
          hint: "默认开：图落盘/传对象存储并提供 /v1/images/<id>。关掉后只能回 base64，点名要 url 会 400",
        },
        { path: "images.public_base", label: "url 对外基址", restart: true, hint: "线上填 https://你的域名；空 = 按请求 Host 推导" },
        { path: "images.dir", label: "图片落盘目录", restart: true, hint: "空 = state 同目录 images/" },
      ],
    },
    {
      title: "生图安全与限额",
      group: "model",
      fields: [
        {
          path: "images.max_total_mb", label: "图片目录上限（MB）", type: "number", restart: true, omitIfEmpty: true,
          hint: "默认 2048，0 = 不限制。超限按修改时间删最旧的（旧链接会 404）",
        },
        {
          path: "images.generations_accepts_image", label: "generations 也收图", type: "bool", restart: true,
          hint: "默认关：按 OpenAI，/v1/images/generations 只做文生图，带 image 会 400 并指向 /v1/images/edits。"
            + "打开则兼容老用法（有图自动转图生图）",
        },
        {
          path: "images.url_input", label: "接受 URL 垫图", type: "bool", defaultTrue: true, restart: true,
          hint: "默认开：image/mask 可传 http(s) 链接。指向本网关 /v1/images/<id> 的直接读盘、不发网络请求；"
            + "其余地址要过 SSRF 守卫——环回 / 私网 / 链路本地 / 云元数据 / 组播一律拒绝，这道守卫没有开关",
        },
        {
          path: "images.url_fetch_timeout_seconds", label: "URL 垫图下载预算（秒）", type: "number", restart: true, omitIfEmpty: true,
          hint: "一批图共享的总预算，默认 30；单张连接 5s、响应头 10s。只在 url_input 开着时有意义",
        },
        {
          // 这里**不能**用 omitIfEmpty：留空是「取消白名单」这条意图，
          // 不下发就会 merge 回旧白名单，用户删了保存又冒出来。
          // 空数组下发后按集合段整段替换，正好等于「不限域名」。
          path: "images.url_fetch_allow_hosts", label: "图源域名白名单", type: "lines", wide: true,
          hint: "一行一个域名，留空 = 不限域名（只过 IP 守卫）。按标签边界匹配：cdn.example.com 不会放行 evilcdn.example.com",
        },
      ],
    },
    {
      title: "模型映射",
      group: "model",
      fields: [
        { path: "models.hidden", label: "隐藏模型", type: "lines", wide: true, hint: "每行一个模型 id：不列出、点名也拒绝" },
        { path: "models.include_upstream_hidden", label: "列出上游未展示的模型", type: "bool", defaultTrue: true, restart: true, hint: "上游 visible=false 的模型仍可调用（默认模型就在其中）；关掉则 /v1/models 只列它官网展示的" },
        { path: "aliases", label: "别名（通用名=上游 id）", type: "map", wide: true, hint: "每行一条，如 gpt-4o=raccoon-chat-ml-5-5" },
      ],
    },
  ];

  // 字段定义索引：collectConfigForm 需要知道某个 path 的 omitIfEmpty 之类的元信息。
  const CONFIG_FIELDS = (() => {
    const m = {};
    CONFIG_SCHEMA.forEach((sec) => sec.fields.forEach((f) => { m[f.path] = f; }));
    return m;
  })();

  // normalizeStrategy 把历史策略值归一成规范值（契约 D11）。
  //
  // 为什么必须在渲染下拉前做：`<select>` 的选中态靠 `v === value` 匹配 option。
  // 配置里若还是旧面板写过/服务端归一前的值（least_in_flight、weighted、…），
  // 一个 option 都匹配不上，浏览器会把选中态回落到首个 option（round_robin）。
  // 用户只改了别的字段点保存，选号策略就被静默改写——这类「改 A 弄坏 B」
  // 在面板上完全看不见，只能靠渲染前归一堵住。
  function normalizeStrategy(v) {
    const raw = String(v == null ? "" : v).trim();
    switch (raw.toLowerCase()) {
      case "weighted":
      case "random":
        return "weighted_random";
      case "least":
      case "least_in_flight":
        return "least_inflight";
      case "smooth":
      case "swrr":
        return "smooth_weighted";
      case "weighted_priority":
        return "weight_priority";
      default:
        // 已规范的值（含空串）原样返回：空串让 select 落到默认首项是正确的语义。
        return raw;
    }
  }

  // configFieldValue 给某个字段算出「渲染用的值」，只对需要归一的字段动手。
  function configFieldValue(f, cfg) {
    const v = getPath(cfg, f.path);
    if (f.path === "pool.strategy") return normalizeStrategy(v);
    return v;
  }

  function getPath(obj, path) {
    return path.split(".").reduce((o, k) => (o == null ? undefined : o[k]), obj);
  }

  function setPath(obj, path, value) {
    const keys = path.split(".");
    let cur = obj;
    for (let i = 0; i < keys.length - 1; i++) {
      if (typeof cur[keys[i]] !== "object" || cur[keys[i]] === null) cur[keys[i]] = {};
      cur = cur[keys[i]];
    }
    cur[keys[keys.length - 1]] = value;
  }

  function fieldHTML(f, value) {
    const id = "cfg-" + f.path.replace(/\./g, "-");
    const label = `<label class="cfg-label" for="${id}">${esc(f.label)}${f.restart ? ' <span class="tag warn">需重启</span>' : ""}${f.hint ? `<code>${esc(f.path)}</code>` : ""}</label>`;
    const hint = f.hint ? `<span class="hint">${esc(f.hint)}</span>` : "";
    const wide = f.wide ? " wide" : "";
    if (f.type === "bool") {
      // 配置里没这个键时，用 schema 里的默认值决定勾选状态：
      // 一律按 false 渲染会让「默认开」的开关一保存就被关掉。
      const checked = value == null ? !!f.defaultTrue : !!value;
      return `<div class="cfg-row${wide}">${label}<div class="cfg-bool"><input type="checkbox" id="${id}" data-path="${f.path}" data-type="bool" ${checked ? "checked" : ""}></div>${hint}</div>`;
    }
    if (f.type === "select") {
      const opts = f.options.map(([v, t]) => `<option value="${v}" ${v === value ? "selected" : ""}>${esc(t)}</option>`).join("");
      return `<div class="cfg-row${wide}">${label}<select id="${id}" data-path="${f.path}" data-type="text">${opts}</select>${hint}</div>`;
    }
    if (f.type === "number") {
      return `<div class="cfg-row${wide}">${label}<input type="number" id="${id}" data-path="${f.path}" data-type="number" value="${value == null ? "" : esc(String(value))}">${hint}</div>`;
    }
    if (f.type === "list") {
      return `<div class="cfg-row${wide}">${label}<input type="text" id="${id}" data-path="${f.path}" data-type="list" value="${esc((value || []).join(","))}">${hint}</div>`;
    }
    if (f.type === "lines") {
      return `<div class="cfg-row${wide}">${label}<textarea id="${id}" data-path="${f.path}" data-type="lines" spellcheck="false">${esc((value || []).join("\n"))}</textarea>${hint}</div>`;
    }
    if (f.type === "map") {
      const rows = Object.entries(value || {}).map(([k, v]) => k + "=" + v).join("\n");
      return `<div class="cfg-row${wide}">${label}<textarea id="${id}" data-path="${f.path}" data-type="map" spellcheck="false">${esc(rows)}</textarea>${hint}</div>`;
    }
    // 三态头名（*string）：配置里的 null = 「未配置 → 用默认头名」。
    // 直接渲染成空输入框会让运维以为这个头被关掉了，所以渲染出生效中的默认名，
    // 并用 data-wasnil 记住「原本是 null」；提交时由 collectConfigForm 折回 null。
    if (typeof f.defaultHeader === "string") {
      const wasNil = value == null;
      const shown = wasNil ? f.defaultHeader : String(value);
      return `<div class="cfg-row${wide}">${label}<input type="text" id="${id}" data-path="${f.path}" data-type="text" data-wasnil="${wasNil ? "1" : "0"}" value="${esc(shown)}">${hint}</div>`;
    }
    return `<div class="cfg-row${wide}">${label}<input type="${f.type === "password" ? "password" : "text"}" id="${id}" data-path="${f.path}" data-type="text" value="${value == null ? "" : esc(String(value))}">${hint}</div>`;
  }

  // 配置页按功能分块：十几节平铺时「上游」二十多项一坨，翻起来很费劲。
  // 每节在 CONFIG_SCHEMA 上带 group，这里只定义组的顺序与文案（没登记的节兜底 gateway）。
  const CFG_GROUPS = [
    { id: "gateway", title: "服务与访问", desc: "监听地址、鉴权、读超时、浏览器授权与导入目录" },
    { id: "pool", title: "账号池与调度", desc: "选号策略、在途上限、熔断与降权、冷却、会话粘性" },
    { id: "upstream", title: "上游与出站", desc: "上游地址与超时、出站身份、代理出口、官方出站形状" },
    { id: "model", title: "模型与生图", desc: "默认模型与别名、生图通道与限额" },
    { id: "ops", title: "定时任务与归档", desc: "签到 / 保活 / 刷余额、请求归档" },
  ];

  // 折叠状态按组记进 localStorage：字段多是常态，收起暂时不看的大块比滚动更省事。
  function cfgCollapsedGroups() {
    try {
      const v = JSON.parse(localStorage.getItem("xhx.cfg.groups") || "[]");
      return Array.isArray(v) ? v : [];
    } catch (e) { return []; }
  }
  function saveCfgCollapsed(list) {
    try { localStorage.setItem("xhx.cfg.groups", JSON.stringify(list)); } catch (e) { /* 隐私模式下存不了，忽略 */ }
  }

  // 覆盖式 onclick：renderConfigForm 会反复重绘，addEventListener 会越绑越多。
  function bindConfigNav() {
    const form = $("#config-form");
    if (!form) return;
    form.onclick = (ev) => {
      const chip = ev.target.closest("[data-goto]");
      if (chip) {
        const id = chip.dataset.goto;
        const grp = $("#cfg-group-" + id);
        if (!grp) return;
        grp.classList.remove("collapsed");
        saveCfgCollapsed(cfgCollapsedGroups().filter((x) => x !== id));
        grp.scrollIntoView({ behavior: "smooth", block: "start" });
        grp.classList.add("cfg-flash");
        setTimeout(() => grp.classList.remove("cfg-flash"), 1200);
        return;
      }
      const head = ev.target.closest("[data-group-toggle]");
      if (!head) return;
      const id = head.dataset.groupToggle;
      const grp = $("#cfg-group-" + id);
      if (!grp) return;
      const collapsed = grp.classList.toggle("collapsed");
      const list = cfgCollapsedGroups().filter((x) => x !== id);
      if (collapsed) list.push(id);
      saveCfgCollapsed(list);
    };
  }

  function renderConfigForm() {
    const cfg = (state.config && state.config.config) || {};
    const collapsed = cfgCollapsedGroups();
    const grouped = CFG_GROUPS
      .map((g) => ({ group: g, sections: CONFIG_SCHEMA.filter((s) => (s.group || "gateway") === g.id) }))
      .filter((x) => x.sections.length > 0);
    const nav = `<nav class="cfg-nav">${grouped.map((x) =>
      `<button type="button" class="cfg-chip" data-goto="${x.group.id}">${esc(x.group.title)}</button>`).join("")}</nav>`;
    const body = grouped.map(({ group, sections }) => {
      const count = sections.reduce((n, s) => n + s.fields.length, 0);
      const isCollapsed = collapsed.indexOf(group.id) >= 0;
      const inner = sections.map((sec) => `
          <div class="cfg-section">
            <h4>${esc(sec.title)}</h4>
            <div class="cfg-grid">${sec.fields.map((f) => fieldHTML(f, configFieldValue(f, cfg))).join("")}</div>
          </div>`).join("");
      return `<section class="cfg-group${isCollapsed ? " collapsed" : ""}" id="cfg-group-${group.id}">
        <header class="cfg-group-head" data-group-toggle="${group.id}">
          <div class="cfg-group-title"><h3>${esc(group.title)}</h3><span class="cfg-group-desc">${esc(group.desc || "")}</span></div>
          <span class="cfg-group-meta"><span class="cfg-count">${count} 项</span><span class="cfg-caret">▾</span></span>
        </header>
        <div class="cfg-group-body">${inner}</div>
      </section>`;
    }).join("");
    $("#config-form").innerHTML = nav + body;
    bindConfigNav();
  }

  // collectConfigForm 只收集表单里出现的键——服务端会 merge，没列出来的保持原样。
  function collectConfigForm() {
    const out = {};
    $$("#config-form [data-path]").forEach((el) => {
      const path = el.dataset.path;
      const type = el.dataset.type;
      let v;
      if (type === "bool") v = el.checked;
      else if (type === "number") {
        // omitIfEmpty 的数字字段：留空表示「用默认值」，不能当成 0 下发。
        // max_total_mb 的 0 是「不限制」，空值当 0 会静默取消上限。
        if (el.value === "" && CONFIG_FIELDS[path] && CONFIG_FIELDS[path].omitIfEmpty) return;
        v = el.value === "" ? 0 : Number(el.value);
      }
      else if (type === "list") {
        v = el.value.split(",").map((x) => x.trim()).filter(Boolean).map((x) => (isNaN(Number(x)) ? x : Number(x)));
      } else if (type === "lines") {
        v = el.value.split("\n").map((x) => x.trim()).filter(Boolean);
      } else if (type === "map") {
        v = {};
        el.value.split("\n").forEach((line) => {
          const i = line.indexOf("=");
          if (i > 0) v[line.slice(0, i).trim()] = line.slice(i + 1).trim();
        });
      } else if (CONFIG_FIELDS[path] && typeof CONFIG_FIELDS[path].defaultHeader === "string") {
        // 三态回写：值 == 默认名 ⇒ 提交 null（未配置）；清空 ⇒ 提交 ""（这个头不发）；
        // 其他 ⇒ 提交原值（换头名）。"" 与 null 在服务端是两种语义（关掉 vs 未配置），
        // 合并任意一边都会让「关停」或「回默认」永久失效。
        //
        // 判据只看「值是否等于默认名」，不看 data-wasnil：显式存成默认名的旧配置
        // 与未配置在语义上等价（发的就是同一个头），只认 wasnil 会让它们永久
        // 停在「显式」状态，默认名将来一改就跟着漂；data-wasnil 只留给渲染提示用。
        const def = CONFIG_FIELDS[path].defaultHeader;
        const t = el.value.trim();
        v = t === "" ? "" : t === def ? null : el.value;
      } else v = el.value;
      // omitIfEmpty：留空时**不下发**这个键，让服务端 merge 后保留原有值/默认值。
      // 否则空数组会把「默认别名表」硬覆盖成 []，等于静默关掉功能。
      if ((type === "list" || type === "lines") && Array.isArray(v) && v.length === 0
        && CONFIG_FIELDS[path] && CONFIG_FIELDS[path].omitIfEmpty) {
        return;
      }
      setPath(out, path, v);
    });
    return out;
  }

  function deepMerge(base, patch) {
    const out = JSON.parse(JSON.stringify(base || {}));
    for (const [k, v] of Object.entries(patch || {})) {
      if (v && typeof v === "object" && !Array.isArray(v) && out[k] && typeof out[k] === "object" && !Array.isArray(out[k])) {
        out[k] = deepMerge(out[k], v);
      } else {
        out[k] = v;
      }
    }
    return out;
  }

  function switchConfigView(view) {
    const editor = $("#config-editor");
    if (view === state.configView) return;
    if (view === "json") {
      // 表单 → JSON：把表单值合进当前配置，方便在 JSON 里接着改高级键。
      const merged = deepMerge((state.config && state.config.config) || {}, collectConfigForm());
      editor.value = JSON.stringify(merged, null, 2);
      editor.hidden = false;
      $("#config-form").hidden = true;
    } else {
      let parsed;
      try {
        parsed = JSON.parse(editor.value);
      } catch (e) {
        toast("JSON 语法错误，先修好再切回表单", "bad");
        return;
      }
      state.config = Object.assign({}, state.config, { config: parsed });
      renderConfigForm();
      editor.hidden = true;
      $("#config-form").hidden = false;
    }
    state.configView = view;
    $$("#config-view .seg-btn").forEach((b) => b.classList.toggle("active", b.dataset.view === view));
  }

  $("#config-view").addEventListener("click", (e) => {
    const btn = e.target.closest(".seg-btn");
    if (btn) switchConfigView(btn.dataset.view);
  });

  // ---------------------------------------------------------------------
  // 渲染：请求

  // C2PA 签名者标签：同一个模型名在上游会在 Azure/OpenAI 之间漂移
  // （raccoon-image-gen 是 LiteLLM model group）。面板上直接暴露「这次落到谁」，
  // 否则只能事后扫图猜分布。空值代表这次响应没有凭证，与「未知」不是一回事。
  function c2paTag(s) {
    if (!s) return `<span class="muted" title="这次响应没有 C2PA 溯源凭证">—</span>`;
    if (s === "mixed") return `<span class="tag warn" title="同一次响应里多张图来自不同后端">mixed</span>`;
    const short = s.includes("OpenAI") ? "OpenAI" : s.includes("Microsoft") ? "Azure" : s;
    return `<span class="tag ${short === "OpenAI" ? "blue" : ""}" title="${esc(s)}">${esc(short)}</span>`;
  }

  function renderRequests() {
    const d = state.requests;
    if (!d) return;
    const m = d.metrics || {};
    const cards = [
      { label: "请求总数", value: fmtNum(m.total || 0) },
      { label: "成功", value: fmtNum(m.success || 0), cls: "ok" },
      { label: "失败", value: fmtNum(m.failure || 0), cls: m.failure ? "bad" : "" },
      { label: "P50", value: fmtDur(m.latency_p50_ms) },
      { label: "P95", value: fmtDur(m.latency_p95_ms) },
      { label: "在途", value: m.in_flight || 0, cls: "accent" },
    ];
    $("#req-cards").innerHTML = cards.map((c) => `
      <div class="card ${c.cls || ""}"><div class="label">${esc(c.label)}</div>
      <div class="value">${esc(c.value)}</div></div>`).join("");

    const tbody = $("#requests-table tbody");
    const events = d.events || [];
    if (!events.length) {
      tbody.innerHTML = `<tr><td colspan="11" class="muted" style="padding:22px;text-align:center">还没有请求记录</td></tr>`;
      return;
    }
    tbody.innerHTML = events.map((e) => {
      const statusCls = e.status >= 400 || e.error_kind ? "bad" : "ok";
      const proto = { chat: "OpenAI", messages: "Anthropic", responses: "Responses", images: "生图" }[e.protocol] || e.protocol || "-";
      // 上游没回 usage 时三个 token 都是 0，但那是「没记账」不是「没消耗」。
      // 显示 0 会被读成后者，还会把总量和均值一起拉低，所以单独标成 ?。
      const tokens = e.usage_missing
        ? `<span class="muted" title="上游未返回 usage，这一条的用量未知">?</span>`
        : fmtNum(e.total_tokens || e.total || 0);
      // 积分同样是估算值（未命中缓存的输入 + 输出 → token × 模型倍率，有每请求
      // 下限）：上游只给账号级账单，不给逐请求扣分。缓存命中的 prompt 不计费，
      // 所以这里不能用上面的 total_tokens 直接乘。上游没回 usage 时显示 ? 而不是 0。
      const credits = e.usage_missing
        ? `<span class="muted" title="上游未返回 usage，无法估算积分">?</span>`
        : (e.credits_estimate_version >= 2
          ? `<span title="按「未命中缓存的输入 + 输出」× 模型倍率估算的积分，非上游真实扣费；对账请看账号级今日消耗与上游流水">≈${fmtNum(e.credits || 0)}</span>`
          // 旧记录当时按 total_tokens 直乘（含缓存命中），数值已作废；无法回溯每条
          // 的 cached_tokens，所以不展示旧数字，避免把「≈23」误当成真实扣费。
          : (e.credits > 0
            ? `<span class="muted" title="旧口径估算（按总 token 含缓存命中），已作废；新请求按未命中缓存计算">旧口径</span>`
            : `≈0`));
      return `<tr>
        <td class="nowrap">${fmtTime(e.time)}</td>
        <td><span class="tag blue">${esc(proto)}</span></td>
        <td class="mono">${esc(e.model || "-")}</td>
        <td>${esc(e.account || e.uid || "-")}</td>
        <td><span class="tag ${statusCls}">${e.status}</span></td>
        <td class="num">${fmtDur(e.duration_ms)}</td>
        <td class="num">${fmtDur(e.ttfb_ms)}</td>
        <td class="num">${tokens}</td>
        <td class="num">${credits}</td>
        <td>${c2paTag(e.c2pa_signer)}</td>
        <td>${e.error_kind ? `<span class="err-text" title="${esc(e.error || "")}">${esc(e.error_kind)}</span>` : (e.stream ? `<span class="tag">流式</span>` : "")}</td>
      </tr>`;
    }).join("");
  }

  // ---------------------------------------------------------------------
  // 渲染：用量

  function renderUsage() {
    const d = state.usage || {};
    const life = d.lifetime || {};
    const kv = [
      ["请求总数", fmtNum(life.requests || 0)],
      ["失败", fmtNum(life.failures || 0)],
      ["输入 tokens", fmtNum(life.prompt_tokens || 0)],
      ["输出 tokens", fmtNum(life.completion_tokens || 0)],
      ["总 tokens", fmtNum(life.total_tokens || 0)],
    ];
    $("#usage-total").innerHTML = kv.map(([k, v]) =>
      `<div class="kv"><span class="k">${esc(k)}</span><span class="v">${esc(v)}</span></div>`).join("");

    const accounts = d.accounts || [];
    $("#usage-accounts tbody").innerHTML = accounts.length ? accounts.map((a) => `<tr>
      <td>${esc(a.account || a.uid)}</td>
      <td class="num">${fmtNum(a.requests)}</td>
      <td class="num">${fmtNum(a.failures)}</td>
      <td class="num">${fmtNum(a.prompt_tokens)}</td>
      <td class="num">${fmtNum(a.completion_tokens)}</td>
      <td class="nowrap">${fmtTime(a.last_used)}</td>
    </tr>`).join("") : `<tr><td colspan="6" class="muted" style="padding:18px;text-align:center">暂无数据</td></tr>`;

    const days = (d.days || []).slice().reverse();
    $("#usage-days tbody").innerHTML = days.length ? days.map((x) => `<tr>
      <td class="mono">${esc(x.date)}</td>
      <td class="num">${fmtNum(x.requests)}</td>
      <td class="num">${fmtNum(x.failures)}</td>
      <td class="num">${fmtNum(x.prompt_tokens)}</td>
      <td class="num">${fmtNum(x.completion_tokens)}</td>
    </tr>`).join("") : `<tr><td colspan="5" class="muted" style="padding:18px;text-align:center">暂无数据</td></tr>`;

    // 每日积分：按日期倒序、日期内按账号名。净增为正（绿）说明这个号在「赚钱」，
    // 为负说明在净消耗——权重倍率就是按这个值分档的。
    const daily = ((state.daily && state.daily.daily) || []).slice().reverse();
    $("#usage-credits tbody").innerHTML = daily.length ? daily.map((x) => {
      // 后端只给 income / credits（净增 = 入账 - 消耗）；不在 JSON 里塞一个
      // 冗余的 net 字段，口径只有一处算法。
      const net = (x.income || 0) - (x.credits || 0);
      const cls = net > 0 ? "ok" : net < 0 ? "bad" : "";
      return `<tr>
        <td class="mono">${esc(x.date)}</td>
        <td>${esc(x.account || x.uid)}</td>
        <td class="num">${fmtNum(x.requests)}</td>
        <td class="num">${fmtNum(x.credits)}</td>
        <td class="num">${fmtNum(x.income)}</td>
        <td class="num ${cls}">${net > 0 ? "+" : ""}${fmtNum(net)}</td>
      </tr>`;
    }).join("") : `<tr><td colspan="6" class="muted" style="padding:18px;text-align:center">暂无数据</td></tr>`;

    // 权重计划已移除：选号不再按「今日净增积分」加权（2026-12-08 起改为
    // 到期积分紧迫度加成，见 pool.due_weight_*），面板上不再有可调阈值。
  }

  // ---------------------------------------------------------------------
  // 渲染：日志

  function renderLogs() {
    const box = $("#logbox");
    const atBottom = box.scrollTop + box.clientHeight >= box.scrollHeight - 40;
    box.innerHTML = state.logs.map((l) =>
      `<div><span class="lt">${esc(l.time)}</span>${esc(l.text)}</div>`).join("");
    if (atBottom) box.scrollTop = box.scrollHeight;
  }

  // ---------------------------------------------------------------------
  // 事件：标签页

  // 顶栏标题与副标题：切页时换掉，side nav 只给一个词，顶栏说清「现在在哪」。
  const TAB_TITLES = {
    accounts: ["账号池", "账号健康度、积分与调度"],
    models: ["模型", "上游目录、别名与单价"],
    requests: ["请求", "最近 100 条请求与耗时"],
    points: ["积分", "发放制额度：每日 300 与三笔一次性奖励"],
    usage: ["用量", "按账号 / 按日累计"],
    logs: ["运行日志", "进程实时输出"],
    config: ["配置", "热改字段与 JSON 全量编辑"],
  };

  // activateTab 切换标签并加载该页数据。#models 这类 hash 可直接定位（方便
  // 分享「去看配置」这种链接，也让无头截图能逐页验证）。
  async function activateTab(tab, updateHash) {
    const btn = $(`.tab[data-tab="${tab}"]`);
    if (!btn) tab = "accounts";
    state.tab = tab;
    $$(".tab").forEach((t) => t.classList.toggle("active", t.dataset.tab === tab));
    $$(".pane").forEach((p) => p.classList.toggle("active", p.id === "pane-" + tab));
    const meta = TAB_TITLES[tab] || ["控制台", ""];
    const ttl = $("#ttl");
    if (ttl) ttl.textContent = meta[0];
    const sub = $("#subMeta");
    // 账号页的副标题由 renderCards 写实时数据；其他页写静态说明。
    if (sub && tab !== "accounts") sub.textContent = meta[1];
    if (updateHash && location.hash.slice(1) !== tab) {
      history.replaceState(null, "", "#" + tab);
    }
    setNav(false); // 手机端：点完导航就收起抽屉
    try {
      if (tab === "models") await loadModels();
      if (tab === "requests") await loadRequests();
      if (tab === "points") await loadPoints();
      if (tab === "usage") await loadUsage();
      if (tab === "logs") await loadLogs();
      if (tab === "config") await loadConfig();
      if (tab === "accounts") await loadOverview();
    } catch (e2) {
      console.error("[panel] tab=" + tab + " failed:", e2 && e2.stack || e2);
      if (e2.message !== "unauthorized") toast(e2.message, "bad");
    }
  }

  $("#tabs").addEventListener("click", (e) => {
    const btn = e.target.closest(".tab");
    if (!btn) return;
    e.preventDefault();
    activateTab(btn.dataset.tab, true);
  });

  window.addEventListener("hashchange", () => {
    const tab = location.hash.slice(1);
    if (tab && tab !== state.tab) activateTab(tab, false);
  });

  // ---------------------------------------------------------------------
  // 事件：账号表工具栏（搜索 / 筛选 / 排序 / 分页）
  //
  // 全部只改 state.accView 再重绘，不发请求。改任何一项都把页码重置到 1：
  // 否则在「第 3 页」改筛选会落到一个可能已经不存在的位置。

  function setAccFilter(patch) {
    Object.assign(state.accView, patch);
    if (!("page" in patch)) state.accView.page = 1;
    renderAccounts();
  }

  let accQTimer = null;
  $("#accQ").addEventListener("input", (e) => {
    const val = e.target.value;
    const box = $("#accSearch");
    if (box) box.classList.toggle("has-q", !!val);
    // 90ms 防抖：账号列表只有几十行，但每敲一个字符重绘一次没必要。
    clearTimeout(accQTimer);
    accQTimer = setTimeout(() => setAccFilter({ q: val.trim() }), 90);
  });

  $("#accQClear").addEventListener("click", () => {
    const q = $("#accQ");
    q.value = "";
    q.dispatchEvent(new Event("input"));
    q.focus();
  });

  function onStatusChip(e) {
    const chip = e.target.closest("[data-status]");
    if (!chip) return;
    setAccFilter({ status: chip.dataset.status });
  }
  $("#accStatusChips").addEventListener("click", onStatusChip);
  // 异常汇总条里的「查看禁用 N」也是同一套 data-status，直接复用。
  $("#alertChips").addEventListener("click", onStatusChip);

  // 分组条：点组名=只看这一组；点后面的小开关=整组开关调度。
  $("#accGroupBar").addEventListener("click", async (e) => {
    const pick = e.target.closest("[data-group-pick]");
    if (pick) {
      setAccFilter({ group: pick.dataset.groupPick });
      return;
    }
    const tgl = e.target.closest("[data-group-toggle]");
    if (tgl) {
      const name = tgl.dataset.groupToggle;
      const currentlyOff = tgl.dataset.disabled === "1";
      const disabling = !currentlyOff;
      if (disabling && !confirm(`关闭分组「${name}」内全部账号的调度？\n\n账号与凭证都会保留，只是不再参与选号；组内账号仍会签到、续期。`)) return;
      tgl.disabled = true;
      try {
        const r = await api("/panel/api/accounts/groups/toggle", {
          method: "POST", body: { name, disabled: disabling },
        });
        const missed = (r.total || 0) - (r.applied || 0);
        toast(`${disabling ? "已关闭" : "已开启"}「${name}」${r.applied || 0}/${r.total || 0} 个账号的调度`
          + (missed > 0 ? `（${missed} 个未生效）` : ""), missed > 0 ? "warn" : "ok");
        await refreshGroups();
      } catch (err) {
        if (err.message !== "unauthorized") toast(err.message, "bad");
      } finally {
        tgl.disabled = false;
      }
      return;
    }
    if (!e.target.closest("#accGroupNew, #accGroupRename, #accGroupDel")) return;
    try {
      if (e.target.closest("#accGroupNew")) {
        const raw = prompt("新建分组名（最多 24 字）：");
        if (raw === null) return;
        const r = await api("/panel/api/accounts/groups/create", { method: "POST", body: { name: raw } });
        await refreshGroups(r.name);
        toast(`已新建分组「${r.name}」`, "ok");
      } else if (e.target.closest("#accGroupRename")) {
        const cur = state.accView.group;
        if (!cur || cur === "all" || cur === "none") return;
        const raw = prompt(`把分组「${cur}」改名为：`, cur);
        if (raw === null) return;
        const r = await api("/panel/api/accounts/groups/rename", {
          method: "POST", body: { name: cur, new_name: raw },
        });
        await refreshGroups(r.name);
        toast(`分组已改名为「${r.name}」`, "ok");
      } else {
        const cur = state.accView.group;
        if (!cur || cur === "all" || cur === "none") return;
        if (!confirm(`删除分组「${cur}」？组内账号会回到「未分组」，账号本身不会被删除。`)) return;
        await api("/panel/api/accounts/groups/delete", { method: "POST", body: { name: cur } });
        await refreshGroups("all");
        toast(`已删除分组「${cur}」`, "ok");
      }
    } catch (err) {
      if (err.message !== "unauthorized") toast(err.message, "bad");
    }
  });

  $("#accSort").addEventListener("change", (e) => setAccFilter({ sort: e.target.value }));
  $("#accSize").addEventListener("change", (e) => setAccFilter({ size: Number(e.target.value) || 0 }));
  $("#accPrev").addEventListener("click", () => {
    if (state.accView.page > 1) { state.accView.page--; renderAccounts(); }
  });
  $("#accNext").addEventListener("click", () => {
    state.accView.page++;
    renderAccounts();
  });

  // 「清除筛选」按钮长在空态文案里（动态生成），只能走文档级委托。
  document.addEventListener("click", (e) => {
    if (!e.target.closest("#accClearFilter")) return;
    const q = $("#accQ");
    if (q) q.value = "";
    const box = $("#accSearch");
    if (box) box.classList.remove("has-q");
    setAccFilter({ q: "", status: "all", group: "all" });
  });

  // ---------------------------------------------------------------------
  // 事件：主题 / 手机端抽屉

  $("#btnTheme").addEventListener("click", () => {
    const next = THEME_ORDER[(THEME_ORDER.indexOf(themePref()) + 1) % THEME_ORDER.length];
    localStorage.setItem(THEME_KEY, next);
    applyTheme();
    toast("主题：" + THEME_LABEL[next], "ok");
  });

  // 跟随系统时，系统切换（macOS 日落变深色）要立刻生效；手动选定则忽略。
  const mqLight = matchMedia("(prefers-color-scheme: light)");
  if (mqLight.addEventListener) {
    mqLight.addEventListener("change", () => {
      if (themePref() === "auto") applyTheme();
    });
  }

  $("#navBtn").addEventListener("click", () => {
    const drawer = $("#navDrawer");
    setNav(!(drawer && drawer.classList.contains("open")));
  });
  $("#navVeil").addEventListener("click", () => setNav(false));
  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape") setNav(false);
  });

  // ---------------------------------------------------------------------
  // 事件：账号操作

  // 勾选走 change（checkbox 不触发 click 委托里的 data-act 分支）。
  $("#accounts-table").addEventListener("change", (e) => {
    const box = e.target.closest(".acc-chk");
    if (!box) return;
    if (box.checked) state.accSel.add(box.dataset.uid);
    else state.accSel.delete(box.dataset.uid);
    renderBatchBar();
  });

  $("#accCheckAll").addEventListener("change", (e) => {
    const on = e.currentTarget.checked;
    for (const uid of state.accPageUIDs || []) {
      if (on) state.accSel.add(uid);
      else state.accSel.delete(uid);
    }
    // 逐行改 checked 而不是整表重绘：重绘会丢滚动位置和 hover。
    $$("#accounts-table .acc-chk").forEach((box) => { box.checked = on; });
    renderBatchBar();
  });

  $("#accSelClear").addEventListener("click", () => {
    state.accSel.clear();
    $$("#accounts-table .acc-chk").forEach((box) => { box.checked = false; });
    renderBatchBar();
  });

  $("#accBatchBar").addEventListener("click", (e) => {
    const btn = e.target.closest("button[data-batch]");
    if (btn) runBatch(btn.dataset.batch);
  });

  $("#accBatchGroup").addEventListener("change", async (e) => {
    const value = e.target.value;
    if (!value) return;
    await runBatch("group", { group: value === "__none__" ? "" : value });
    e.target.value = "";
  });

  $("#accounts-table").addEventListener("click", async (e) => {
    const btn = e.target.closest("button[data-act]");
    if (!btn) return;
    const uid = btn.dataset.uid;
    const act = btn.dataset.act;
    if (act === "remove" && !confirm(`确定移除账号 ${uid}？凭证会备份到 auths/removed/`)) return;
    btn.disabled = true;
    try {
      if (act === "checkin") {
        // 每日 300 分只能在官方客户端里点「领取积分」领（验证码票据只能由客户端
        // 渲染进程内的 SDK 签发），所以这个按钮 = 先查今天领没领，没领就切号 +
        // 重启客户端 + 代点。会重启客户端，先确认一次。
        const acc = ((state.overview && state.overview.accounts) || []).find(
          (x) => String(x.uid) === String(uid));
        const who = (acc && (acc.phone || acc.nickname)) || uid;
        // 不弹确认框：这个按钮的副作用（替换客户端登录 + 重启）已写在账号页说明
        // 和文档里，每点一次都问会让人以为按钮没生效（2026-12-11 用户要求）。
        toast("正在检查并领取，请勿操作客户端…", "warn");
        const r = await api(`/panel/api/accounts/${encodeURIComponent(uid)}/checkin`, { method: "POST" });
        const kind = r.status === "failed" ? "bad" : (r.status === "claimed" || r.status === "already") ? "ok" : "warn";
        toast(`签到：${r.status} — ${r.message || r.detail || ""}`, kind);
        await loadOverview();
      } else if (act === "weight") {
        // 手写权重：1 = 不干预（默认）；范围见后端 MinManualWeight/MaxManualWeight。
        // prompt 而不是自建弹窗：这是一次性输入一个数字，多一个 modal 就多一份
        // 焦点管理 / Esc 关闭 / 移动端兼容的维护成本。
        const cur = Number(btn.dataset.weight || 1);
        const raw = prompt(`手写权重（0.1 - 10，1 = 不干预）：\n账号 ${uid}`, String(cur));
        if (raw === null) return;
        const w = Number(raw);
        if (!isFinite(w) || w <= 0) {
          toast("权重必须是大于 0 的数字", "bad");
          return;
        }
        const r = await api(`/panel/api/accounts/${encodeURIComponent(uid)}/weight`, {
          method: "POST", body: { weight: w },
        });
        toast(`权重已设为 ${r.weight}（最终权重见「权重」列）`, "ok");
      } else if (act === "ord-up" || act === "ord-down") {
        await api("/panel/api/accounts/order/move", {
          method: "POST", body: { uid, delta: act === "ord-up" ? -1 : 1 },
        });
        // 上移/下移只在自定义顺序下出现；切过去是为了让用户立刻看到效果。
        setAccFilter({ sort: "custom" });
      } else if (act === "toggle-sched") {
        // 开关当前状态就是 aria-checked：开着 → 点它是「关掉调度」。
        const on = btn.getAttribute("aria-checked") === "true";
        await api(`/panel/api/accounts/${encodeURIComponent(uid)}/${on ? "disable" : "enable"}`, { method: "POST" });
        toast(on ? "已关闭调度（账号保留，不再参与选号）" : "已开启调度", "ok");
      } else if (act === "group") {
        // 分组名走 prompt：一次输入一个短名字，为它单独做弹窗不划算。
        // 输入新名字时先建组再归属，避免「必须先建组再回来设置」的两步操作。
        const groups = accGroupList();
        const cur = btn.dataset.group || "";
        const raw = prompt(`设置 ${uid} 的分组（留空 = 移出分组）\n`
          + (groups.length ? `现有分组：${groups.join(" / ")}` : "还没有分组，输入新名字会自动创建"), cur);
        if (raw === null) return;
        const name = raw.trim();
        if (name && !groups.includes(name)) {
          await api("/panel/api/accounts/groups/create", { method: "POST", body: { name } });
        }
        await api(`/panel/api/accounts/${encodeURIComponent(uid)}/group`, {
          method: "POST", body: { group: name },
        });
        await loadOverview();
        toast(name ? `已加入分组「${name}」` : "已移出分组", "ok");
      } else if (act === "note") {
        // 备注走 prompt 而不是行内编辑：它一天改不了几次，行内输入框会长期
        // 占着第二行的位置，还容易被误触。
        const cur = btn.getAttribute("data-note") || "";
        const note = prompt(`给 ${uid} 设置备注（最多 40 字，留空清除）`, cur);
        if (note === null) return; // 取消
        await api(`/panel/api/accounts/${encodeURIComponent(uid)}/note`, {
          method: "POST",
          body: { note: note.trim() },
        });
        await loadOverview();
        toast(note.trim() ? "备注已保存" : "备注已清除", "ok");
      } else if (act === "login-client") {
        // 会挤掉客户端当前登录，必须先确认：这是唯一会动客户端状态的按钮。
        // 注意：这里只有 uid（data-uid），账号对象要从 overview 里查——直接写 a.xxx
        // 会抛 "a is not defined"（2026-12-09 现场踩到，OCR 截图报的就是这句）。
        const acc = ((state.overview && state.overview.accounts) || []).find(
          (x) => String(x.uid) === String(uid));
        const who = (acc && (acc.phone || acc.nickname)) || uid;
        if (!confirm(`把 ${who} 的凭证写进官方客户端并重启客户端？\n\n` +
          `· 客户端当前登录会被替换（原 auth.json 会备份）\n` +
          `· 客户端会重启一次，约 10 秒后可用\n` +
          `· 切换后可在客户端里点「领取积分」领当日 300`)) return;
        toast("正在推送凭证并重启客户端…", "warn");
        const r = await api(`/panel/api/accounts/${encodeURIComponent(uid)}/login-client`, { method: "POST" });
        toast(`已推送 ${who}${r.killed ? `（关闭了 ${r.killed} 个客户端进程）` : ""}${r.note ? " · " + r.note : ""}`, r.restarted === false ? "warn" : "ok");
      } else if (act === "refresh") {
        // 手动续期不看临期窗口：有独立 refresh_token 的号点一次就向上游换票；
        // 账号密码登录的号点一次就用保存的账号密码重新登录换新票。
        // 不可续期的号后端直接回 400 并由全局错误提示展示原因，走不到成功分支。
        toast("正在续期凭证…", "warn");
        const r = await api(`/panel/api/accounts/${encodeURIComponent(uid)}/refresh`, { method: "POST" });
        // 续期后有效期、续期时间都变了，重拉 overview 让行重绘，否则要等下一轮轮询才看到。
        await loadOverview();
        const exp = r.expires_at ? fmtStamp(Number(r.expires_at)) : "未知";
        toast(r.method === "password"
          ? `已用账号密码重新登录 · 有效期至 ${exp}`
          : `凭证已续期 · 有效期至 ${exp}`, "ok");
      } else if (act === "profile") {
        const r = await api(`/panel/api/accounts/${encodeURIComponent(uid)}/profile`, { method: "POST" });
        // 手机号补齐后签名会变，重拉一次 overview 让行自己重绘。
        await loadOverview();
        toast(r.phone ? `资料已刷新：手机号 ${r.phone}` : "资料已刷新（上游没给手机号）", "ok");
      } else if (act === "test") {
        // 让用户指定模型：同一个号可能对某个模型可用、对另一个被限流；
        // 留空就用面板默认模型，并记住上次输入（下次点开就是它）。
        // 不弹输入框：用户要的是「点一下就知道通不通」，每次问模型多一步
        // （2026-12-11）。仍然沿用旧版输入框里记住的模型，没有就用默认模型。
        const def = (state.overview && state.overview.default_model) || "";
        const model = localStorage.getItem("xhx-test-model") || def;
        // 先报一声再探：一次对话平常几秒，思考型模型首字曾到 17 秒，中间没有
        // 反馈的话用户会以为按钮没响应、反复点。
        toast(`正在用 ${model || "(默认)"} 探测 ${uid} …`, "warn");
        const r = await api(`/panel/api/accounts/${encodeURIComponent(uid)}/test`, {
          method: "POST", body: JSON.stringify({ model }),
        });
        // 五档分别配色：ok 绿、dead 红、其余黄。把 unknown 也标红会让人去重新
        // 登录一个只是没测准的号。
        const kind = r.state === "ok" ? "ok" : r.state === "dead" ? "bad" : "warn";
        const label = {
          ok: "模型调用正常", dead: "凭证失效（需重新登录）", limited: "账号被限流或封禁",
          rejected: "上游拒绝该请求（模型名或参数不对）", unknown: "没测准",
        }[r.state] || r.state;
        let extra = `${r.latency_ms}ms`;
        if (r.state === "ok") {
          extra += ` · 首帧 ${r.first_token_ms || 0}ms · ${r.model || model}`;
          if (r.reply) extra += ` · “${r.reply.replace(/\n/g, " ")}”`;
        } else if (r.message) {
          extra += " · " + r.message;
        }
        toast(`测连通：${label}（${extra}）`, kind);
      } else if (act === "remove") {
        await api(`/panel/api/accounts/${encodeURIComponent(uid)}/remove`, { method: "POST" });
        toast("已移除", "ok");
      } else {
        await api(`/panel/api/accounts/${encodeURIComponent(uid)}/${act}`, { method: "POST" });
        toast("已执行", "ok");
      }
      await loadOverview();
    } catch (err) {
      if (err.message !== "unauthorized") toast(err.message, "bad");
    } finally {
      btn.disabled = false;
    }
  });

  // 批量任务
  $$("[data-action]").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const action = btn.dataset.action;
      const names = { checkin_all: "全部签到", keepalive_all: "保活续期", balance_all: "刷新余额", bind_device_all: "补绑可信设备" };
      if (!confirm(`执行「${names[action] || action}」？账号多时可能需要一两分钟。`)) return;
      btn.disabled = true;
      const old = btn.textContent;
      btn.textContent = "执行中…";
      try {
        // 补绑设备的返回是 {ok, results[]}，没有 skipped/failed 计数，
        // 单独走一条分支，免得把「跳过 0 / 失败 0」当成什么都没做。
        if (action === "bind_device_all") {
          const r = await api("/panel/api/accounts/bind-device-all", { method: "POST" });
          const list = r.results || [];
          const skipped = list.filter((x) => x.skipped).length;
          const failed = list.filter((x) => x.error).length;
          // 「此前已绑定」也计入成功：上游侧本来就是 bound，
          // 这次只是把本地状态补上，不该让用户以为失败了。
          const already = list.filter((x) => x.note).length;
          const extra = already ? `（${already} 个此前已绑定，已同步本地状态）` : "";
          toast(`补绑完成：成功 ${r.ok || 0} / 已绑跳过 ${skipped} / 失败 ${failed}${extra}`, failed ? "warn" : "ok");
          if (failed) console.warn("补绑失败详情:", list.filter((x) => x.error));
          await loadOverview();
          return;
        }
        const r = await api(`/panel/api/${action}`, { method: "POST" });
        // 保活跳过的两种原因必须分开说：没有续期凭证 = 到期即作废（要重新登录），
        // 不在 6 小时窗口内 = 健康。只报「跳过 N」会让人以为账号出了毛病。
        const noRefresh = action === "keepalive_all" ? (r.no_refresh || 0) : 0;
        const extra = noRefresh ? `（其中 ${noRefresh} 个没有续期凭证，到期需重新登录）` : "";
        toast(`完成：成功 ${r.ok || 0} / 跳过 ${r.skipped || 0} / 失败 ${r.failed || 0}${extra}`, r.failed || noRefresh ? "warn" : "ok");
        if (noRefresh && r.details && r.details.length) console.warn("保活跳过详情:", r.details);
        await loadOverview();
      } catch (e) {
        if (e.message !== "unauthorized") toast(e.message, "bad");
      } finally {
        btn.disabled = false;
        btn.textContent = old;
      }
    });
  });

  // ---------------------------------------------------------------------
  // 事件：模型 / 用量 / 配置

  $("#btn-models-refresh").addEventListener("click", async (e) => {
    const btn = e.currentTarget;
    btn.disabled = true;
    btn.textContent = "刷新中…";
    try {
      await api("/panel/api/models/refresh", { method: "POST" });
      await loadModels();
      toast("目录已刷新", "ok");
    } catch (err) {
      if (err.message !== "unauthorized") toast(err.message, "bad");
    } finally {
      btn.disabled = false;
      btn.textContent = "从上游刷新";
    }
  });

  $("#btn-usage-reset").addEventListener("click", async () => {
    if (!confirm("重置用量统计？历史归档不受影响。")) return;
    try {
      await api("/panel/api/usage/reset", { method: "POST" });
      await loadUsage();
      toast("已重置", "ok");
    } catch (e) {
      toast(e.message, "bad");
    }
  });

  $("#btn-config-reload").addEventListener("click", async () => {
    try { await loadConfig(); toast("已重新读取", "ok"); } catch (e) { toast(e.message, "bad"); }
  });

  $("#btn-config-save").addEventListener("click", async () => {
    let payload;
    // JSON 视图里编辑的是整份配置，删掉的行必须真的删掉 ⇒ 以提交内容为准；
    // 表单视图只提交它管的键 ⇒ 走合并，别把没用表单覆盖的键洗掉。
    let url = "/panel/api/config";
    if (state.configView === "json") {
      try {
        payload = JSON.parse($("#config-editor").value);
      } catch (e) {
        $("#config-msg").textContent = "JSON 语法错误：" + e.message;
        return;
      }
      url += "?mode=replace";
    } else {
      payload = collectConfigForm();
    }
    const btn = $("#btn-config-save");
    btn.disabled = true;
    try {
      const r = await api(url, { method: "POST", body: payload });
      const need = (r.restart_required || []).filter(Boolean);
      $("#config-msg").textContent = need.length
        ? "已保存。以下字段需要重启进程才生效：" + need.join("、")
        : "已保存并热生效。";
      toast("配置已保存", "ok");
      // 重新拉一次：服务端补过默认值的字段要在表单里体现出来。
      await loadConfig();
      await loadOverview();
    } catch (e) {
      $("#config-msg").textContent = e.message;
      toast(e.message, "bad");
    } finally {
      btn.disabled = false;
    }
  });

  $("#models-search").addEventListener("input", (e) => {
    state.modelsFilter.q = e.target.value;
    renderModels();
  });
  $("#models-free-only").addEventListener("change", (e) => {
    state.modelsFilter.freeOnly = e.target.checked;
    renderModels();
  });

  // ---------------------------------------------------------------------
  // 事件：导入弹层

  function openModal(id) { $("#" + id).hidden = false; }
  function closeModal(id) {
    $("#" + id).hidden = true;
    if (id === "modal-import") stopLoginTimers();
  }

  $$("[data-close]").forEach((btn) =>
    btn.addEventListener("click", () => closeModal(btn.dataset.close)));

  $$(".modal").forEach((m) =>
    m.addEventListener("click", (e) => { if (e.target === m && m.id === "modal-import") closeModal(m.id); }));

  $("#btn-open-import").addEventListener("click", () => {
    openModal("modal-import");
    switchImportMode("paste");
  });

  function switchImportMode(mode) {
    $$("#import-tabs .mtab").forEach((b) => b.classList.toggle("active", b.dataset.mode === mode));
    $$("#modal-import .mode").forEach((m) => m.classList.toggle("active", m.id === "mode-" + mode));
    if (mode === "device") renderCallbackBase();
    if (mode === "sms") prepareSms();
  }

  // ---------------------------------------------------------------- 积分来源
  //
  // 上游没有「做任务换积分」这套（官网定价页：免费版 300 积分/日，0 点重置），
  // 能自动化的只有两笔一次性奖励的领取，以及每日到账的核对。
  //
  // 顶部四张卡：逐号累加 remain 与 expiring_1d/3d/7d（后端按每日批次 FEFO 扣减后
  // 给出的累进到期额）。只算拿到的号，读取失败的号不参与求和，另行提示个数。
  function renderPointsCards(rows) {
    const sum = { remain: 0, d1: 0, d3: 0, d7: 0, ok: 0, failed: 0 };
    rows.forEach((row) => {
      if (!row.audit) { sum.failed += 1; return; }
      sum.ok += 1;
      sum.remain += Number(row.audit.remain) || 0;
      sum.d1 += Number(row.audit.expiring_1d) || 0;
      sum.d3 += Number(row.audit.expiring_3d) || 0;
      sum.d7 += Number(row.audit.expiring_7d) || 0;
    });
    const card = (cls, k, v, s) =>
      `<div class="stat-card ${cls}"><div class="k">${k}</div><div class="v">${fmtNum(v)}</div><div class="s">${s}</div></div>`;
    const failNote = sum.failed ? ` · ${sum.failed} 个号未取到` : "";
    $("#points-cards").innerHTML =
      card("bad", "1 天内到期", sum.d1, "含今日批次") +
      card("warn", "3 天内到期", sum.d3, "含 1 天内") +
      card("accent", "7 天内到期", sum.d7, "含 3 天内") +
      card("total", "总积分", sum.remain, `${sum.ok} 个账号${failNote}`);
  }

  async function loadPoints() {
    const tbody = $("#points-table tbody");
    tbody.innerHTML = `<tr><td colspan="10" class="hint">读取中…</td></tr>`;
    $("#points-cards").innerHTML = "";
    try {
      const r = await api("/panel/api/points");
      const rows = r.accounts || [];
      if (!rows.length) {
        tbody.innerHTML = `<tr><td colspan="10" class="hint">还没有账号</td></tr>`;
        $("#points-cards").innerHTML = "";
        return;
      }
      renderPointsCards(rows);
      tbody.innerHTML = rows.map((row) => {
        if (!row.audit) {
          // 前面已经吃掉一列（账号名），这里只需补齐剩余的 9 列。
          return `<tr><td>${esc(row.nickname || row.uid)}</td><td colspan="9" class="hint bad">${esc(row.error || "读取失败")}</td></tr>`;
        }
        const a = row.audit;
        const src = (key) => (a.sources || []).find((s) => s.key === key) || {};
        const daily = src("daily");
        const newUser = src("new_user");
        const desktop = src("desktop_login");
        const mobile = src("mobile_login");
        const dailyOK = !!(daily.claimed && (a.daily > 0 || (daily.last_at || "").slice(0, 10) === new Date().toISOString().slice(0, 10)));
        const expire = a.expire ? new Date(a.expire * 1000).toLocaleString("zh-CN") : "不过期";
        const canClaim = !desktop.claimed || !mobile.claimed;
        const burn = a.spent_7d ? `<span class="pill bad">-${a.spent_7d}</span>` : '<span class="hint">—</span>';
        const left = a.days_left < 0
          ? '<span class="hint">不消耗</span>'
          : `<b>${Math.floor(a.days_left)}</b> <span class="hint">天</span>`;
        return `<tr>
          <td>${esc(row.nickname || row.uid)}<div class="hint">#${esc(row.uid)}</div></td>
          <td><b>${a.remain}</b></td>
          <td>${burn}${a.spent_today ? `<div class="hint">今日 -${a.spent_today}</div>` : ""}</td>
          <td>${left}</td>
          <td>${dailyOK ? '<span class="pill ok">已到账</span>' : '<span class="pill warn">未到账</span>'}
            <div class="hint">${esc(a.note || "")}</div></td>
          <td>${newUser.claimed ? `<span class="pill ok">+${newUser.points}</span>` : '<span class="pill warn">未领</span>'}</td>
          <td>${desktop.claimed ? `<span class="pill ok">+${desktop.points}</span>` : '<span class="pill warn">可补领</span>'}</td>
          <td>${mobile.claimed ? `<span class="pill ok">+${mobile.points}</span>` : '<span class="pill warn">可补领</span>'}</td>
          <td class="hint">${esc(expire)}</td>
          <td>${canClaim ? `<button class="btn" data-claim="${esc(row.uid)}">补领</button>` : ""}</td>
        </tr>`;
      }).join("");
      $("#points-note").textContent = "「补领」调的是上游的一次性奖励接口，幂等：领过会返回 granted=false，不会重复加分。";
      tbody.querySelectorAll("[data-claim]").forEach((btn) => {
        btn.addEventListener("click", async () => {
          const uid = btn.dataset.claim;
          btn.disabled = true;
          btn.textContent = "补领中…";
          try {
            const res = await api(`/panel/api/accounts/${encodeURIComponent(uid)}/points/claim`, { method: "POST" });
            const got = (res.desktop_granted ? 3000 : 0) + (res.mobile_granted ? 3000 : 0);
            toast(got ? `补领成功 +${got}` : "没有可补领的奖励（已领过）", got ? "ok" : "warn");
            await loadPoints();
            await loadOverview();
          } catch (err) {
            toast(err.message, "bad");
            btn.disabled = false;
            btn.textContent = "补领";
          }
        });
      });
    } catch (e) {
      if (e.message !== "unauthorized") tbody.innerHTML = `<tr><td colspan="10" class="hint bad">${esc(e.message)}</td></tr>`;
      $("#points-cards").innerHTML = "";
    }
  }

  $("#btn-points-refresh").addEventListener("click", loadPoints);

  // ---------------------------------------------------------------- 手机号验证码
  //
  // 上游 /send_sms 强制要求阿里云验证码票据（实测假票 → 100006）。所以前端要
  // 真跑一次控件：initAliyunCaptcha 绑到「发送验证码」按钮上，点按钮弹验证框，
  // 回调里拿到 captchaVerifyParam 直接发给我们后端。
  //
  // 面板域名不在上游白名单时控件会初始化失败（服务器部署常见）——那时退化成
  // 「手动填票据」：在网页版 F12 里抄一次 captcha_param。
  let smsCaptchaState = "idle"; // idle | loading | ready | failed

  async function prepareSms() {
    if (smsCaptchaState !== "idle") return;
    smsCaptchaState = "loading";
    const status = $("#sms-status");
    status.textContent = "正在加载人机验证…";
    try {
      const cfg = await api("/panel/api/login/sms/config");
      window.AliyunCaptchaConfig = { region: cfg.region, prefix: cfg.prefix };
      await loadScript("https://o.alicdn.com/captcha-frontend/aliyunCaptcha/AliyunCaptcha.js", 12000);
      window.initAliyunCaptcha({
        SceneId: cfg.scene,
        mode: "popup",
        element: "#captcha-element",
        button: "#btn-sms-send",
        language: "cn",
        slideStyle: { width: 360, height: 40 },
        getInstance(inst) { if (inst) smsCaptchaState = "ready"; },
        onError() { smsCaptchaFailed("人机验证加载失败"); },
        onClose(reason) { if (reason && reason !== "userDismiss") smsCaptchaFailed("人机验证被关闭"); },
        async captchaVerifyCallback(param) {
          try {
            await sendSmsWith(param);
            return { captchaResult: true, bizResult: true };
          } catch (err) {
            smsCaptchaFailed(err.message);
            return { captchaResult: false, bizResult: false };
          }
        },
      });
      status.textContent = "点「发送验证码」会弹出人机验证";
    } catch (e) {
      smsCaptchaFailed(e.message || "加载失败");
    }
  }

  function smsCaptchaFailed(msg) {
    smsCaptchaState = "failed";
    const status = $("#sms-status");
    status.textContent = "人机验证不可用：" + msg + "。用下面的「手动填票据」，或改用「浏览器授权」。";
    const manual = $("#sms-manual");
    if (manual) manual.scrollIntoView({ block: "nearest" });
  }

  function loadScript(src, timeoutMs) {
    return new Promise((resolve, reject) => {
      const existing = document.querySelector(`script[src="${src}"]`);
      if (existing && window.initAliyunCaptcha) { resolve(); return; }
      const el = document.createElement("script");
      const timer = setTimeout(() => { el.remove(); reject(new Error("加载超时")); }, timeoutMs || 15000);
      el.src = src;
      el.async = true;
      el.onload = () => { clearTimeout(timer); resolve(); };
      el.onerror = () => { clearTimeout(timer); reject(new Error("脚本加载失败（域名可能不在白名单）")); };
      document.head.appendChild(el);
    });
  }

  async function sendSmsWith(captchaParam) {
    const phone = $("#sms-phone").value.trim();
    if (!phone) throw new Error("先填手机号");
    if (!captchaParam) throw new Error("没拿到人机验证票据");
    // 邀请人要在发码时就带上：上游两条登录通道的验证码不通用，
    // 带归因就必须从发码起就走桌面端通道，否则验码必然失败。
    const r = await api("/panel/api/login/sms/send", {
      method: "POST",
      body: {
        phone,
        captcha_param: captchaParam,
        inviter_user_id: ($("#sms-inviter").value || "").trim(),
        // 默认 iam：这条通道已验证可用。可信设备不靠通道创建，
        // 导入后由「补绑设备」显式调 /devices_current_bind 完成。
        login_via: (($("#sms-channel") && $("#sms-channel").value) || "iam"),
      },
    });
    // IAM 通道发码会返回 verification_id，登录时必须带回去。
    state.sms.verificationID = r.verification_id || "";
    $("#sms-status").textContent = "验证码已发送，请查收短信";
    $("#sms-code").focus();
    toast("验证码已发送", "ok");
  }

  $("#btn-sms-send-manual").addEventListener("click", async (e) => {
    const btn = e.currentTarget;
    btn.disabled = true;
    try {
      await sendSmsWith($("#sms-captcha-manual").value.trim());
    } catch (err) {
      $("#sms-status").textContent = err.message;
      toast(err.message, "bad");
    } finally {
      btn.disabled = false;
    }
  });

  $("#btn-sms-login").addEventListener("click", async (e) => {
    const phone = $("#sms-phone").value.trim();
    const code = $("#sms-code").value.trim();
    if (!phone || !code) { toast("填手机号和验证码", "warn"); return; }
    const btn = e.currentTarget;
    btn.disabled = true;
    btn.textContent = "登录中…";
    try {
      const r = await api("/panel/api/login/sms/verify", {
        method: "POST",
        body: {
          phone, code,
          verification_id: state.sms.verificationID || "",
          inviter_user_id: ($("#sms-inviter").value || "").trim(),
          login_via: (($("#sms-channel") && $("#sms-channel").value) || "iam"),
        },
      });
      toast(`${r.updated ? "已更新" : "已导入"} ${r.account.nickname || r.account.uid}${r.account.has_password ? " · 密码已保存，可点「续期凭证」重新登录续期" : ""}`, "ok");
      $("#sms-code").value = "";
      closeModal("modal-import");
      await loadOverview();
    } catch (err) {
      if (err.message !== "unauthorized") {
        $("#sms-status").textContent = err.message;
        toast(err.message, "bad");
      }
    } finally {
      btn.disabled = false;
      btn.textContent = "登录";
    }
  });

  // ---------------------------------------------------------------- 账号密码登录
  // 手机号支持带国际码前缀（+86 138…）；不带前缀按默认 +86 处理（由后端归一）。
  $("#btn-pwd-login").addEventListener("click", async (e) => {
    let phone = $("#pwd-phone").value.trim();
    const password = $("#pwd-password").value;
    if (!phone || !password) { toast("填手机号和密码", "warn"); return; }
    let nation = "";
    const m = phone.match(/^\+(\d{1,4})[\s-]?(\d{6,15})$/);
    if (m) { nation = m[1]; phone = m[2]; }
    const btn = e.currentTarget;
    btn.disabled = true;
    btn.textContent = "登录中…";
    try {
      const r = await api("/panel/api/login/password", {
        method: "POST",
        body: { phone, nation_code: nation, password },
      });
      $("#pwd-password").value = "";
      $("#pwd-status").textContent = "";
      toast(`${r.updated ? "已更新" : "已导入"} ${r.account.nickname || r.account.uid}`, "ok");
      closeModal("modal-import");
      await loadOverview();
    } catch (err) {
      if (err.message !== "unauthorized") {
        $("#pwd-status").textContent = err.message;
        toast(err.message, "bad");
      }
    } finally {
      btn.disabled = false;
      btn.textContent = "登录";
    }
  });

  // renderCallbackBase 展示当前生效的回调基址；为空说明既没配 login.callback_base、
  // 监听地址也不是环回，浏览器授权这条路走不通（提示改用粘贴）。
  function renderCallbackBase() {
    const base = (state.overview && state.overview.callback_base) || "";
    const code = $("#callback-base");
    const warn = $("#device-warn");
    if (base) {
      code.textContent = base + "/auth/callback";
      warn.hidden = true;
    } else {
      code.textContent = "（未配置）";
      warn.hidden = false;
      warn.textContent = "当前无法自动回跳：请在 config.json 里设置 login.callback_base " +
        "（例如 https://xhx2api.1task.cn），或直接用「粘贴凭证」。";
    }
  }

  $("#import-tabs").addEventListener("click", (e) => {
    const btn = e.target.closest(".mtab");
    if (btn) switchImportMode(btn.dataset.mode);
  });

  // 批量导入：逐条独立，结果列表比 toast 更能说清「哪一行失败了」。
  $("#btn-import-submit").addEventListener("click", async (e) => {
    const content = $("#import-content").value.trim();
    if (!content) { toast("请先粘贴内容", "warn"); return; }
    const btn = e.currentTarget;
    const status = $("#import-status");
    btn.disabled = true;
    btn.textContent = "导入中…";
    status.textContent = "";
    try {
      const r = await api("/panel/api/accounts/import-batch", { method: "POST", body: { text: content } });
      renderImportResult(r);
      const failed = (r.results || []).filter((x) => !x.ok).length;
      if (r.succeeded) {
        toast(`成功 ${r.succeeded} / ${r.total}` + (failed ? `，失败 ${failed}` : ""), failed ? "warn" : "ok");
      } else {
        toast(`全部失败（${r.total} 条），看下面的逐条原因`, "bad");
      }
      if (!failed) $("#import-content").value = "";
      await loadOverview();
    } catch (err) {
      if (err.message !== "unauthorized") toast(err.message, "bad");
      status.textContent = err.message;
    } finally {
      btn.disabled = false;
      btn.textContent = "导入";
    }
  });

  function renderImportResult(r) {
    const box = $("#import-result");
    const rows = (r.results || []).map((x) => {
      const head = x.ok
        ? `<span class="ok">✓</span> ${esc(x.nickname || x.uid)} <span class="hint">#${esc(x.uid)}${x.updated ? " · 更新了已有账号" : ""}</span>`
        : `<span class="bad">✗</span> 第 ${x.line} 条 <span class="hint">${esc(x.input)}</span>`;
      const body = x.ok ? "" : `<div class="err">${esc(x.error)}</div>`;
      return `<div class="ir-row${x.ok ? "" : " failed"}">${head}${body}</div>`;
    });
    box.innerHTML = `<div class="ir-head">共 ${r.total} 条，成功 ${r.succeeded}，失败 ${r.total - r.succeeded}</div>` + rows.join("");
    box.hidden = false;
  }

  // 读本机文件填进文本框：面板部署在服务器上时，「扫描服务器目录」永远扫不到
  // 用户 Windows 上的客户端凭据，让浏览器自己读文件才是那条路的正解。
  $("#import-file").addEventListener("change", async (e) => {
    const file = e.target.files && e.target.files[0];
    if (!file) return;
    if (file.size > 2 * 1024 * 1024) { toast("文件太大（>2MB），请只放凭证", "warn"); return; }
    try {
      const text = await file.text();
      $("#import-content").value = text.trim();
      $("#import-status").textContent = `已读取 ${file.name}（${(file.size / 1024).toFixed(1)} KB）`;
      $("#import-result").hidden = true;
    } catch (err) {
      toast("读文件失败：" + err.message, "bad");
    } finally {
      e.target.value = ""; // 同一个文件连选两次也要触发 change
    }
  });

  // 浏览器授权
  $("#btn-device-start").addEventListener("click", async () => {
    const status = $("#device-status");
    status.textContent = "正在创建会话…";
    try {
      const r = await api("/panel/api/login/device/start", { method: "POST" });
      state.device.id = r.id;
      state.device.url = r.url;
      // 浏览器可能拦截弹窗；拦了也不影响——用户可以用「复制授权链接」。
      // noopener 下 window.open 恒返回 null，不能拿返回值判断是否被拦截
      // （旧写法会让每个成功的弹窗都显示「被拦截」）。
      window.open(r.url, "_blank", "noopener");
      status.textContent = "已打开授权页，等待完成…没看到新窗口就点「复制授权链接」";
      state.device.timer = setInterval(() => pollDevice(r.id), 2000);
    } catch (e) {
      status.textContent = e.message;
    }
  });

  $("#btn-device-copy").addEventListener("click", async () => {
    const url = state.device.url;
    if (!url) { toast("先点「打开授权页」生成链接", "warn"); return; }
    try {
      await navigator.clipboard.writeText(url);
      toast("授权链接已复制", "ok");
    } catch (e) {
      // 非 HTTPS / 无剪贴板权限：退化成提示用户手动选。
      prompt("复制这条授权链接：", url);
    }
  });

  async function pollDevice(id) {
    try {
      const r = await api(`/panel/api/login/device/poll?id=${encodeURIComponent(id)}`);
      const status = $("#device-status");
      status.textContent = r.status || "";
      if (r.done) {
        stopDeviceTimer();
        status.textContent = `已入池：${r.nickname || r.uid}`;
        toast("授权登录成功", "ok");
        await loadOverview();
        setTimeout(() => closeModal("modal-import"), 1200);
      }
    } catch (e) {
      stopDeviceTimer();
      $("#device-status").textContent = e.message;
    }
  }

  function stopDeviceTimer() {
    if (state.device.timer) { clearInterval(state.device.timer); state.device.timer = null; }
  }

  function stopLoginTimers() { stopDeviceTimer(); }

  // ---------------------------------------------------------------------
  // 事件：顶栏与登录

  $("#btn-refresh").addEventListener("click", refreshAll);

  $("#btn-logout").addEventListener("click", () => {
    state.key = "";
    localStorage.removeItem("xhx_key");
    showLogin("");
  });

  $("#btn-login").addEventListener("click", async () => {
    const key = $("#login-key").value.trim();
    const entered = await tryEnter(key);
    if (!entered && !key) showLogin("密钥不正确");
  });

  $("#login-key").addEventListener("keydown", (e) => {
    if (e.key === "Enter") $("#btn-login").click();
  });

  // 日志自动刷新
  $("#logs-auto").addEventListener("change", () => {
    if ($("#logs-auto").checked) startLogTimer(); else stopLogTimer();
  });

  // 选日期 = 回看历史文件；自动刷新会 3 秒后把历史覆盖成实时，必须同时关掉。
  $("#logs-date").addEventListener("change", () => {
    const picking = !!$("#logs-date").value;
    $("#logs-auto").checked = !picking;
    if (picking) stopLogTimer(); else startLogTimer();
    loadLogs().catch(() => {});
  });

  function startLogTimer() {
    stopLogTimer();
    state.autoRefresh = setInterval(() => {
      if (state.tab === "logs") loadLogs().catch(() => {});
    }, 3000);
  }
  function stopLogTimer() {
    if (state.autoRefresh) { clearInterval(state.autoRefresh); state.autoRefresh = null; }
  }

  // 账号页每 10 秒刷新一次（看冷却倒计时与在途）
  setInterval(() => {
    if (state.tab === "accounts" && !$("#app").hidden && document.visibilityState === "visible") {
      loadOverview().catch(() => {});
    }
  }, 10000);

  // 「最近 12 秒前」这类相对时间要自己走：行签名不含时间流逝，只靠 10 秒整表
  // 重绘会把文案冻在上一次渲染的时刻。这里只改文本，不动行结构。
  setInterval(() => {
    document.querySelectorAll("[data-ago]").forEach((el) => {
      const ts = Number(el.getAttribute("data-ago")) || 0;
      if (ts > 0) el.textContent = fmtAgo(ts);
    });
  }, 1000);

  // ---------------------------------------------------------------------
  // 启动

  async function boot() {
    // 空密钥也试一次：配置里 api_key 为空的面板应当直接进入。
    //
    // 整个流程必须兜住异常：以前 showLogin 只挂在 `!ok` 分支上，任何一个
    // 未预期的抛错（接口返回非 JSON、元素缺失）都会让 boot 静默 reject，
    // 页面停在 #app hidden 的状态 —— 用户看到的就是纯白（比报错难查得多）。
    try {
      const ok = await tryEnter(state.key);
      if (!ok) showLogin(state.key ? "密钥无效，请重新输入" : "");
    } catch (e) {
      showLogin("进入失败：" + ((e && e.message) || "未知错误"));
    }
    try {
      startLogTimer();
    } catch (e) {
      console.warn("[panel] 日志定时器启动失败", e);
    }
  }

  boot();
})();
