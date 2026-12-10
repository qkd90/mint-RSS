//go:build windows

package main

import "syscall"

// cliSysProcAttr 在 Windows 下隐藏 CLI 子进程的控制台窗口。
func cliSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}
