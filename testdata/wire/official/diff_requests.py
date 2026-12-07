"""对比官方 box-agent 与网关卡自身的 chat/completions 出站请求。

用法：
    python diff_requests.py                      # 只跑官方样本自检
    python diff_requests.py --mine MINE.jsonl    # 官方 vs 我方网关落盘
    python diff_requests.py --mine M --body      # 连 body 标量一起比

两侧输入都是同构 JSONL（每行一条请求记录）：
  官方 = testdata/wire/official/capture.jsonl（mitmproxy 抓的真机请求）
  我方 = shape_capture 落盘（data/wire/gateway/chat.jsonl）

比对口径（见 docs/方案/官方出站协议复刻.md）：
  - 头名大小写不敏感；Go 会把 x-stainless-* 规范成 X-Stainless-*，那是 Tier B 的事
  - Authorization / Cookie / X-RACCOON-Title 一律归一化后再比
  - UUID 形态的值归一化成 <uuid>（会话/回合 id 每次不同，比不出东西）
  - Content-Length 由 body 明文重算，官方样本与落盘都可能有压缩/明文差异
  - http_version 与 port 只展示不判定：官方是 h1，我方 h2 属已知差异（Tier B）
"""
import argparse
import json
import os
import re
import sys

UUID_RE = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", re.I)
# 官方响应头里的 X-Raccoon-Request-Id 是 16hex-8-4-4-12，比标准 UUID 长，单独归一
REQID_RE = re.compile(r"^[0-9a-f]{16}-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", re.I)

# 值必须归一化再比的头（每次请求都不同，直接比没意义）
VOLATILE = {
    "authorization": lambda v: "bearer <redacted>",
    "cookie": lambda v: "<redacted>",
    "x-raccoon-title": lambda v: "<title>",
    "content-length": lambda v: "<len>",
    # Host 归一：本地验证时网关指向 127.0.0.1:8897 的假上游，与真上游天然不同，
    # 留着它每次都会刷一行噪声，掩盖真正要看的那几项。
    "host": lambda v: "<host>",
}

# 线级头：由传输实现决定，不在请求头表里由业务代码控制。
TRANSPORT_ONLY = {"connection", "transfer-encoding", "keep-alive"}


def normalize_value(name, value):
    if name in VOLATILE:
        return VOLATILE[name](value)
    text = (value or "").strip()
    if UUID_RE.match(text) or REQID_RE.match(text):
        return "<uuid>"
    return text


def load(path):
    rows = []
    if not path or not os.path.exists(path):
        return rows
    with open(path, encoding="utf-8") as fh:
        for line in fh:
            line = line.strip()
            if not line:
                continue
            try:
                rows.append(json.loads(line))
            except json.JSONDecodeError:
                pass
    return [r for r in rows if r.get("method") == "POST" and "chat/completions" in (r.get("path") or "")]


def header_pairs(row):
    pairs = []
    for item in row.get("headers") or []:
        if isinstance(item, (list, tuple)) and len(item) == 2:
            name = str(item[0]).lower()
            pairs.append((name, normalize_value(name, str(item[1]))))
    return pairs


def body_view(row):
    """返回 (keys, scalars)。落盘默认不存正文，靠 body_keys/body_scalars 补位。"""
    raw = row.get("body") or ""
    keys = list(row.get("body_keys") or [])
    scalars = dict(row.get("body_scalars") or {})
    if raw:
        try:
            parsed = json.loads(raw)
        except json.JSONDecodeError:
            parsed = None
        if isinstance(parsed, dict):
            keys = sorted(parsed.keys())
            scalars = {
                "model": parsed.get("model"),
                "stream": parsed.get("stream"),
                "max_tokens": parsed.get("max_tokens"),
                "messages": len(parsed.get("messages") or []),
                "tools": len(parsed.get("tools") or []),
            }
    return keys, scalars


def most_common_row(rows):
    """取官方样本里最「主对话」的一条：stream=true 且带 tools。"""
    for row in rows:
        keys, scalars = body_view(row)
        if scalars.get("stream") is True and (scalars.get("tools") or 0) > 0:
            return row
    return rows[0] if rows else None


def presence(rows):
    """头名 → 出现次数。官方样本里 cookie / call-kind 是条件出现，不能按恒有比。"""
    counter = {}
    for row in rows:
        for name, _ in header_pairs(row):
            counter[name] = counter.get(name, 0) + 1
    return counter


def report(official_rows, mine_rows, show_body):
    print("官方 chat/completions 请求数：%d" % len(official_rows))
    if mine_rows:
        print("我方 chat/completions 请求数：%d" % len(mine_rows))
    else:
        print("我方样本缺省，只做官方自检")
        return 0

    official = most_common_row(official_rows)
    mine = mine_rows[-1]  # 取最新一条：配置改动后重抓的那条
    if official is None or mine is None:
        print("样本为空，无法比对")
        return 1

    off_pairs = dict(header_pairs(official))
    my_pairs = dict(header_pairs(mine))
    off_count = presence(official_rows)
    missing, extra = [], []
    for name in sorted(off_pairs):
        if name not in my_pairs:
            missing.append((name, off_count.get(name, 0)))
    for name in sorted(my_pairs):
        if name not in off_pairs:
            extra.append(name)

    print("\n=== 头名差异 ===")
    if missing:
        for name, seen in missing:
            tag = "恒有" if seen == len(official_rows) else "条件出现 %d/%d" % (seen, len(official_rows))
            kind = "线级头（Go 不显式发 keep-alive）" if name in TRANSPORT_ONLY else ""
            print("  缺 %-28s 官方 %s %s" % (name, tag, kind))
    else:
        print("  无缺失")
    for name in extra:
        print("  多发 %-28s" % name)

    print("\n=== 同名头值不等（已归一化）===")
    diffs = 0
    for name in sorted(set(off_pairs) & set(my_pairs)):
        if off_pairs[name] != my_pairs[name]:
            diffs += 1
            print("  %-28s 官方=%r 我方=%r" % (name, off_pairs[name], my_pairs[name]))
    if not diffs:
        print("  无差异")

    print("\n=== 传输 ===")
    print("  http_version 官方=%r 我方=%r" % (official.get("http_version"), mine.get("http_version")))
    print("  port         官方=%r 我方=%r" % (official.get("port"), mine.get("port")))

    if show_body:
        off_keys, off_scalars = body_view(official)
        my_keys, my_scalars = body_view(mine)
        print("\n=== body 顶层键 ===")
        print("  官方=%s" % off_keys)
        print("  我方=%s" % my_keys)
        only_off = [k for k in off_keys if k not in my_keys]
        only_mine = [k for k in my_keys if k not in off_keys]
        if only_off:
            print("  仅官方有：%s" % only_off)
        if only_mine:
            print("  仅我方有：%s" % only_mine)
        print("\n=== body 标量 ===")
        for key in ("model", "stream", "max_tokens", "messages", "tools"):
            print("  %-12s 官方=%r 我方=%r" % (key, off_scalars.get(key), my_scalars.get(key)))

    hard = [n for n, _ in missing if n not in TRANSPORT_ONLY]
    hard += [n for n in extra if n not in TRANSPORT_ONLY]
    return 1 if (hard or diffs) else 0


def main(argv):
    here = os.path.dirname(os.path.abspath(__file__))
    ap = argparse.ArgumentParser(description="对比官方与我方的 chat/completions 出站请求")
    ap.add_argument("--official", default=os.path.join(here, "capture.jsonl"), help="官方抓包 JSONL")
    ap.add_argument("--mine", default="", help="我方 shape_capture 落盘 JSONL")
    ap.add_argument("--body", action="store_true", help="同时比对 body 顶层键与标量")
    args = ap.parse_args(argv)

    official_rows = load(args.official)
    if not official_rows:
        print("官方样本为空：%s" % args.official)
        return 2
    mine_rows = load(args.mine) if args.mine else []
    return report(official_rows, mine_rows, args.body)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
