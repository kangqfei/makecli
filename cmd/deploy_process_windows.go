// [INPUT]: Windows 进程属性。
// [OUTPUT]: deployProcessAttrs。
// [POS]: 在独立进程组中运行后台配置任务。
package cmd

import "syscall"

func deployProcessAttrs() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP, HideWindow: true}
}
