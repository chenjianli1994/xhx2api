"""Tier B 端到端验证用的假上游：记录**原始请求字节**，回 SSE。

为什么要裸 socket 而不是 http.server：http.server 会在解析后重新组织响应，
但请求侧我们关心的是「网关实际写出的字节序列」（大小写、顺序）。裸读一段
到空行，原样落盘，才是可比对的证据。

只用一次，跑完即删。
"""

import os
import socket
import sys
import threading

OUT = os.environ.get("OUT_DIR", os.getcwd())
PORT = int(os.environ.get("PORT", "8896"))
N = [0]
LOCK = threading.Lock()


def handle(conn: socket.socket) -> None:
    try:
        conn.settimeout(10)
        buf = b""
        while b"\r\n\r\n" not in buf:
            chunk = conn.recv(65536)
            if not chunk:
                return
            buf += chunk
        head, _, rest = buf.partition(b"\r\n\r\n")
        # 读 body（Content-Length 或 chunked 都简化处理：有长度就按长度读）
        body = rest
        length = 0
        for line in head.split(b"\r\n")[1:]:
            if line.lower().startswith(b"content-length:"):
                length = int(line.split(b":", 1)[1].strip())
        while len(body) < length:
            chunk = conn.recv(65536)
            if not chunk:
                break
            body += chunk

        with LOCK:
            N[0] += 1
            idx = N[0]
        with open(os.path.join(OUT, "raw-%d.txt" % idx), "wb") as f:
            f.write(head + b"\r\n\r\n")
            f.write(b"---BODY---\n")
            f.write(body[:200000])

        target = head.split(b"\r\n", 1)[0].decode("latin-1")
        if "/chat/completions" in target:
            payload = (
                'data: {"id":"c1","choices":[{"delta":{"content":"ok"},"index":0}]}\n\n'
                'data: {"id":"c1","choices":[{"delta":{},"finish_reason":"stop","index":0}]}\n\n'
                "data: [DONE]\n\n"
            ).encode()
            conn.sendall(
                b"HTTP/1.1 200 OK\r\n"
                b"Content-Type: text/event-stream; charset=utf-8\r\n"
                b"Transfer-Encoding: chunked\r\n"
                b"X-Raccoon-Request-Id: 18eee9dd2af55f4f-ab97ceeb-ea67-4b2a-ada2-555495be5253\r\n"
                b"\r\n"
            )
            for part in (payload, b""):
                conn.sendall(b"%x\r\n" % len(part) + part + b"\r\n")
        else:
            body_json = b'{"code":0,"data":{}}'
            conn.sendall(
                b"HTTP/1.1 200 OK\r\n"
                b"Content-Type: application/json\r\n"
                b"Content-Length: " + str(len(body_json)).encode() + b"\r\n"
                b"\r\n" + body_json
            )
    except Exception as exc:  # noqa: BLE001
        print("handle error:", exc, file=sys.stderr)
    finally:
        try:
            conn.close()
        except Exception:  # noqa: BLE001
            pass


def main() -> None:
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", PORT))
    srv.listen(16)
    print("upstream listening on", PORT, flush=True)
    while True:
        conn, _ = srv.accept()
        threading.Thread(target=handle, args=(conn,), daemon=True).start()


if __name__ == "__main__":
    main()
