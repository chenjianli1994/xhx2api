#!/usr/bin/env node
/**
 * doc-lib —— doc-guard / doc-sync / doc-init 共享的解析规则与配置加载。
 *
 * 为什么要有这个文件：守卫和同步器必须对「哪一行属于哪个方案、状态列在第几列」给出
 * **完全相同**的结论。两边各写一份实现，迟早一份改了另一份没改，于是出现
 * 「sync 说已同步、guard 说还漂移」这种最难查的矛盾。规则只存一处。
 */

import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, readdirSync } from "node:fs";
import { isAbsolute, join, resolve } from "node:path";

/** 配置默认值。与 doc-init 生成的配置同构；两个工具都从这里取，避免默认值漂移。 */
export const DEFAULTS = {
  entry: "AGENTS.md",
  budgetBytes: 32768,
  lineCharLimit: 400,
  requiredSections: [],
  // 分层模式：layers=1 只留入口；layers=2 加索引；layers=3 再加归档。
  // indexDoc=null / "" 表示「本项目没有索引层」，相关检查自动关闭而不是报错。
  layers: 3,
  archiveDocs: ["docs/历史归档.md"],
  planDir: "docs",
  planExemptPatterns: [],
  statuses: ["规划中", "实施中", "部分落地", "已落地", "只读取证"],
  metaStatusField: "status",
  metaDateField: "metadata_synced",
  // 死链前缀白名单。默认空数组 = 不靠白名单：任何看起来像仓库内相对路径的 token 都会被检查。
  linkRootPrefixes: [],
  autoDetectLinkPrefixes: true,
  linkIgnorePatterns: [
    "^[a-z][a-z0-9+.-]*://",
    "^(pnpm|npm|yarn|npx|node|bun|deno|python|python3|pip|uv|go|cargo|rustc|java|mvn|gradle|dotnet|git|docker|docker-compose|kubectl|helm|terraform|make|cmake|pwsh|powershell|bash|sh|zsh|cmd|codegraph|tsx|vitest|eslint|prettier|tsc)\\b",
    // 只排除「相对路径前缀」./ 与 ../；**不要**写成 ^\. ——那会把 .github/、.agents/、
    // .claude/ 这些真实存在的点目录一并放过，形成整片死链盲区。
    "^\\.\\.?/",
    "^/",
    "^[A-Za-z]:[\\\\/]",
    // .env 通常被 gitignore，新检出里可能不存在，作为路径引用会误报。
    "^\\.env$",
    "[<>*{}]",
    "\\.\\.\\.",
    "::"
    // 不要在这里整体放过含空白的 token：那会让 `docs/我的 文档.md` 这类路径整条不检查，
    // 形成一片死链盲区。含空白的 token 由守卫第 3 项「整条 → 切片」两级判定处理。
  ],
  bareLookupDirs: ["", "docs/"],
  indexRefPrefixes: [],
  optionalPrefixes: [],
  statusScanDirs: null,
  statusScanIgnorePatterns: ["历史归档", "归档", "archive", "CHANGELOG", "node_modules"],
  checkGitFreshness: true,
  assertFrontmatterCoverage: true,
  // 工具自管的注入块（如 CodeGraph）：[[开始标记, 结束标记], …]。
  managedBlockMarkers: []
};

/** 取 `--flag value` 形式的参数。 */
export function argValue(argv, flag, fallback) {
  const i = argv.indexOf(flag);
  return i >= 0 && argv[i + 1] ? argv[i + 1] : fallback;
}

/** 加载项目配置：--config → <root>/doc-guard.config.json → tools/ → .doc-guard.config.json。 */
export function loadProjectConfig(toolName, argv) {
  const ROOT = resolve(argValue(argv, "--root", process.cwd()));
  const candidates = [
    argValue(argv, "--config", null),
    "doc-guard.config.json",
    "tools/doc-guard.config.json",
    ".doc-guard.config.json"
  ].filter(Boolean);
  const configPath = candidates.map((p) => (isAbsolute(p) ? p : join(ROOT, p))).find((p) => existsSync(p));
  if (!configPath) {
    console.error(`${toolName}：在 ${ROOT} 找不到配置（尝试过 ${candidates.join(" / ")}）。先跑 doc-init.mjs 初始化。`);
    process.exit(2);
  }
  const raw = JSON.parse(readFileSync(configPath, "utf8"));
  const cfg = { ...DEFAULTS, ...raw };
  // 分层派生默认：只有配置里完全没写 indexDoc 时才按 layers 推导，
  // 显式写 null/"" 表示「本项目没有索引层」。
  if (!("indexDoc" in raw)) cfg.indexDoc = cfg.layers >= 2 ? "docs/状态索引.md" : null;
  if (!("archiveDocs" in raw)) cfg.archiveDocs = cfg.layers >= 3 ? ["docs/历史归档.md"] : [];
  return { ROOT, configPath, cfg };
}

// ── 文本归一化 ───────────────────────────────────────────────
export const normalize = (text) => text.replace(/^\uFEFF/, "").replace(/\r\n?/g, "\n");
export const readNormalized = (abs) => normalize(readFileSync(abs, "utf8"));

/** 剥掉链接末尾的 `:12` / `:12-30` 行号选择器。 */
export const stripSelector = (token) => token.replace(/:\d+(?:-\d+)?$/, "");

/** 去掉状态单元格上的 markdown 装饰（反引号/粗体）：否则 `` `实施中` `` 会被静默跳过。 */
export const undecorate = (cell) => cell.replace(/^[`*_\s]+|[`*_\s]+$/g, "");

/** 切一行表格：`| a | b |` → ["", "a", "b", ""]。 */
export const splitRow = (line) => line.split("|").map((c) => c.trim());
export const isSeparatorRow = (line) => /^\s*\|[\s:|-]+\|\s*$/.test(line);

// ── frontmatter ──────────────────────────────────────────────
export function parseFrontmatter(text) {
  const t = normalize(text);
  const m = /^\s*---\n([\s\S]*?)\n---(?:\n|$)/.exec(t);
  if (!m) return null;
  const fields = {};
  for (const line of m[1].split("\n")) {
    const kv = /^([A-Za-z_][A-Za-z0-9_-]*):\s*(.*)$/.exec(line.trim());
    if (kv) fields[kv[1]] = kv[2].replace(/^["']|["']$/g, "").trim();
  }
  return fields;
}

/** 递归列出相对目录下的 *.md（跳过点文件/点目录）。 */
export function listMarkdown(ROOT, dirRel) {
  const abs = join(ROOT, dirRel);
  if (!existsSync(abs)) return [];
  const out = [];
  for (const e of readdirSync(abs, { withFileTypes: true })) {
    if (e.name.startsWith(".")) continue;
    const rel = `${dirRel}/${e.name}`;
    if (e.isDirectory()) out.push(...listMarkdown(ROOT, rel));
    else if (e.name.endsWith(".md")) out.push(rel);
  }
  return out;
}

// ── 状态表解析 ───────────────────────────────────────────────
/**
 * 解析状态表行。两种模式：
 *   ① 表头模式（首选）：按**表头列名**定位状态列 / 方案列 / 文档列。加序号列、调整列序都不失效。
 *   ② 启发式（表头不可识别时兜底）：取整行里第一个恰好等于合法状态词的单元格。
 * 返回的每行带 lineIndex 与 statusIndex —— 同步器要靠这两个下标原地改单元格。
 */
export function parseStatusRows(text, statuses) {
  const all = normalize(text).split("\n");
  let cols = null;
  const rows = [];
  const tableLines = [];
  const headerLines = [];
  const statusTableLines = []; // 只统计「表头含状态列」的那张表，避免把文档里其它表格算进未识别行
  for (let i = 0; i < all.length; i += 1) {
    const line = all[i];
    if (!line.trimStart().startsWith("|")) {
      cols = null;
      continue;
    }
    if (isSeparatorRow(line)) continue;
    tableLines.push(i);
    if (cols) statusTableLines.push(i);
    const cells = splitRow(line);
    // 表头行：本行含「状态」且下一行是分隔行。
    if (cells.some((c) => /状态/.test(c)) && isSeparatorRow(all[i + 1] ?? "")) {
      headerLines.push(i);
      statusTableLines.push(i);
      cols = {
        status: cells.findIndex((c) => /状态/.test(c)),
        plan: cells.findIndex((c) => /方案|名称|事项|主题/.test(c)),
        doc: cells.findIndex((c) => /文档|落地位置|位置|路径/.test(c))
      };
      continue;
    }
    const row = buildRow(cells, cols, statuses);
    if (row) rows.push({ ...row, lineIndex: i, cells, statusIndex: row.statusIndex });
  }
  return { rows, tableLines, headerLines, statusTableLines, cols };
}

function buildRow(cells, cols, statuses) {
  if (cells.length < 4) return null;
  if (cols) {
    const status = undecorate(cells[cols.status] ?? "");
    if (!statuses.includes(status)) return null;
    return {
      status,
      statusIndex: cols.status,
      plan: cols.plan >= 0 ? undecorate(cells[cols.plan] ?? "") : "",
      docCell: cols.doc >= 0 ? cells[cols.doc] ?? "" : ""
    };
  }
  let statusIndex = -1;
  for (let i = 1; i < cells.length; i += 1) {
    if (statuses.includes(undecorate(cells[i]))) {
      statusIndex = i;
      break;
    }
  }
  if (statusIndex === -1) return null;
  const rest = cells.slice(statusIndex + 1);
  const docCell = rest.find((c) => /\.md\b/.test(c)) ?? "";
  const planCell = rest.find((c) => c && !/\.md\b/.test(c) && !/^\[/.test(c)) ?? rest[0] ?? "";
  return { status: undecorate(cells[statusIndex]), statusIndex, plan: planCell, docCell };
}

/** 用 index_row 收窄到本方案真正归属的那一行：先按「方案」列完全相等，再退化为子串；都匹配不到时退回按文档名匹配。 */
export function narrowRows(rows, fields, base) {
  const byDoc = rows.filter((row) => row.docCell.includes(base));
  const key = fields.index_row;
  if (!key) return byDoc;
  const exact = rows.filter((row) => row.plan === key);
  const narrowed = exact.length > 0 ? exact : rows.filter((row) => row.plan.includes(key));
  return narrowed.length > 0 ? narrowed : byDoc;
}

/**
 * 原地替换一行的状态单元格，保留原有空白与 markdown 装饰（`实施中` → `已落地` 仍是反引号包裹）。
 * 只在原单元格「去装饰后」恰好是状态词时调用，因此不会误伤备注文字。
 */
export function rewriteStatusCell(line, statusIndex, newStatus) {
  const parts = line.split("|"); // 与 splitRow 同一套切分，下标一一对应
  const cell = parts[statusIndex];
  const m = /^(\s*)([`*_]*)([\s\S]*?)([`*_]*)(\s*)$/.exec(cell);
  if (!m) return line;
  parts[statusIndex] = `${m[1]}${m[2]}${newStatus}${m[4]}${m[5]}`;
  return parts.join("|");
}

// ── git：日期新鲜度检查的取数层 ─────────────────────────────
// 设计要点：
// 1) 合批。逐个文档 `git log -1` 是 N 次进程创建（Windows 上每次 25–40 ms，129 文档就是 3–5 s），
//    改成一次 `git log` 遍历历史、边走边建「文件 → 最后提交日」表，之后全部走内存 Map。
//    代价从「文档数 × 进程成本」变成「历史提交数」，所以历史规模巨大时要换招（见 gitDateMap 的兜底）。
// 2) `%cI` 而不是 `%cs`：`%cs` 用的是**读的人**的本地时区，跨时区/跨午夜会算出明天 → 假失败；
//    `%cI` 带提交自身的偏移，取前 10 位即是「提交者那天的日期」，与在哪台机器上跑无关。
// 3) `-z` + `--name-only`：名字以 NUL 分隔，中文/空格/引号一律不做转义，省掉一整类解析坑。

function gitRun(ROOT, args) {
  return execFileSync("git", args, {
    cwd: ROOT,
    encoding: "utf8",
    maxBuffer: 1 << 28,
    stdio: ["ignore", "pipe", "ignore"]
  });
}

export function gitAvailable(ROOT) {
  try {
    gitRun(ROOT, ["rev-parse", "--is-inside-work-tree"]);
    return true;
  } catch {
    return false;
  }
}

/**
 * 一次 `git log` 建出「相对路径 → 最后提交日期（YYYY-MM-DD）」表。
 * 只遍历 pathspecs 涉及的历史；不传则取全部（大仓库慎用）。
 */
export function gitDateMap(ROOT, pathspecs = []) {
  const args = ["log", "--no-merges", "--format=%x1e%cI", "--name-only", "-z"];
  if (pathspecs.length > 0) args.push("--", ...pathspecs);
  const out = gitRun(ROOT, args);
  const map = new Map();
  for (const chunk of out.split("\x1e")) {
    if (!chunk) continue;
    const parts = chunk.split("\0");
    const iso = (parts.shift() ?? "").trim();
    if (!iso) continue;
    const day = iso.slice(0, 10); // 提交者本地日期，机器无关
    for (let i = 0; i < parts.length; i += 1) {
      const name = parts[i].replace(/^\n/, "").trim();
      if (!name) continue;
      // git log 新提交在前：某个路径第一次出现就是它的最后提交，先到先得。
      if (!map.has(name)) map.set(name, day);
    }
  }
  return map;
}

/** 兜底：合批表里没有该路径（新建未提交、或 pathspec 没覆盖到）时，退回单文件查询。 */
export function gitLastCommitDate(ROOT, rel) {
  try {
    const iso = gitRun(ROOT, ["log", "-1", "--format=%cI", "--", rel]).trim();
    return iso ? iso.slice(0, 10) : null;
  } catch {
    return null;
  }
}

/** 暂存区改动文件列表（--staged 增量模式用）。改名取新路径，删除的不查（文件已不存在）。 */
export function gitStagedFiles(ROOT) {
  try {
    const out = gitRun(ROOT, ["diff", "--cached", "--name-only", "-z", "--diff-filter=ACMR"]);
    return out.split("\0").map((s) => s.trim()).filter(Boolean);
  } catch {
    return null;
  }
}
