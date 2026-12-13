//go:build !windows

package clientclaim

import "errors"

var errNoClient = errors.New("「客户端领分」需要网关与官方客户端在同一台 Windows 上运行")

// ResolveExe 在非 Windows 上一律报错：不静默成功，否则用户会以为已经切号/领过。
func ResolveExe(string) (string, error) { return "", errNoClient }

// Stop 同上。
func Stop(string) (int, error) { return 0, errNoClient }

// Start 同上。
func Start(string, ...string) error { return errNoClient }

// StartPlain 同上。
func StartPlain(string) error { return errNoClient }
