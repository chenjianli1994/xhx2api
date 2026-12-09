"""用 CDP 验证面板「今日调用 / 今日积分」两列的真实渲染文本。

为什么不用截图：本机视觉通道不可用，而这里要验的是「数字与文案对不对」，
读 DOM 文本比看图更准（还能拿到 title 提示）。
"""
import json
import os
import subprocess
import sys
import time
import urllib.request

CHROME = r"C:\Program Files\Google\Chrome\Application\chrome.exe"
PORT = 9411
KEY = "xhx-ebe20d93bd00dac98aab30fa0437b8e62d3d5c8a7e453002"
BASE = "http://127.0.0.1:7867"


def cdp_targets():
    with urllib.request.urlopen(f"http://127.0.0.1:{PORT}/json/list", timeout=5) as r:
        return json.load(r)


def ensure_chrome():
    try:
        cdp_targets()
        return
    except Exception:
        pass
    prof = os.path.join(os.environ["TEMP"], "xprof-panel")
    subprocess.Popen([
        CHROME, "--headless=new", f"--remote-debugging-port={PORT}",
        f"--user-data-dir={prof}", "--no-first-run", "--no-default-browser-check",
        "--disable-gpu", "--window-size=1400,900", "about:blank",
    ], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    for _ in range(40):
        time.sleep(0.5)
        try:
            cdp_targets()
            return
        except Exception:
            continue
    sys.exit("chrome 未就绪")


def main():
    ensure_chrome()
    import websocket  # websocket-client

    targets = [t for t in cdp_targets() if t.get("type") == "page"]
    if not targets:
        sys.exit("没有 page target")
    ws = websocket.create_connection(
        targets[0]["webSocketDebuggerUrl"], suppress_origin=True, timeout=30)
    seq = 0

    def cmd(method, **params):
        nonlocal seq
        seq += 1
        ws.send(json.dumps({"id": seq, "method": method, "params": params}))
        while True:
            msg = json.loads(ws.recv())
            if msg.get("id") == seq:
                return msg

    cmd("Page.enable")
    cmd("Runtime.enable")
    # 先落到同源页面，否则 localStorage 写不进 7867 的 origin
    cmd("Page.navigate", url=BASE + "/panel/index.html")
    time.sleep(2)
    cmd("Runtime.evaluate", expression=f'localStorage.setItem("xhx_key","{KEY}")')
    cmd("Page.navigate", url=BASE + "/panel/")
    time.sleep(3)

    js = r"""
    (() => {
      const rows = [...document.querySelectorAll('#acc-body tr, table tbody tr')];
      const out = [];
      for (const tr of rows.slice(0, 3)) {
        const cells = [...tr.querySelectorAll('td')].map(td => ({
          label: td.getAttribute('data-label'),
          text: td.innerText.replace(/\s+/g, ' ').trim(),
          title: td.getAttribute('title') || '',
        }));
        if (cells.length) out.push(cells);
      }
      return JSON.stringify({rows: out, n: rows.length});
    })()
    """
    r = cmd("Runtime.evaluate", expression=js, returnByValue=True)
    val = r.get("result", {}).get("result", {}).get("value")
    data = json.loads(val)
    print("行数:", data["n"])
    for i, row in enumerate(data["rows"]):
        print(f"--- 第 {i+1} 行 ---")
        for c in row:
            if not c["text"]:
                continue
            text = c["text"][:60]
            print(f'  [{c["label"]}] {text}')
            if c["title"]:
                print(f'      title: {c["title"][:80]}')
    ws.close()


if __name__ == "__main__":
    main()
