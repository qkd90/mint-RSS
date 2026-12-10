//go:build !windows

package main

import "syscall"

func cliSysProcAttr() *syscall.SysProcAttr { return nil }
