#!/usr/bin/env node
/**
 * doc-sync —— 把「状态」从三份手写副本降成一份真源 + 两份投影。
 *
 * 解决的问题：frontmatter 的 status 是唯一真源，但状态索引行、入口摘要行都是**手写的副本**。
 * 改一次状态要改三处，漏一处就漂移；守卫只能事后罚单。本工具把另外两处改成**由脚本回填**：
 * 人只改 frontmatter，跑一次 doc-sync，第二、三处自动对齐。
 *
 * 它**只改状态单元格**，不动其它列，也不增删行：
 *   - 「方案名 / 设计文档 / 备注」这些列是人的判断，不是 frontmatter 能推导的，改它们属于人的工作；
 *   - 不增删行 ⇒ 表格体积、行序、手写批注全部保持原样，不会因为一次同步把文档重排一遍。
 * 新增方案时仍需人去表里加一行（doc-guard 第 5 项会提示），加完跑 doc-sync 即可。
 *
 * 判定规则与 doc-guard 共用 doc-lib（同一份「哪一行属于哪个方案、状态在第几列」的实现），
 * 所以不会出现「sync 说已同步、guard 说还漂移」这种自相矛盾。
 *
 * 用法：
 *   node doc-sync.mjs [--root <项目>] [--config <配置>] [--check] [--only index|entry|all]
 *   --check（等价 --dry-run）：只报告将改哪些行，不写文件；有差异时退出码 1（可直接进 CI / pre-commit）。
 *
 * 退出码：0 = 已一致（或已写入成功）；1 = --check 发现漂移；2 = 配置/文件缺失。
 */

import { existsSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import {
  loadProjectConfig,
  argValue,
  normalize,
  readNormalized,
  undecorate,
  parseFrontmatter,
  listMarkdown,
  parseStatusRows,
  narrowRows,
  rewriteStatusCell
} from "./doc-lib.mjs";

const argv = process.argv.slice(2);
const { ROOT, cfg } = loadProjectConfig("doc-sync", argv);
const checkOnly = argv.includes("--check") || argv.includes("--dry-run");
const only = argValue(argv, "--only", "all");
const { entry, indexDoc, planDir, statuses, metaStatusField, metaDateField } = cfg;

// ── 读真源：方案文档 frontmatter ─────────────────────────────
if (!existsSync(join(ROOT, planDir))) {
  console.error(`doc-sync：方案目录不存在：${planDir}（配置项 planDir）`);
  process.exit(2);
}
const planFiles = listMarkdown(ROOT, planDir);
const truths = []; // { rel, base, status, fields }
let withoutFrontmatter = 0;
for (const rel of planFiles) {
  const fields = parseFrontmatter(readNormalized(join(ROOT, rel)));
  if (!fields) {
    withoutFrontmatter += 1;
    continue;
  }
  const status = fields[metaStatusField];
  if (!statuses.includes(status)) {
    // 真源自身不合法：不用它去覆盖任何投影，交给 doc-guard 报错。
    continue;
  }
  truths.push({ rel, base: rel.slice(rel.lastIndexOf("/") + 1), status, fields });
}

// ── 目标文件 ─────────────────────────────────────────────────
const targets = [];
if (only !== "entry" && indexDoc && existsSync(join(ROOT, indexDoc))) targets.push({ rel: indexDoc, kind: "索引" });
if (only !== "index" && existsSync(join(ROOT, entry))) targets.push({ rel: entry, kind: "入口" });
if (targets.length === 0) {
  console.error(`doc-sync：没有可同步的目标文件（indexDoc=${indexDoc ?? "(未配置)"} / entry=${entry}）。`);
  process.exit(2);
}
const diagRel = targets[0]?.kind === "索引" ? targets[0].rel : entry;

const report = [];
const conflicts = [];
const unregistered = [];
const notes = [];

for (const target of targets) {
  const raw = readFileSync(join(ROOT, target.rel), "utf8");
  const hasBom = raw.startsWith("\uFEFF");
  const body = hasBom ? raw.slice(1) : raw;
  const eol = body.includes("\r\n") ? "\r\n" : "\n";
  const lines = normalize(body).split("\n");
  const { rows, statusTableLines, headerLines } = parseStatusRows(lines.join("\n"), statuses);

  // 未识别行：状态词不在取值表（写成"进行中"这类近义词）、或列数不足。同步器无法处理，必须说清楚。
  // 模板里的占位行（`<状态>` / `…`）不算——那是给人替换的骨架，不是漂移。
  const parsedIdx = new Set(rows.map((r) => r.lineIndex));
  const unparsed = statusTableLines
    .filter((i) => !headerLines.includes(i) && !parsedIdx.has(i))
    .filter((i) => !/[<…]/.test(lines[i])).length;
  if (unparsed > 0) {
    notes.push(
      `${target.rel}：有 ${unparsed} 行表格未被识别（状态词不在取值表 / 列数 < 4），doc-sync 无法同步这些行；` +
        `先按 doc-guard 第 7 项的错误信息把它们改成合法状态词。`
    );
  }

  // 建立「行 → 该行应有的状态」。多份文档命中同一行且真源不同 = 冲突，跳过该行并报告。
  const desired = new Map(); // lineIndex -> { status: string|null, claims: [{rel,status}] }
  for (const truth of truths) {
    for (const row of narrowRows(rows, truth.fields, truth.base)) {
      const cur = desired.get(row.lineIndex);
      if (!cur) {
        desired.set(row.lineIndex, { status: truth.status, claims: [{ rel: truth.rel, status: truth.status }] });
        continue;
      }
      cur.claims.push({ rel: truth.rel, status: truth.status });
      if (cur.status !== truth.status) cur.status = null;
    }
  }
  // 「找不到对应行」只在**索引**上诊断（没有索引时才退回入口）：入口 §5 是摘要层，按设计只收录部分方案，
  // 拿它逐条要求 129 个方案全部出现，等于把摘要层变成全量表。
  if (target.rel === diagRel) {
    for (const truth of truths) {
      if (narrowRows(rows, truth.fields, truth.base).length === 0) unregistered.push(truth.rel);
    }
  }

  let changed = 0;
  for (const row of rows) {
    const want = desired.get(row.lineIndex);
    if (!want) continue;
    if (want.status === null) {
      conflicts.push(
        `${target.rel}:${row.lineIndex + 1} 行「${row.plan.slice(0, 30)}」被多个方案文档命中且真源不同（${want.claims
          .map((c) => `${c.rel}=${c.status}`)
          .join(" / ")}）；给其中一个文档加 frontmatter index_row 收窄到自己的行。`
      );
      continue;
    }
    if (want.status === row.status) continue;
    const next = rewriteStatusCell(lines[row.lineIndex], row.statusIndex, want.status);
    if (next === lines[row.lineIndex]) continue;
    report.push(`${target.kind} ${target.rel}:${row.lineIndex + 1} 「${row.plan.slice(0, 30)}」${row.status} → ${want.status}`);
    lines[row.lineIndex] = next;
    changed += 1;
  }

  if (changed > 0 && !checkOnly) {
    writeFileSync(join(ROOT, target.rel), (hasBom ? "\uFEFF" : "") + lines.join(eol), "utf8");
  }
  target.changed = changed;
}

// ── 报告 ────────────────────────────────────────────────────
for (const item of report) console.log(`  ${item}`);
for (const item of notes) console.log(`[提示] ${item}`);
for (const item of conflicts) console.log(`[冲突] ${item}`);
if (unregistered.length > 0) {
  for (const rel of [...new Set(unregistered)]) {
    console.log(`[提示] ${rel} 在目标文件里找不到对应的状态行：去加一行（同步器不替你决定加在哪），或加 index_row 消歧。`);
  }
}

const scanned = `扫描 ${planFiles.length} 个方案文档（${truths.length} 个状态可用${withoutFrontmatter ? `，${withoutFrontmatter} 个无 frontmatter 不参与` : ""}）`;
const total = targets.reduce((sum, t) => sum + t.changed, 0);
const detail = targets.map((t) => `${t.kind} ${t.changed}`).join(" / ");

if (checkOnly) {
  if (total > 0) {
    console.error(`doc-sync --check：${scanned}，发现 ${total} 处漂移（未写入）：${detail}。跑一次 doc-sync 即可对齐。`);
    process.exitCode = 1;
  } else {
    console.log(`doc-sync --check：${scanned}，${targets.map((t) => t.kind).join(" + ")} 的状态行均与真源一致。`);
  }
} else if (total > 0) {
  console.log(`doc-sync：已更新 ${total} 行（${detail}）。${notes.length + conflicts.length > 0 ? "存在下述提示，请一并处理。" : ""}`);
} else {
  console.log(`doc-sync：${scanned}，无需改动（${targets.map((t) => t.kind).join(" + ")} 已与真源一致）。`);
}
