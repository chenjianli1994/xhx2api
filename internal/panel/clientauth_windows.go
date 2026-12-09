//go:build windows

package panel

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

// hideWindow 让 taskkill 不弹控制台黑框：网关是后台进程，调控制台
// 子程序时不隐藏窗口会在用户桌面闪一下。
func hideWindow() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true}
}

// clientExePath 定位官方客户端可执行文件。
//
// 优先用配置值；没配就从正在运行的进程里反查——比猜安装目录可靠得多
// （用户可能装在 D:\ 任意位置）。只认路径含 raccoonoffice-desktop 的
// 进程，避免把别的程序误当客户端。
func clientExePath(configured string) (string, error) {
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

// stopClientProcess 关掉客户端全部进程，返回关掉的个数。
//
// 按**可执行路径精确匹配**取 PID，再 taskkill /T 收子树——不按进程名批量杀，
// 那是本机红线（会连带杀掉别的项目）。
func stopClientProcess(exe string) (int, error) {
	quoted := "'" + strings.ReplaceAll(exe, "'", "''") + "'"
	script := psUTF8 + `Get-CimInstance Win32_Process | Where-Object { $_.ExecutablePath -eq ` + quoted + ` } | Select-Object -ExpandProperty ProcessId`
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil {
		return 0, fmt.Errorf("枚举客户端进程失败: %w", err)
	}
	self := os.Getpid()
	killed := 0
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
		}
	}
	if killed > 0 {
		// 给客户端一点时间退干净：它退出时会回写 auth.json，我们必须在
		// 那之后才写自己的凭证，否则会被它的旧 token 覆盖。
		time.Sleep(1500 * time.Millisecond)
	}
	return killed, nil
}

// startClientProcess 用 explorer 拉起客户端。
//
// 不能直接 StartProcess：从网关进程直接起，客户端会挂在这棵进程树上，
// 网关一重启就被 taskkill /T 连带收走（本机踩过）。经 explorer 转交后
// 父进程是 explorer.exe，成为独立进程。
func startClientProcess(exe string) error {
	cmd := exec.Command("explorer.exe", exe)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动客户端失败: %w", err)
	}
	// explorer 把请求转交 shell 后自己立刻退出，不 Wait 免得留僵尸。
	go cmd.Wait()
	return nil
}
