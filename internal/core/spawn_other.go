//go:build !windows

package core

import (
	"os"
	"os/exec"

	"tgagent/internal/config"
)

func spawnSendDue() error {
	return spawnDetached("send-due")
}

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
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var args []string
	if acct := config.AccountName(); acct != config.MainAccount {
		args = append(args, "--profile", acct)
	}
	args = append(args, subArgs...)
	cmd := exec.Command(exe, args...)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

func hideWindow(*exec.Cmd) {}
