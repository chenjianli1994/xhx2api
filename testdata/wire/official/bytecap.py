#!/usr/bin/env python3
"""临时诊断代理：127.0.0.1:7868 -> 127.0.0.1:7867（xhx2api 网关）。

用途：把 sub2api 的 provider 指到 7868，本进程原样转发请求、并把「我们发回给
sub2api 的 SSE 原始字节」完整落盘，用来判断坏帧发生在哪一段。

刻意不做任何协议改写（除了把连接改成 close + chunked，保证流式不被缓冲）：
- 上行保留请求头顺序与取值，仅替换 Host/Content-Length/Connection；
- 下行保留状态码与头，body 逐块 flush。
"""

import hashlib
import http.client
import json
import os
import threading
import time
import traceback
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

LISTEN_HOST = "127.0.0.1"
LISTEN_PORT = int(os.environ.get("BYTECAP_PORT", "7868"))
UP_HOST = "127.0.0.1"
UP_PORT = int(os.environ.get("BYTECAP_UP_PORT", "7867"))
OUT_DIR = os.environ.get(
    "BYTECAP_OUT", r"E:\codex_pro\chajian_hub\xhx2api\data\wire\bytecap"
)

SKIP_REQ = {
    "host",
    "connection",
    "content-length",
    "proxy-connection",
    "transfer-encoding",
    "expect",
    "keep-alive",
}
SKIP_RESP = {"transfer-encoding", "connection", "content-length", "keep-alive"}

_seq = 0
_seq_lock = threading.Lock()


def next_seq() -> int:
    global _seq
    with _seq_lock:
        _seq += 1
        return _seq


def dump_record(rec: dict) -> str:
    os.makedirs(OUT_DIR, exist_ok=True)
    safe = rec["path"].strip("/").replace("/", "_")[:48] or "root"
    name = f"{rec['seq']:04d}-{time.strftime('%H%M%S')}-{safe}.json"
    path = os.path.join(OUT_DIR, name)
    with open(path, "w", encoding="utf-8") as f:
        json.dump(rec, f, ensure_ascii=False, indent=1)
    return path


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        return

    def do_GET(self):
        self._handle()

    def do_POST(self):
        self._handle()

    def _handle(self):
        seq = next_seq()
        t0 = time.time()
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n) if n else b""
        req_headers = [(k, v) for k, v in self.headers.items()]
        rec = {
            "seq": seq,
            "ts": time.strftime("%Y-%m-%dT%H:%M:%S"),
            "method": self.command,
            "path": self.path,
            "req_headers": req_headers,
            "req_body_len": len(body),
            "req_body_sha256": hashlib.sha256(body).hexdigest(),
            "req_body_text": body.decode("utf-8", "replace")[:1000000],
            "resp_status": None,
            "resp_headers": [],
            "resp_body_len": 0,
            "resp_body_sha256": "",
            "resp_body_text": "",
            "resp_chunk_sizes": [],
            "duration_ms": 0,
            "error": "",
        }
        try:
            conn = http.client.HTTPConnection(UP_HOST, UP_PORT, timeout=600)
            conn.putrequest(
                self.command, self.path, skip_host=True, skip_accept_encoding=True
            )
            for k, v in req_headers:
                if k.lower() in SKIP_REQ:
                    continue
                conn.putheader(k, v)
            conn.putheader("Host", f"{UP_HOST}:{UP_PORT}")
            conn.putheader("Content-Length", str(len(body)))
            conn.putheader("Connection", "close")
            conn.endheaders(body if body else None)

            resp = conn.getresponse()
            rec["resp_status"] = resp.status
            rec["resp_headers"] = resp.getheaders()

            self.send_response(resp.status)
            for k, v in resp.getheaders():
                # date/server 由 send_response 自动发；再透传上游的会出现两个 Date，
                # 客户端把重复 Date 合并成逗号串，属于无谓的字节污染（2026-12-07 实测）。
                if k.lower() in SKIP_RESP or k.lower() in ("date", "server"):
                    continue
                self.send_header(k, v)
            self.send_header("Transfer-Encoding", "chunked")
            self.send_header("Connection", "close")
            self.end_headers()

            parts = []
            sizes = []
            while True:
                chunk = resp.read(16384)
                if not chunk:
                    break
                parts.append(chunk)
                sizes.append(len(chunk))
                self.wfile.write(b"%x\r\n" % len(chunk))
                self.wfile.write(chunk)
                self.wfile.write(b"\r\n")
                self.wfile.flush()
            self.wfile.write(b"0\r\n\r\n")
            self.wfile.flush()

            upstream_body = b"".join(parts)
            rec["resp_body_len"] = len(upstream_body)
            rec["resp_body_sha256"] = hashlib.sha256(upstream_body).hexdigest()
            rec["resp_body_text"] = upstream_body.decode("utf-8", "replace")
            rec["resp_chunk_sizes"] = sizes
        except BrokenPipeError:
            rec["error"] = "client closed early"
        except Exception as exc:  # noqa: BLE001 - 诊断工具，错误要落盘
            rec["error"] = f"{type(exc).__name__}: {exc}"
            traceback.print_exc()
        finally:
            rec["duration_ms"] = int((time.time() - t0) * 1000)
            try:
                path = dump_record(rec)
                print(
                    f"[bytecap] #{seq} {rec['method']} {rec['path']} -> "
                    f"{rec['resp_status']} up={rec['resp_body_len']}B "
                    f"chunks={len(rec['resp_chunk_sizes'])} {rec['duration_ms']}ms "
                    f"err={rec['error'] or '-'} {os.path.basename(path)}",
                    flush=True,
                )
            except Exception:  # noqa: BLE001
                traceback.print_exc()
            try:
                self.close_connection = True
            except Exception:  # noqa: BLE001
                pass


def main():
    os.makedirs(OUT_DIR, exist_ok=True)
    srv = ThreadingHTTPServer((LISTEN_HOST, LISTEN_PORT), Handler)
    srv.daemon_threads = True
    print(
        f"[bytecap] listening {LISTEN_HOST}:{LISTEN_PORT} -> {UP_HOST}:{UP_PORT}, out={OUT_DIR}",
        flush=True,
    )
    srv.serve_forever()


if __name__ == "__main__":
    main()
