package integration

import (
	"os/exec"
	"syscall"
)

var generateConsoleCtrlEvent = syscall.NewLazyDLL("kernel32.dll").NewProc("GenerateConsoleCtrlEvent")

// prepareStop gives the server its own process group, so askToStop doesn't
// hit the test process too.
func prepareStop(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// askToStop sends Ctrl+Break, the only graceful stop one process can send
// another group on Windows. Go delivers it as os.Interrupt.
func askToStop(cmd *exec.Cmd) error {
	ok, _, err := generateConsoleCtrlEvent.Call(syscall.CTRL_BREAK_EVENT, uintptr(cmd.Process.Pid))
	if ok == 0 {
		return err
	}
	return nil
}
