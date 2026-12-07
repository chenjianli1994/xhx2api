"""mitmproxy addon：抓官方客户端（小浣熊桌面端）的原始请求，落 JSONL。

重点：header 保序保重复（items(multi=True)），body 原样文本，响应只记状态与头。
用法：
  mitmdump -q -p 8080 -s capture_addon.py
输出：
  %CAP_OUT% 或 testdata/wire/official/capture.jsonl
"""

from __future__ import annotations

import json
import os
import time

from mitmproxy import http

OUT = os.environ.get(
    "CAP_OUT",
    os.path.join(os.path.dirname(os.path.abspath(__file__)), "capture.jsonl"),
)
MAX_BODY = 400_000

# 只关心自家后端与相关域名
KEEP_HOST_SUFFIX = (
    "xiaohuanxiong.com",
    "sensetime.com",
    "raccoon",
)


def _keep(host: str) -> bool:
    h = (host or "").lower()
    return any(s in h for s in KEEP_HOST_SUFFIX)


def _pairs(headers) -> list[list[str]]:
    return [[k, v] for k, v in headers.items(multi=True)]


def response(flow: http.HTTPFlow) -> None:
    req = flow.request
    if not _keep(req.pretty_host):
        return

    rec = {
        "ts": time.strftime("%Y-%m-%dT%H:%M:%S"),
        "http_version": req.http_version,
        "method": req.method,
        "scheme": req.scheme,
        "host": req.pretty_host,
        "port": req.port,
        "path": req.path,
        "headers": _pairs(req.headers),
        "body": (req.get_text(strict=False) or "")[:MAX_BODY],
        "status": flow.response.status_code if flow.response else None,
        "resp_headers": _pairs(flow.response.headers) if flow.response else [],
    }
    with open(OUT, "a", encoding="utf-8") as f:
        f.write(json.dumps(rec, ensure_ascii=False) + "\n")
