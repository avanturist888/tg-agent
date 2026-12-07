//go:build windows

package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"tgagent/internal/config"
)

// spawnSendDue — отдельный процесс без окна, переживающий вызвавший его.
func spawnSendDue() error {
	return spawnDetached("send-due")
}

// spawnSendCard — отдельный процесс без окна для показа карточки черновика,
// переживающий короткоживущий `tg tool-call`. Возвращает канал, который
// закрывается при завершении процесса (пока родитель ещё жив).
func spawnSendCard(draftID string, pin bool) (<-chan struct{}, error) {
	args := []string{"send-card", draftID}
	if pin {
		args = append(args, "--pin")
	}
	cmd, err := startDetached(args...)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	return done, nil
}

func spawnDetached(subArgs ...string) error {
	cmd, err := startDetached(subArgs...)
	if err != nil {
		return err
	}
	return cmd.Process.Release()
}

func startDetached(subArgs ...string) (*exec.Cmd, error) {
	exe := filepath.Join(config.Root, "bin", "tgw.exe")
	if _, err := os.Stat(exe); err != nil {
		exe, _ = os.Executable()
	}
	var args []string
	if acct := config.AccountName(); acct != config.MainAccount {
		args = append(args, "--profile", acct)
	}
	args = append(args, subArgs...)
	cmd := exec.Command(exe, args...)
	cmd.Dir = config.Root
	// DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP | CREATE_NO_WINDOW
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x00000008 | 0x00000200 | 0x08000000}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

// hideWindow — дочерний процесс без консольного окна.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}
