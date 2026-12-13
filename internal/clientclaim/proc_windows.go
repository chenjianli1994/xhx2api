//go:build windows

package clientclaim

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// psUTF8 是调 PowerShell 取中文路径时的统一前缀。
//
// Windows PowerShell 5.1 默认把输出按控制台代码页（GBK）编码，exe 名字是
// 中文（商汤小浣熊.exe），不显式切 UTF-8 的话读回来就是乱码路径。
const psUTF8 = `[Console]::OutputEncoding=[Text.Encoding]::UTF8; `

// hideWindow 让 taskkill 不弹控制台黑框。
func hideWindow() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true}
}

// ResolveExe 定位官方客户端可执行文件。
//
// 优先用配置值；没配就从正在运行的进程里反查——比猜安装目录可靠得多
// （用户可能装在 D:\ 任意位置）。只认路径含 raccoonoffice-desktop 的
// 进程，避免把别的程序误当客户端。
func ResolveExe(configured string) (string, error) {
	if configured != "" {
		if _, err := os.Stat(configured); err != nil {
			return "", fmt.Errorf("配置的客户端路径不存在: %s", configured)
		}
		return configured, nil
	}
	script := psUTF8 + `Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -like '*raccoonoffice-desktop*' } | Select-Object -First 1 -ExpandProperty ExecutablePath`
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	path := strings.TrimSpace(strings.TrimPrefix(string(out), "\ufeff"))
	if err != nil || path == "" {
		return "", errors.New("没发现正在运行的官方客户端，请在配置页填写「官方客户端路径」")
	}
	return path, nil
}

// Stop 关掉客户端全部进程，返回关掉的个数。
//
// 按**可执行路径精确匹配**取 PID，再 taskkill /T 收子树——不按进程名批量杀，
// 那是本机红线（会连带杀掉别的项目）。
func Stop(exe string) (int, error) {
	quoted := "'" + strings.ReplaceAll(exe, "'", "''") + "'"
	script := psUTF8 + `Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -eq ` + quoted + ` } | Select-Object -ExpandProperty ProcessId`
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil {
		return 0, fmt.Errorf("枚举客户端进程失败: %w", err)
	}
	self := os.Getpid()
	killed := 0
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		pidText := strings.TrimSpace(line)
		if pidText == "" {
			continue
		}
		pid, cerr := strconv.Atoi(pidText)
		if cerr != nil || pid == self || pid <= 0 {
			continue
		}
		cmd := exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F")
		cmd.SysProcAttr = hideWindow()
		if rerr := cmd.Run(); rerr == nil {
			killed++
			pids = append(pids, pid)
		}
	}
	if killed > 0 {
		// 给客户端一点时间退干净：它退出时会回写 auth.json，我们必须在
		// 那之后才写自己的凭证，否则会被它的旧 token 覆盖。
		// 用轮询等进程真正消失（通常 100–300ms），比固定 sleep 1.5s 快一秒多。
		waitGone(pids, 3*time.Second)
	}
	return killed, nil
}

// waitGone 轮询直到这些 PID 全部消失，或超时。
func waitGone(pids []int, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		alive := 0
		for _, pid := range pids {
			if pidAlive(pid) {
				alive++
			}
		}
		if alive == 0 || time.Now().After(deadline) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// pidAlive 用 tasklist 判单个 PID 是否还在（比 Get-CimInstance 快得多）。
func pidAlive(pid int) bool {
	cmd := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH", "/FO", "CSV")
	cmd.SysProcAttr = hideWindow()
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), fmt.Sprintf(`"%d"`, pid))
}

// Start 拉起客户端，args 原样透传（例如 --remote-debugging-port=9333）。
//
// 走 `cmd /c start`：cmd 立即退出，客户端成为孤儿进程，既不挂在网关这棵
// 树上（网关重启会被 taskkill /T 连带收走），也不依赖 explorer 是否接收参数
// ——实测 `explorer.exe <exe> <args>` 会把参数丢掉，客户端起不来或不带端口。
func Start(exe string, args ...string) error {
	argv := append([]string{"/c", "start", ""}, exe)
	argv = append(argv, args...)
	cmd := exec.Command("cmd.exe", argv...)
	cmd.SysProcAttr = hideWindow()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动客户端失败: %w", err)
	}
	go cmd.Wait()
	return nil
}

// StartPlain 用 explorer 拉起客户端（不带参数，用于普通切号）。
//
// 保留 explorer 通道是为了「只切号、不需要 CDP」的场景：它不会新建控制台，
// 行为与用户双击一致。
func StartPlain(exe string) error {
	cmd := exec.Command("explorer.exe", exe)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动客户端失败: %w", err)
	}
	go cmd.Wait()
	return nil
}
