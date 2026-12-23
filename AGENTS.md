# xhx2api · 新会话导航（唯一入口）

OpenAI / Anthropic 兼容的多账号 LLM 网关：把上游 `raccoon-*` / `sn-*` 账号池包装成标准 API，附带面板（账号 / 模型 / 请求 / 配置 / 签到）与生图通道。Go 单二进制 + 内嵌面板。

**新会话怎么用这份文件**：

1. 先读本文件：§1 知道改哪里、§2 知道怎么跑、§3 是排障路由（遇到问题直接查表）、§5 是方案状态索引。
2. 动某个子系统前，打开 §3 路由表指向的方案文档；**不要靠全仓搜索猜规则**。上游行为与数值口径一律以 `docs/方案/上游契约与实测基线.md` 为准。
3. 本文件有**体积预算（≤ 20 KB）**：只放导航与摘要。执行流水（验证命令、样本号、提交号、逐条实测、历史流水账）一律写进 `docs/状态索引.md` 与 `docs/方案/` 下的文档，**不要写回本文件**。

## 1. 项目结构与分层（改哪里）

依赖方向：`cmd/*` → `internal/server` → `internal/{pool,upstream,auth,livecfg}`；面板与调度旁挂，不反向依赖 server。

| 目录 | 职责 | 关键入口 |
| --- | --- | --- |
| `cmd/server` | 网关主程序、配置解析与启动 | `cmd/server/config.go` |
| `cmd/livecheck` | 上游实测探针（改判错逻辑前用它复现现象） | `cmd/livecheck` |
| `cmd/loadtest` | 并发压测 | `cmd/loadtest` |
| `internal/server` | 路由、请求体改写、SSE、公开错误体、生图端点 | `internal/server/handler.go`、`internal/server/bodyfix.go`、`internal/server/messages_stream.go` |
| `internal/upstream` | 上游协议：登录 / 积分 / 聊天 / 生图 / 代理 / 错误分类 | `internal/upstream/client.go`、`internal/upstream/sse.go`、`internal/upstream/device.go` |
| `internal/pool` | 账号池、在途并发、换号、冷却与熔断 | `internal/pool` |
| `internal/panel` | 面板（内嵌 HTML/JS，无构建步骤） | `internal/panel/app.js` |
| `internal/scheduler` | 每日签到与积分观测 | `internal/scheduler` |
| `internal/auth`、`internal/clientdir` | 凭证落盘、客户端目录导入、设备绑定 | `internal/auth`、`internal/clientdir` |
| `internal/livecfg` | 热配置快照 | `internal/livecfg` |
| `internal/{usage,reqlog,session,cosx,prompt,version}` | 计费统计 / 请求归档 / 会话 / COS 上传 / 提示词 / 版本号 | `internal/usage` |
| `deploy/` | compose 与 nginx 配置 | `deploy/ai-prod` |
| `tools/` | 文档守卫、C2PA 取证、生图压测 | `tools/doc-guard.mjs` |
| `docs/` | 方案文档与状态索引 | `docs/状态索引.md` |

## 2. 常跑命令（含踩坑）

| 命令 | 用途 |
| --- | --- |
| `go test ./...` | 全仓测试；判错逻辑改动必跑 `internal/upstream` 与 `internal/server` |
| `go vet ./...`、`gofmt -l .` | CI 同款闸门 |
| `go build ./cmd/server` | 产出单二进制 |
| `node --check internal/panel/app.js` | 面板改动后必跑 |
| `node tools/doc-guard.mjs` | 文档守卫（体积 / 行长 / 死链 / 登记 / 状态一致性） |
| `node tools/doc-sync.mjs` | 状态回填：把 frontmatter 的 status 写进索引行与 §5 行 |
| `codegraph explore "<符号或问题>"` | 本仓库已索引（`.codegraph/`），查代码先用它再考虑 grep |
| `start-xhx2api.cmd`、`restart-xhx2api.ps1` | 本机启动 / 重启网关 |

**发布**：push 到 `main` 即由 `.github/workflows/release.yml` 自动发版——读最近 `v*` tag、patch+1、跑测试、交叉编译 6 个平台、建 Release，并把新版本写回 `internal/version/version.go` 后带 `[skip release]` 提交（防无限循环）。镜像由 `.github/workflows/docker-ghcr.yml` 推 ghcr。补发某版本用 `workflow_dispatch` 填已存在的 tag。

**坑**：

- 配置只能**目录挂载**（`./conf:/app/conf` + `-config /app/conf/config.json`）。挂成单文件时 `rename` 的目标是 mountpoint，内核直接 EBUSY，面板「配置」页永远存不进去；改挂载或 `-config` 路径要同时改根、`deploy/`、`deploy/ai-prod/` 三处 compose。
- 面板「四页能渲染」不等于样式生效：CSS 解析错误会让整块规则被静默丢弃，注释里出现 `*/` 相邻字符就会提前闭合注释（浅色卡片全透明、深色正常）。验证必须落到计算样式。
- 本机部署细节见 `部署说明-本地.md`。

## 3. 排障路由（遇到 X 查 Y）

| 现象 / 关键词 | 首选文档 | 补充与代码落点 |
| --- | --- | --- |
| 429 风暴、全池 503、账号熔断 | `docs/方案/上游契约与实测基线.md` | `internal/pool`、`chatRateRetryDelay` |
| 上游 400/参数错误被当 5xx、误伤账号 | `docs/方案/上游契约与实测基线.md` | `internal/upstream/client.go` |
| 空正文 + `finish_reason=length`、思考吃光额度 | `docs/方案/上游契约与实测基线.md` | `internal/server/bodyfix.go` |
| 流式半截、缺 `finish_reason`、流内错误帧 | `docs/方案/上游契约与实测基线.md` | `internal/server/messages_stream.go` |
| 签到全 skipped、报「未绑设备」、积分没到账 | `docs/方案/账号与积分签到.md` | `internal/scheduler`、`upstream.BindDevice` |
| 已禁用账号还要签到吗、签到被跳过 | `docs/方案/账号与积分签到.md` | `scheduler.checkinAll`（不看 `Disabled`）、`schedule.include_disabled_in_tasks`（只管保活/刷余额） |
| 签到弹阿里云滑块「请按住滑块」、日志「人机验证拦下」 | `docs/方案/账号与积分签到.md` | `internal/clientclaim/cdp.go` 的 `solveCaptchaSlider`/`dragSlider`、`internal/clientclaim/slider_path.go`；后台窗口的 Input.dispatchMouseEvent 被约 5 秒节流（拖滑块要 4 分钟），领取时开 `Emulation.setFocusEmulationEnabled` 降到毫秒级；滑块可见立即交上层拖、不等满 60 秒 |
| 点「领取积分」或关弹窗后客户端跳到活动页（「立即参与」卡片）、本轮没领到 | `docs/方案/账号与积分签到.md` | `internal/clientclaim/claim.go` 的 `clickClaimButton`（点击前重取坐标、`Hit=false` 走元素 click）、`claimReaction`/`goneMeansNavigated`（地址变了就 `goBack`）、`internal/clientclaim/cdp.go` 的 `popupCloseJS`（关闭类按钮直接 `el.click()`） |
| uid 是 `pu-…`、账号导入成功但请求全 400 | `docs/方案/账号与积分签到.md` | `upstream.ConfirmIAM` |
| 账号密码登录、密码登录报错 | `docs/方案/账号与积分签到.md` | `POST /panel/api/login/password`（`panel.passwordLogin` → `upstream.LoginWithPassword`，AES 加密换票；密码+国家码+手机号存本机 `auths/*.json` 0600 供续期重登，不进日志/查询接口）；IAM 票无独立 refresh，默认 `/refresh` 不可续期，但保存密码的号点「续期凭证」走 `accountReloginWithPassword` 重新登录续 30 天 |
| 代理连不通、出口被 403、请求变慢 | `docs/方案/代理与出口风控.md` | `internal/upstream/client.go` 的 `proxyManager` |
| 生图超时、尺寸被静默压、生图 429 | `docs/方案/生图通道.md` | `internal/server/images_fetch.go` |
| 扣费对不上、模型倍率、免费模型 | `docs/方案/模型与计费.md` | `RATE_X1_PER_KTOKEN`、模型页 |
| 面板保存不生效、表格丢滚动/hover | `docs/方案/面板与配置.md` | `internal/panel/app.js` |
| 账号表列不对、速率一直「—」、有效期天数/进度条怪、调度开关不在操作列、刷新无效 | `docs/方案/面板与配置.md` | `internal/panel/app.js` 的 `fmtSpeed`/`fmtExpiry`/`renderSchedCell`/`accRowSig`、`internal/panel/accountrefresh.go`（POST /panel/api/accounts/{uid}/refresh）；速率只采流式成功，有效期满格 30 天；2026-12-21 真机：浏览器授权换票 refresh==access，同串占位不能续期；占位串/无独立凭证 400，判据 `CanRefresh`（refresh 非空且≠access） |
| 想要可续期凭证、长期自动续期、浏览器授权后刷新仍无效 | `docs/方案/账号与积分签到.md` | 2026-12-21 17:31 真机：浏览器授权换票 refresh==access 同串，`/refresh` 原样退回；`CanRefresh`=refresh 非空且≠access。重新登录可换新 30 天票：账号密码登录保存凭据（`has_password`），面板「续期凭证」用已保存账号密码重登（`accountReloginWithPassword`，返回 `method:"password"`）；未保存密码的号到期需手工重新登录/授权 |
| 账号权重/排序/今日积分不对、到期加成不生效 | `docs/方案/账号权重与顺序.md` | `internal/pool` 的 `weightOf` / `dueBonusLocked`、`internal/panel/accountorder.go`；`pool.idle_weight_max=0` 关闭闲置补偿 |
| 会话粘性、同一对话换了账号、前缀亲和、绑定表容量 | `docs/方案/会话粘性.md` | `internal/session` 的 `Key` / `Bind` / `NotePrefix`、`cmd/server/config.go` 的 `session_sticky` 段 |
| 出站像不像官方客户端：缺会话/请求头、旁路请求走直连、工具参数与思考链没洗、大请求体没压、错误码只剩 http 429 | `docs/方案/出站信息策略.md` | `internal/upstream` 的 `trace.go`/`request_options.go`/`proxy.go` 的 `identityFor`、`internal/prompt/sanitize_payload.go`、`internal/upstream/errcode.go` |
| 上游回 429/200109「检测到异常调用或非官方客户端访问」、想确认出站带不带客户端指纹 | `docs/方案/上游契约与实测基线.md` | `internal/prompt/sanitize.go`、`cmd/server/promptsanitize.go`、面板/配置的 `prompt.sanitize`；先在面板点「测连通」（真实发一次对话，`internal/upstream/probe.go`）看是不是整账号被限 |

（每新增一个子系统，就在此表加一行——这是本文件最有价值的部分。）

## 4. 红线与工作约束

- **错误分类只有两处**：`upstream.Classify` 与 `classifyErrorText`，别在 handler 里另写文案匹配。判错逻辑改动必须同时补 `internal/upstream` 的分类测试——误伤账号的代价远高于漏判。
- **公开错误体只放网关卡自己写的固定文案**。上游原文（账号、内部域名、请求 ID、半截报文）只能进日志、面板 `trace.errMsg` 与账号 `last_error`；`errorResponse`、`publicStreamError`、`writeOpenAIError/writeAnthropicError` 三个出口都要守，不要做「替换密钥后回显」。补 `publicStreamError` 这类出口时要保持测试 `TestErrorBodyDoesNotLeakUpstreamText` 绿。
- **删配置项不能只删结构体字段**：`ParseConfig` 是严格解析，老配置带已删键会启动即报错（升级即停机）。同一次改动要登进 `cmd/server/config.go` 的 `deprecatedConfigKeys` 并补「老配置能解析 + 未知键仍报错」测试。
- **落盘统一「写 `.tmp` → rename」**，配置只支持目录挂载；凭证、池状态同理。
- **账号表走行签名增量更新**（`accRowSig` / `renderAccounts`），新增会显示在行里的字段必须同时进签名；筛选/排序/分页顺序固定「过滤 → 排序 → 分页」，状态口径只有 `accStatus()` 一处。
- **`SaveConfig` 合并语义 vs `ReplaceConfig` 整体语义不能混**；集合型配置段（`setSectionKeys`）必须整段替换，否则面板删掉的行保存后又冒出来。
- **不编造数值**：缺证据的结论只能登记为「待证」，不得写成已落地或填推断值。
- `auths/`、`data/`、`config.json` 永不入库；请求归档不含正文；日志不打印 token（用 `auth.MaskToken`）。
- 注释写「为什么」不写「做了什么」；提交信息用中文并列出改动的功能点。
- 不按进程名批量杀进程（用「端口 → PID」定位）；常驻服务交给计划任务启动，不要挂在 agent 会话的进程树下。
- 不修改运行时产物与生成物：`data/`、`auths/`、`generated-images/`、`*.exe`、`*.pid`。

## 5. 方案状态索引（摘要）

状态取值：`规划中` / `实施中` / `部分落地` / `已落地` / `只读取证`。**全量行（含验证与待证）见 `docs/状态索引.md`**。

| 状态 | 方案 | 设计文档 | 当前结论 / 缺口 |
| --- | --- | --- | --- |
| 已落地 | 上游契约与实测基线 | `docs/方案/上游契约与实测基线.md` | 额度改写 / 错误分类 / 流式终态 / 并发闸都有回归测试；**上游 SSE 是增量的**，2026-12-21 修掉 `internal/upstream/wire.go` 的 `peekReader.peekFrame` 用 `io.ReadAll` 抽干整条流（表现为「首字节=整段生成完成」）；吞吐按 `completion/(duration_ms−ttfb_ms)` 算；遇到新上游行为先在此登记再改代码 |
| 部分落地 | 账号与积分签到 | `docs/方案/账号与积分签到.md` | 导入、签到、设备绑定可用；**签到不看禁用**（禁用只挡选号；`include_disabled_in_tasks` 只管保活/刷余额）；保活跳过分清无票（`no_refresh`）与未到窗口；每日积分须客户端领取（「签到」约 30 秒/号；`checkin_via_client` 让定时签到也走客户端），点前校验命中、被盖先关窗、**阿里云滑块自动拖动**，拖不过重试 3 次；号间随机停 20–30 秒；**浏览器授权换票 refresh==access 同串、/refresh 原样退回**；**账号密码登录**保存凭据，点「续期凭证」用保存密码重登换新 30 天票（`has_password`/`method:"password"`）；扫码 `/login/mp` 仍 404 |
| 已落地 | 代理与出口风控 | `docs/方案/代理与出口风控.md` | 按账号粘性出口 + 失败回落直连 5 分钟冷却；代理侧容量抖动需等待重测 |
| 已落地 | 模型与计费 | `docs/方案/模型与计费.md` | 目录 / 别名 / 倍率已实测；**单笔扣分下限 1 分**（2026-12-08 账单 99 条：96×1、2×2、1×8，无 0 分）；**估算≠实扣**：只按「未命中缓存的输入+输出」估（缓存命中不计费），面板「今日积分」= 净增（今日获得 − 今日消耗，消耗优先取上游今日流水、缺失时用余额差反推），「今日调用」按 body 指纹折叠重发（列内只显示次数 + 最近调用相对时间）；积分列报「最近一批每日积分到期」（只算会作废的批次并按 daily_points 扣减已消费额后取最早非空批次、天数向下取整）；`raccoon-chat-ml-5-5` 倍率按 x1 估 |
| 已落地 | 生图通道 | `docs/方案/生图通道.md` | 9 种形态线上通过；生图单账号并发上限 10 未随对话降到 5 复核 |
| 已落地 | 面板与配置 | `docs/方案/面板与配置.md` | 行签名增量更新 + 双保存语义；配置页 5 功能组可折叠不丢提交；操作列内联 SVG 图标（含手动「续期凭证」`/panel/api/accounts/{uid}/refresh`，占位串/无独立凭证直接 400；2026-12-21 实测浏览器授权换票亦为同串占位不可续期）；**账号表 9 列**：速率=近 10 次成功流式 `completion÷(Duration−TTFB)` 中位数、有效期 30 天满格+续期副行、积分带「今日 ±N」、调度开关在第二列（手写权重按钮在操作列、权重格只显最终值，桌面行高已压紧）；账号页顶部 7 卡含「今日消耗积分」（真实采样优先、全无采样才退回估算，`credit_summary`）；样式验证落到截图（含 320px 卡片） |
| 已落地 | 账号权重与顺序 | `docs/方案/账号权重与顺序.md` | 手写权重 ×（1 + 到期积分加成 + 闲置补偿，`idle_weight_max=0` 可关闲置只看档位）：最近一批每日积分按 6h/1d/3d/7d 分档 +12/8/5/3（0 可关档）；`weighted_random`/`smooth_weighted`/`weight_priority` 共用 `weightOf`；线上为 `weight_priority`（权重降序先用满、同权轮转，会话重选号时生效）；显示顺序只排副本 |
| 已落地 | 会话粘性 | `docs/方案/会话粘性.md` | 显式头 / body 会话字段 → 消息前缀指纹推导会话键，TTL 30m 滑动续期；绑定表与前缀表共用 4096 上限，触顶先清过期再按最旧淘汰；`enabled`/`prefix_affinity`/`max_bindings` 需重启；单进程内存、不跨实例共享 |
| 只读取证 | 官方客户端探测 | `docs/方案/官方客户端探测.md` | 解包 1.2.7 + 改道录制，确认对话由 box-agent 以 openai-python SDK（`AsyncOpenAI/Python 2.8.0` + 全套 `X-Stainless-*`）走 HTTP/1.1 发出，页面接口另走 Electron 浏览器头；无代码落地 |
| 部分落地 | 官方出站协议复刻 | `docs/方案/官方出站协议复刻.md` | Tier A 已落地：`official_shape` 三档、对话头 26 项对齐（`AsyncOpenAI/Python 2.8.0`、`X-RACCOON-*`、10 项 `X-Stainless-*`、`x-client-os-version`）、账号级 200109 阶梯降级、形状自检落盘。Tier B（`full` 档）已落地：`tierb.go` 自写 h1 写出器，25 项头按官方**大小写与顺序**发字节，17 条单测含「走向线上字节」的逐行比对。自审修出 5 处池/重试/连接复用缺陷并配回归测试。旁路身份与 body 不动；200109 是否真消除待真机灰度 |
| 已落地 | 出站信息策略 | `docs/方案/出站信息策略.md` | 派生会话/请求头、旁路请求走账号出口、工具参数与思考链净化、gzip（默认关）、错误码回显、思考兜底；五个新配置键回滚前须删 |

（**状态单元格写裸词**，如 `实施中`；**每新增一个方案就加一行**，状态必须与方案文档 frontmatter、`docs/状态索引.md` 行一致——跑 `node tools/doc-sync.mjs` 自动对齐。）

## 6. 维护规则（防上下文膨胀，强制）

**本文件预算：≤ 20 KB（守卫在超过时失败）；任意单行 ≤ 400 字。**

写入顺序（推进或新增方案时，一步都不能少）：

1. `docs/方案/<方案>.md` —— 详细设计与执行记录（可长）；**文件头 frontmatter 是状态的单一真源**：`status` + `metadata_synced`。
2. `docs/状态索引.md` —— 对应行的验证与待证（可长）；**状态列不要手抄**，跑 `node tools/doc-sync.mjs` 回填。
3. 本文件 §5 —— 只更新那一行的摘要（≤200 字）；状态列同样由 sync 回填。

**禁止写回本文件**：验证命令清单、样本号 / 提交号、逐条 DoD、消耗与还原、逐轮审查采纳表、历史流水账。

守卫 `node tools/doc-guard.mjs`（配置 `tools/doc-guard.config.json`）检查：体积、单行、引用存活、必需章节、`docs/方案/` 登记覆盖、索引存在且被链接、索引内引用存活、frontmatter 状态一致性、元数据新鲜度、frontmatter 覆盖率、全文档状态扫描。**只跑脚本不算自动**——建议接 pre-commit（`node tools/doc-sync.mjs --check`）或 CI。

## 7. 完成前检查（每次交付前）

1. `git status --short --branch`：保留用户已有修改。
2. 读 §3 路由表指向的方案文档，以及同层测试。
3. 跑受影响包的测试；跨包契约、判错逻辑或共享类型变更时跑全仓测试与构建。
4. 面板改动：`node --check internal/panel/app.js` + 计算样式验证四个页面（明暗各一遍）。
5. 更新文档三层：方案文档（+ frontmatter）→ `docs/状态索引.md` → 本文件 §5，并跑 `node tools/doc-guard.mjs`。
6. 临时脚本、隔离会话、冒烟进程与临时目录用完即回收；提交信息用中文并列出改动功能点。
