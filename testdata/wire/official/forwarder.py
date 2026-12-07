"""本地转发器：把 box-agent 的 LLM 请求原样录下来再转发到官方上游。

用途：box-agent(Python/openai SDK) 不走系统代理，抓不到 chat/completions。
做法：把 ~/.office-raccoon/agent/config/config.yaml 的 api_base 指到
http://127.0.0.1:8898/api/web/llm/v2 ，本脚本记录 header 原始顺序与 body，
再用 HTTP/1.1 逐行透传到 https://xiaohuanxiong.com ，SSE 不被缓冲。

启动：python forwarder.py            (监听 127.0.0.1:8898)
输出：forward.jsonl（同目录）
"""
import http.client
import json
import os
import ssl
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

UPSTREAM_HOST = "xiaohuanxiong.com"
LISTEN = ("127.0.0.1", 8898)
OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "forward.jsonl")
LOCK = threading.Lock()
HOP_BY_HOP = {
    "host", "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
    "te", "trailer", "transfer-encoding", "upgrade", "content-length",
}


def log_record(rec):
    line = json.dumps(rec, ensure_ascii=False)
    with LOCK:
        with open(OUT, "a", encoding="utf-8") as fh:
            fh.write(line + "\n")
    sys.stderr.write(
        "[rec] %s %s -> %s bytes=%d headers=%d\n"
        % (rec["method"], rec["path"], rec.get("status"), len(rec.get("body") or ""), len(rec["headers"]))
    )


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "raccoon-lab-forwarder"

    def log_message(self, fmt, *args):  # 静音默认日志
        _ = fmt, args

    def _read_body(self):
        if "chunked" in (self.headers.get("Transfer-Encoding") or "").lower():
            chunks = []
            while True:
                size_line = self.rfile.readline().strip()
                if not size_line:
                    break
                size = int(size_line.split(b";")[0], 16)
                if size == 0:
                    self.rfile.readline()
                    break
                chunks.append(self.rfile.read(size))
                self.rfile.readline()
            return b"".join(chunks)
        length = int(self.headers.get("Content-Length") or 0)
        return self.rfile.read(length) if length else b""

    def _proxy(self, method):
        body = self._read_body()
        headers = list(self.headers.items())  # 保序、保重复
        rec = {
            "ts": time.strftime("%Y-%m-%dT%H:%M:%S"),
            "method": method,
            "path": self.path,
            "client": self.client_address[0],
            "headers": headers,
            "body": body.decode("utf-8", "replace"),
            "status": None,
            "resp_headers": [],
            "resp_body": "",
        }

        ctx = ssl.create_default_context()
        conn = http.client.HTTPSConnection(UPSTREAM_HOST, 443, context=ctx, timeout=600)
        try:
            conn.putrequest(method, self.path, skip_host=True, skip_accept_encoding=True)
            for key, value in headers:
                if key.lower() in HOP_BY_HOP:
                    continue
                conn.putheader(key, value)
            if body:
                conn.putheader("Content-Length", str(len(body)))
            conn.endheaders()
            if body:
                conn.send(body)
            resp = conn.getresponse()
            rec["status"] = resp.status
            rec["resp_headers"] = resp.getheaders()

            self.send_response(resp.status)
            for key, value in resp.getheaders():
                if key.lower() in HOP_BY_HOP:
                    continue
                self.send_header(key, value)
            # 未知长度时用 close 结束；SSE 必须有长度或 chunked，官方是 chunked
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()

            collected = []
            while True:
                chunk = resp.read(1) if False else resp.read(4096)
                if not chunk:
                    break
                collected.append(chunk)
                self.wfile.write(b"%x\r\n" % len(chunk) + chunk + b"\r\n")
                self.wfile.flush()
            self.wfile.write(b"0\r\n\r\n")
            self.wfile.flush()
            rec["resp_body"] = b"".join(collected).decode("utf-8", "replace")
            log_record(rec)
        except Exception as exc:  # 转发失败也要把请求记下来
            rec["error"] = repr(exc)
            log_record(rec)
            try:
                self.send_response(502)
                self.send_header("Content-Length", "0")
                self.end_headers()
            except Exception:
                pass
        finally:
            conn.close()

    def do_POST(self):
        self._proxy("POST")

    def do_GET(self):
        self._proxy("GET")


def main():
    open(OUT, "a", encoding="utf-8").close()
    srv = ThreadingHTTPServer(LISTEN, Handler)
    sys.stderr.write("listening on http://%s:%d -> https://%s\n" % (LISTEN[0], LISTEN[1], UPSTREAM_HOST))
    srv.serve_forever()


if __name__ == "__main__":
    main()
