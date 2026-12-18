//go:build unix

// [INPUT]: Unix 进程属性。
// [OUTPUT]: deployProcessAttrs。
// [POS]: 后台部署独立会话，避免终端退出引发挂断。
package cmd

import "syscall"

func deployProcessAttrs() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }
