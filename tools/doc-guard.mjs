#!/usr/bin/env node
/**
 * doc-guard —— 项目文档治理守卫（配置化，可跨项目复用）。
 *
 * 检查项（10 项，全部由 doc-governance 的三条原则推导）：
 *   1. 入口文件体积 ≤ budgetBytes（工具自管的注入块可用 managedBlockMarkers 排除）
 *   2. 入口文件单行 ≤ lineCharLimit 字（同上排除）
 *   3. 入口文件引用的路径必须存在（默认「不靠白名单」：任何看起来像仓库内相对路径的 token 都检查）
 *   4. 入口文件必需章节齐全 + 必须链接索引与归档文档
 *   5. 治理目录下每个 *.md 必须被入口或索引登记（子目录可整目录登记；豁免模式仅告警）
 *   6. 索引文档内引用的路径必须存在
 *   7. 方案文档 frontmatter 的 status 必须与入口行、索引行逐一一致
 *   8. metadata_synced 不得早于该文档最后一次 git 提交日期
 *   9. 【覆盖率断言】带 frontmatter 的方案文档必须全部解析成功；解析数 < 带 frontmatter 的文件数即失败。
 *      —— 行尾 CRLF、BOM、前置空行都会让第 7/8 项静默跳过，本项把「静默降级」变成硬失败。
 *  10. 【状态扫描】所有被扫描文档中「提到方案名并断言状态」的位置，状态必须与真源一致。
 *      —— 不靠枚举位置，而靠一条规则覆盖全部文档，因此新增文档无需改配置。
 *
 * 用法：
 *   node doc-guard.mjs [--root <项目目录>] [--config <配置文件>]
 *   配置查找顺序：--config → <root>/doc-guard.config.json → <root>/tools/doc-guard.config.json → <root>/.doc-guard.config.json
 *
 * 退出码：0 = 通过（可有告警/跳过）；1 = 有失败项；2 = 配置或入口缺失（用法错误）。
 */

import { existsSync, readFileSync, readdirSync, statSync } from "node:fs";
import { join } from "node:path";
import {
  loadProjectConfig,
  normalize,
  readNormalized,
  stripSelector,
  undecorate,
  splitRow,
  isSeparatorRow,
  parseFrontmatter,
  listMarkdown as listMarkdownAt,
  parseStatusRows,
  narrowRows,
  gitAvailable,
  gitDateMap,
  gitLastCommitDate,
  gitStagedFiles
} from "./doc-lib.mjs";

const { ROOT, cfg } = loadProjectConfig("doc-guard", process.argv.slice(2));
const {
  entry = "AGENTS.md",
  budgetBytes = 32768,
  lineCharLimit = 400,
  requiredSections = [],
  // 分层派生（indexDoc / archiveDocs）已在 doc-lib 里按 layers 统一算好，这里直接用。
  indexDoc,
  archiveDocs,
  planDir = "docs",
  planExemptPatterns = [],
  statuses = ["规划中", "实施中", "部分落地", "已落地", "只读取证"],
  metaStatusField = "status",
  metaDateField = "metadata_synced",
  // 死链前缀白名单。默认空数组 = 不靠白名单：任何看起来像仓库内相对路径的 token 都会被检查。
  linkRootPrefixes = [],
  // 除白名单外，自动把「确实存在的顶层目录」当作可检查前缀（避免逐项目手写枚举）。
  autoDetectLinkPrefixes = true,
  // 明确不检查的 token（正则字符串数组）：URL、命令、占位符等。
  linkIgnorePatterns = [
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
    // 形成一片死链盲区。含空白的 token 由第 3 项主流程「整条 → 切片」两级判定。
  ],
  bareLookupDirs = ["", "docs/"],
  indexRefPrefixes = [],
  optionalPrefixes = [],
  // 状态扫描（第 10 项）：扫哪些目录下的 Markdown。默认 = 方案目录 + 索引所在目录。
  statusScanDirs = null,
  statusScanIgnorePatterns = ["历史归档", "归档", "archive", "CHANGELOG", "node_modules"],
  checkGitFreshness = true,
  // 覆盖率断言（第 9 项）是否开启。默认开启——静默降级是这套守卫最大的风险。
  assertFrontmatterCoverage = true,
  // 工具自管的注入块（CodeGraph 之类，写进 AGENTS.md 后不受你控制）：[["开始标记", "结束标记"], …]。
  // 只把它们排除在第 1、2 项（体积 / 单行）之外；第 3/6/10 项照旧看全文——
  // 排除是为了不误报体积，不是把区块里的死链一起盖住。默认空数组 = 不排除任何内容。
  managedBlockMarkers = []
} = cfg;

const failures = [];
const notes = [];
const fail = (m) => failures.push(m);
const ignorePatterns = linkIgnorePatterns.map((p) => new RegExp(p));

const ENTRY = join(ROOT, entry);
if (!existsSync(ENTRY)) {
  console.error(`doc-guard：入口文件不存在：${entry}`);
  process.exit(2);
}
// 行尾/BOM 归一化（normalize / readNormalized）在 doc-lib 里，守卫与同步器共用同一套规则。
const rawText = readFileSync(ENTRY, "utf8");
const source = readNormalized(ENTRY);
const bytes = statSync(ENTRY).size;
const lines = source.split("\n");

// ── 受管区块（工具自管的注入块，如 CodeGraph）────────────────
// 只排除第 1、2 项；死链与状态扫描照旧走全文。
for (const pair of managedBlockMarkers) {
  if (!Array.isArray(pair) || pair.length !== 2 || !pair.every((m) => typeof m === "string" && m.trim())) {
    console.error(
      `doc-guard：managedBlockMarkers 配置非法，应为 [["开始标记", "结束标记"], …]，收到 ${JSON.stringify(pair)}`
    );
    process.exit(2);
  }
}
/** 返回 [start, end) 区间（含结束标记本身）。标记不成对时只提示、不排除——那通常是重复注入。 */
function findManagedRegions(text) {
  const regions = [];
  const notices = [];
  for (const [startMark, endMark] of managedBlockMarkers) {
    let from = 0;
    let seen = 0;
    for (;;) {
      const s = text.indexOf(startMark, from);
      if (s === -1) break;
      seen += 1;
      const e = text.indexOf(endMark, s + startMark.length);
      if (e === -1) {
        notices.push(
          `受管区块 ${startMark} 有开始标记但找不到结束标记：本处不排除。工具在标记不成对时会整块追加到末尾，先确认是否重复注入。`
        );
        from = s + startMark.length;
        continue;
      }
      regions.push([s, e + endMark.length]);
      from = e + endMark.length;
    }
    if (seen > 1) notices.push(`受管区块 ${startMark} 在 ${entry} 中出现 ${seen} 次：疑似重复注入，体积会悄悄翻倍。`);
  }
  return { regions, notices };
}
/** 把区块挖空但保留换行：行号与行↔内容的对应关系不变，不会把前后行粘成一行。 */
function blankManagedRegions(text, regions) {
  if (regions.length === 0) return text;
  let out = "";
  let cursor = 0;
  for (const [s, e] of regions) {
    out += text.slice(cursor, s) + text.slice(s, e).replace(/[^\n]/g, "");
    cursor = e;
  }
  return out + text.slice(cursor);
}
const rawRegions = findManagedRegions(rawText);
for (const notice of rawRegions.notices) notes.push(notice);
const managedBytes = rawRegions.regions.reduce((sum, [s, e]) => sum + Buffer.byteLength(rawText.slice(s, e), "utf8"), 0);
const countedBytes = bytes - managedBytes;
const checkLines = blankManagedRegions(source, rawRegions.regions).split("\n");

// ── 1. 体积预算 ─────────────────────────────────────────────
if (countedBytes > budgetBytes) {
  fail(
    `${entry} 体积 ${countedBytes} B 超过预算 ${budgetBytes} B${
      managedBytes > 0 ? `（已排除受管区块 ${managedBytes} B）` : ""
    }：把「验证记录 / 样本号 / 提交号 / 逐条 DoD / 历史流水账」迁到 ${indexDoc ?? "docs/ 下的方案文档"}。`
  );
}

// ── 2. 单行上限 ─────────────────────────────────────────────
let maxLineChars = 0;
let maxLineNo = 0;
checkLines.forEach((line, index) => {
  const chars = [...line].length;
  if (chars > maxLineChars) {
    maxLineChars = chars;
    maxLineNo = index + 1;
  }
  if (chars > lineCharLimit) {
    fail(`${entry}:${index + 1} 单行 ${chars} 字超过 ${lineCharLimit} 字上限：${line.slice(0, 80)}…`);
  }
});

// ── 3. 入口引用存活 ─────────────────────────────────────────
// 不再要求逐项目枚举业务目录。判定顺序：
//   ① 被 linkIgnorePatterns 排除（URL / 命令 / 占位符 / 别名 / 绝对路径）→ 不查
//   ② 命中 linkRootPrefixes 显式白名单 → 查
//   ③ 顶层目录真实存在（autoDetectLinkPrefixes）→ 查
//   ④ 末段带文件扩展名 → 查（兜底：连目录本身都不存在的引用，正是最该报的死链）
// ④ 是关键：只看「存在的目录」会漏掉「整条路径都不存在」这类最严重的死链。
const topLevelDirs = existsSync(ROOT)
  ? readdirSync(ROOT, { withFileTypes: true })
      .filter((e) => e.isDirectory() && !e.name.startsWith("."))
      .map((e) => `${e.name}/`)
  : [];
const FILE_EXT_RE =
  /\.(md|markdown|mdx|json|jsonc|ya?ml|toml|ini|cfg|conf|env|lock|js|mjs|cjs|ts|tsx|jsx|vue|svelte|py|go|rs|java|kt|kts|cs|rb|php|sh|ps1|bat|cmd|sql|prisma|css|scss|sass|less|html|htm|txt|log|xml|proto|graphql|gql|ipynb|csv|tsv|xlsx|docx|png|jpe?g|svg|gif|webp|ico|woff2?|ttf)$/i;
function isCheckablePath(token) {
  if (!token || ignorePatterns.some((re) => re.test(token))) return false;
  if (token.includes("://")) return false;
  // 裸文件名（无 /）按文档扩展名判定，去 bareLookupDirs 里找。
  if (!token.includes("/")) return /\.(md|json|ya?ml|xlsx)$/.test(token);
  if (linkRootPrefixes.some((p) => token.startsWith(p))) return true;
  if (autoDetectLinkPrefixes) {
    const top = `${token.split("/")[0]}/`;
    if (topLevelDirs.includes(top)) return true;
  }
  const last = token.replace(/\/+$/, "").split("/").pop() ?? "";
  return FILE_EXT_RE.test(last);
}
let checkedLinks = 0;
function checkToken(token) {
  if (!isCheckablePath(token)) return;
  if (optionalPrefixes.some((p) => token.startsWith(p))) {
    const top = token.split("/")[0];
    if (!existsSync(join(ROOT, top))) {
      notes.push(`跳过（本机无 ${top}/）：${token}`);
      return;
    }
  }
  checkedLinks += 1;
  if (existsSync(join(ROOT, token))) return;
  if (!token.includes("/") && bareLookupDirs.some((dir) => existsSync(join(ROOT, dir, token)))) return;
  fail(`${entry} 引用的路径不存在：${token}`);
}
for (const match of source.matchAll(/`([^`\n]+)`/g)) {
  const raw = stripSelector(match[1].trim());
  if (!/\s/.test(raw)) {
    checkToken(raw);
    continue;
  }
  // 含空白的 token 两级判定：整条存在即通过（真实路径允许带空格）；整条不存在再按空白切片，
  // 逐段当作独立引用检查。既不再「整条放过」，也不会误伤 `docs/a b.md` 这种正确写法。
  if (isCheckablePath(raw) && existsSync(join(ROOT, raw))) {
    checkedLinks += 1;
    continue;
  }
  for (const fragment of raw.split(/\s+/)) {
    if (fragment.length > 2) checkToken(fragment);
  }
}

// ── 4. 章节完整 + 必须链接索引/归档 ──────────────────────────
for (const section of requiredSections) {
  if (!lines.some((line) => line.startsWith(section))) fail(`${entry} 缺少必需章节：${section}`);
}
const layerDocs = [indexDoc, ...archiveDocs].filter(Boolean);
for (const doc of layerDocs) {
  if (!existsSync(join(ROOT, doc))) fail(`索引/归档文档不存在：${doc}`);
  else if (statSync(join(ROOT, doc)).size === 0) fail(`索引/归档文档为空：${doc}`);
  if (!source.includes(doc)) fail(`${entry} 必须链接索引/归档文档：${doc}`);
}

// ── 5. 治理目录登记覆盖 + 6. 索引内引用存活 ──────────────────
const indexText = indexDoc && existsSync(join(ROOT, indexDoc)) ? readNormalized(join(ROOT, indexDoc)) : "";
const listMarkdown = (dir) => listMarkdownAt(ROOT, dir);

// 方案目录不存在时 listMarkdown 返回 []，会让第 5/7/9/10 项全部「因为没有文件」而通过。
// 这类静默全绿比报错危险得多：直接判失败。
if (!existsSync(join(ROOT, planDir))) {
  fail(
    `方案目录不存在：${planDir}（配置项 planDir）——登记覆盖、frontmatter 一致性、覆盖率断言、状态扫描都会因为「没有文件」而静默通过。`
  );
}
const planFiles = listMarkdown(planDir);
let registered = 0;
const orphanPlans = [];
for (const rel of planFiles) {
  const base = rel.slice(rel.lastIndexOf("/") + 1);
  const parent = rel.slice(0, rel.lastIndexOf("/"));
  const byDir = parent !== planDir && (indexText.includes(`${parent}/`) || source.includes(`${parent}/`));
  const named = indexText.includes(base) || source.includes(base);
  if (named || byDir) {
    registered += 1;
    continue;
  }
  if (planExemptPatterns.some((p) => new RegExp(p).test(base))) {
    orphanPlans.push(rel);
    continue;
  }
  fail(
    `${rel} 未登记：在 ${indexDoc ?? entry} 加一行（状态 / 设计文档 / 一句话结论），或在 ${entry} 引用；废弃文档登记进归档节。`
  );
}
for (const rel of orphanPlans) notes.push(`豁免文档（仅告警）：${rel}`);

let indexRefs = 0;
if (indexText) {
  const indexPrefixes = indexRefPrefixes.length > 0 ? indexRefPrefixes : topLevelDirs;
  for (const match of indexText.matchAll(/`([^`\n]+)`/g)) {
    const token = stripSelector(match[1].trim());
    if (ignorePatterns.some((re) => re.test(token))) continue;
    if (!token.includes("/")) continue;
    if (!indexPrefixes.some((p) => token.startsWith(p))) continue;
    indexRefs += 1;
    if (!existsSync(join(ROOT, token))) fail(`${indexDoc} 引用的路径不存在：${token}`);
  }
}

// ── 7 + 8 + 9. frontmatter 一致性 / 新鲜度 / 覆盖率断言 ───────
// parseFrontmatter / parseStatusRows / buildRow / narrowRows / undecorate 都在 doc-lib 里，
// 与 doc-sync 共用同一套「哪一行属于哪个方案、状态在第几列」的判定。
//
// 第 8 项（新鲜度）的取数策略：
// - 合批：一次 `git log` 建「文件 → 最后提交日」表，避免每个文档一次进程创建（129 文档省 3–5 s）。
// - `--staged`：只对暂存区里的文档查新鲜度；其余跳过并打提示（pre-commit 场景，别人改的文档不归本次提交负责）。
// - 合批表里没有的路径（新建未提交）才退回单进程查询，并计数，便于发现「合批没覆盖到」。
const stagedMode = process.argv.includes("--staged");
const gitPhaseStart = performance.now();
const freshnessActive = checkGitFreshness && gitAvailable(ROOT);
if (checkGitFreshness && !freshnessActive) {
  notes.push("当前目录不是 git 仓库：metadata_synced 新鲜度检查（第 8 项）本次未生效。");
}

let freshnessMap = null;
let stagedSet = null;
let gitSingleCalls = 0;
let freshnessSkipped = 0;
if (freshnessActive) {
  try {
    // pathspec 限定到 planDir：只遍历涉及方案文档的历史，历史再长也不会全库扫。
    freshnessMap = gitDateMap(ROOT, [planDir]);
  } catch {
    freshnessMap = null;
    notes.push("git log 合批取数失败，退回逐文件查询（性能下降但结果一致）。");
  }
  if (stagedMode) {
    const staged = gitStagedFiles(ROOT);
    if (staged === null) {
      notes.push("--staged：读取暂存区失败，本次按全量校验。");
    } else {
      stagedSet = new Set(staged.map((p) => p.replace(/\\/g, "/")));
    }
  }
}

/** 返回 'YYYY-MM-DD' / null（无提交记录）/ undefined（--staged 下不属于本次改动，跳过检查）。 */
function lastCommitDate(rel) {
  if (stagedSet && !stagedSet.has(rel)) {
    freshnessSkipped += 1;
    return undefined;
  }
  if (freshnessMap && freshnessMap.has(rel)) return freshnessMap.get(rel);
  gitSingleCalls += 1;
  return gitLastCommitDate(ROOT, rel);
}

// 解析结果带 lineIndex / statusIndex，doc-sync 用同一份解析原地改状态单元格。
const entryRows = parseStatusRows(source, statuses).rows;
const indexRows = parseStatusRows(indexText, statuses).rows;

const frontmatterFiles = [];
const parsedFrontmatter = new Map();
for (const rel of planFiles) {
  const text = readNormalized(join(ROOT, rel));
  if (/^\s*---\n/.test(text)) frontmatterFiles.push(rel);
  const fields = parseFrontmatter(text);
  if (fields) parsedFrontmatter.set(rel, fields);
}

let metaChecked = 0;
let metaRows = 0;
const statusTruth = new Map(); // base 文件名 -> { status, rel }
for (const rel of planFiles) {
  const fields = parsedFrontmatter.get(rel);
  if (!fields) continue;
  const base = rel.slice(rel.lastIndexOf("/") + 1);
  const status = fields[metaStatusField];
  if (!statuses.includes(status)) {
    fail(`${rel} frontmatter ${metaStatusField} 非法：${status ?? "(缺失)"}（应为 ${statuses.join(" / ")}）`);
  }
  const synced = fields[metaDateField];
  if (!/^\d{4}-\d{2}-\d{2}$/.test(synced ?? "")) {
    fail(`${rel} frontmatter ${metaDateField} 缺失或非 YYYY-MM-DD：${synced ?? "(缺失)"}`);
  } else if (freshnessActive) {
    const commitDate = lastCommitDate(rel);
    if (commitDate && synced < commitDate) {
      fail(
        `${rel} 元数据过期：${metaDateField}=${synced} < 最后提交 ${commitDate}；改过文档后请 bump 日期并同步 ${
          indexDoc ?? entry
        } 与 ${entry} 的状态。`
      );
    }
  }
  for (const row of narrowRows(entryRows, fields, base)) {
    metaRows += 1;
    if (row.status !== status) {
      fail(`${rel} frontmatter ${metaStatusField}=${status} 与 ${entry} 行「${row.plan}」的 ${row.status} 不一致。`);
    }
  }
  if (indexDoc) {
    const matched = narrowRows(indexRows, fields, base);
    if (matched.length === 0) {
      // 诊断：若索引里其实提到了这个文档，只是状态词不在取值表里（写成"进行中"这类近义词），
      // 「找不到对应行」这个结论会把人引向错误方向，这里直接点出来。
      const mentioned = indexText.includes(base);
      const hint = mentioned
        ? `注意：${indexDoc} 里确实提到了 ${base}，但那一行的状态列不是合法取值（${statuses.join(" / ")}）。` +
          `守卫优先按表头「状态」列定位；表头缺失时才退回启发式，近义词会让整行不被识别。`
        : `请在 ${indexDoc} 为它加一行状态记录。`;
      fail(`${rel} 的 frontmatter 在 ${indexDoc} 找不到对应行（index_row=${fields.index_row ?? base}）。${hint}`);
    }
    for (const row of matched) {
      metaRows += 1;
      if (row.status !== status) {
        fail(
          `${rel} frontmatter ${metaStatusField}=${status} 与 ${indexDoc} 行「${row.plan.slice(0, 30)}…」的 ${row.status} 不一致。`
        );
      }
    }
  }
  metaChecked += 1;
  if (statuses.includes(status)) statusTruth.set(base, { status, rel });
}
const gitPhaseMs = performance.now() - gitPhaseStart;
if (freshnessSkipped > 0) {
  notes.push(`--staged：${freshnessSkipped} 个文档不在暂存区，跳过了新鲜度检查（其余项照常校验）。`);
}
if (gitSingleCalls > 0 && freshnessMap) {
  notes.push(`${gitSingleCalls} 个文档不在合批结果里（多为新建未提交），已退回单文件查询。`);
}

// ── 9. 覆盖率断言：带 frontmatter 的文档必须全部解析成功 ──────
if (assertFrontmatterCoverage) {
  for (const rel of frontmatterFiles) {
    if (parsedFrontmatter.has(rel)) continue;
    fail(
      `${rel} 看起来有 frontmatter（以 --- 开头）但解析失败：检查分隔符是否成对、字段是否为 key: value。` +
        `（行尾 CRLF 与 BOM 已自动兼容，不再是理由。）`
    );
  }
  const claims = frontmatterFiles.length;
  if (claims > 0 && metaChecked < claims) {
    fail(
      `frontmatter 覆盖率不足：${claims} 个文档带 frontmatter，只有 ${metaChecked} 个通过校验。` +
        `不要让它静默降级——这通常意味着解析或表格定位失效。`
    );
  }
  if (claims > 0 && metaRows === 0) {
    fail(
      `frontmatter 一致性校验覆盖 0 行：${claims} 个文档带 frontmatter，却在 ${entry}${
        indexDoc ? ` / ${indexDoc}` : ""
      } 里找不到任何对应状态行。请确认状态表表头含「状态」列（守卫优先按表头列名定位，表头缺失才退回启发式）。`
    );
  }
}

// ── 10. 状态扫描：任何提到方案名并断言状态的位置都必须与真源一致 ──
// 契约是「面」而不是「点」：不枚举文件，而是一条规则覆盖所有治理文档。
// 凡命中「方案名 + 合法状态词」同现的句子，其状态必须等于该方案的真源状态；
// 新增文档会被自动纳入，无需改配置。
if (statusTruth.size > 0) {
  const indexDir = indexDoc ? indexDoc.replace(/\/[^/]+$/, "") : null;
  const scanDirs = statusScanDirs ?? [...new Set([planDir, indexDir].filter(Boolean))];
  // 入口文件必须进扫描集：它是所有治理文档里最需要与真源一致的那一份，
  // 而它通常不在 scanDirs 之下——过去因此整份免检（表格行由第 7 项比对，散文断言由本项比对）。
  const scanFiles = [...new Set([...scanDirs.flatMap((d) => listMarkdown(d)), entry])];
  const ignoreRe = statusScanIgnorePatterns.map((p) => new RegExp(p));
  const escape = (s) => s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const names = [...statusTruth.keys()].map((base) => escape(base.replace(/\.md$/, "")));
  const statusAlt = statuses.map(escape).join("|");
  const nameAlt = names.join("|");
  const forward = new RegExp(`(${nameAlt})[^\\n]{0,120}?(${statusAlt})`, "g");
  const backward = new RegExp(`(${statusAlt})[^\\n]{0,40}?(${nameAlt})`, "g");
  const entryBase = entry.slice(entry.lastIndexOf("/") + 1);
  let claimsChecked = 0;
  const seen = new Set();
  for (const rel of scanFiles) {
    const base = rel.slice(rel.lastIndexOf("/") + 1);
    if (ignoreRe.some((re) => re.test(rel))) continue;
    // 入口文件：表格行已在第 7 项按行逐一比对，这里跳过以免重复报错；
    // 但入口的**散文**断言（「XX 方案已落地」这种句子）过去整份跳过，等于入口成了唯一免检区，
    // 因此只跳过表格行，正文照样扫描。
    const skipTableRows = base === entryBase;
    const text = readNormalized(join(ROOT, rel));
    text.split("\n").forEach((line, idx) => {
      if (skipTableRows && line.trimStart().startsWith("|")) return;
      for (const re of [forward, backward]) {
        re.lastIndex = 0;
        let m;
        while ((m = re.exec(line)) !== null) {
          const a = m[1];
          const b = m[2];
          const name = statuses.includes(a) ? b : a;
          const claimed = statuses.includes(a) ? a : b;
          const truth = statusTruth.get(`${name}.md`);
          if (!truth) continue;
          const key = `${rel}:${idx + 1}:${name}:${claimed}`;
          if (seen.has(key)) continue;
          seen.add(key);
          claimsChecked += 1;
          if (truth.rel === rel) continue; // 真源文档自身不参与比对
          if (claimed !== truth.status) {
            fail(
              `${rel}:${idx + 1} 对「${name}」断言状态「${claimed}」，但真源（${truth.rel} frontmatter）是「${truth.status}」。` +
                `同一事实只存一处：改这里，或改真源。`
            );
          }
        }
      }
    });
  }
  notes.push(`状态扫描：覆盖 ${scanFiles.length} 个文档，命中 ${claimsChecked} 处状态断言。`);
}

// ── 报告 ────────────────────────────────────────────────────
for (const note of notes) console.log(`[跳过] ${note}`);
const coverage =
  `${frontmatterFiles.length} 个带 frontmatter / ${planFiles.length} 个治理文档` +
  `${assertFrontmatterCoverage ? "" : "（覆盖率断言已关闭）"}`;
const metrics =
  `${entry} ${
    managedBytes > 0
      ? `计入 ${countedBytes} B + 受管区块 ${managedBytes} B（合计 ${bytes} B，预算 ${budgetBytes} B）`
      : `${bytes} B（预算 ${budgetBytes} B）`
  }，最长行 ${maxLineChars} 字（第 ${maxLineNo} 行，上限 ${lineCharLimit}），` +
  `引用 ${checkedLinks} 条，章节 ${requiredSections.length}/${requiredSections.length}，` +
  `治理文档 ${registered + orphanPlans.length}/${planFiles.length} 已处置（登记 ${registered} + 豁免 ${orphanPlans.length}），` +
  `索引引用 ${indexRefs} 条，方案元数据 ${metaChecked} 个 / 校验行 ${metaRows} 行，覆盖率 ${coverage}。`;
// 指标行无论成败都打印：失败时最需要它来区分「真漂移」与「表头/配置/解析失效」。
// 耗时与 git 调用数一起打：性能是"守卫能不能真的跑在每次提交前"的前提，
// 只报总耗时看不出是"该合批的还是没合"——gitCalls=1 就是合批生效的证据。
const gitCalls = (freshnessMap ? 1 : 0) + gitSingleCalls;
const perfLine = freshnessActive
  ? `；耗时 ${Math.round(performance.now())} ms（git 调用 ${gitCalls} 次${freshnessMap ? "，合批生效" : ""}，取数 ${Math.round(gitPhaseMs)} ms）`
  : `；耗时 ${Math.round(performance.now())} ms（未启用 git 新鲜度检查）`;
const metricsText = metrics.replace(/。\s*$/, "") + perfLine;
if (failures.length > 0) {
  console.error(`doc-guard 指标（失败态，供定位）：${metricsText}`);
  console.error(`\ndoc-guard 失败（${failures.length} 项）：`);
  for (const item of failures) console.error(`  ✗ ${item}`);
  process.exitCode = 1;
} else {
  console.log(`doc-guard 通过：${metricsText}`);
}
