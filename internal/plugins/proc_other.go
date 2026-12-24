//go:build unix && !linux

package plugins

import "syscall"

func setDeathSignal(*syscall.SysProcAttr) {}
