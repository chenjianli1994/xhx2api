//go:build !windows

package panel

import "errors"

// errNoClient 说明这个能力为什么在非 Windows 上不可用。
//
// 「登录到客户端」要直接改客户端进程的登录态文件并重启它的进程树，只有
// 网关与官方客户端在同一台 Windows 上时才有意义（Docker/Linux 部署里
// 客户端根本不存在）。返回明确错误比静默成功好——静默会让用户以为已经
// 切号了。
var errNoClient = errors.New("「登录到客户端」需要网关与官方客户端在同一台 Windows 上运行")

func clientExePath(configured string) (string, error) { return "", errNoClient }

func stopClientProcess(exe string) (int, error) { return 0, errNoClient }

func startClientProcess(exe string) error { return errNoClient }
