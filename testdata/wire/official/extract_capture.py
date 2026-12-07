"""从 mitmproxy capture.jsonl 提取官方客户端真实请求（重点 chat/completions）。"""
import json
import sys
from collections import Counter

SRC = r"E:\codex_pro\chajian_hub\xhx2api\testdata\wire\official\capture.jsonl"


def load():
    rows = []
    with open(SRC, encoding="utf-8") as fh:
        for line in fh:
            line = line.strip()
            if not line:
                continue
            try:
                rows.append(json.loads(line))
            except json.JSONDecodeError:
                pass
    return rows


def main():
    rows = load()
    print("records:", len(rows))
    paths = Counter((r.get("method"), r.get("host", "") + (r.get("path") or "")) for r in rows)
    for (m, p), n in paths.most_common():
        print("%4d  %-6s %s" % (n, m, p))

    hits = [r for r in rows if "chat/completions" in (r.get("path") or "")]
    print("\nchat/completions records:", len(hits))
    if not hits:
        return

    for i, r in enumerate(hits):
        body = r.get("body") or ""
        print("\n===== #%d  %s %s  status=%s  bodyBytes=%d ====="
              % (i, r.get("method"), r.get("path"), r.get("status"), len(body)))
        print("--- headers (order) ---")
        for pair in r.get("headers") or []:
            k, v = pair[0], pair[1]
            if k.lower() == "authorization":
                v = v[:18] + "...(masked)"
            print("  %s: %s" % (k, v))
        print("--- body head 600 ---")
        print(body[:600].replace("\\n", " "))

    # 第一条流式请求完整 body 落盘，便于逐字段对照
    first = hits[0]
    with open("chat_request_raw.json", "w", encoding="utf-8") as fh:
        json.dump(first, fh, ensure_ascii=False, indent=2)
    print("\nwrote chat_request_raw.json")


if __name__ == "__main__":
    main()
