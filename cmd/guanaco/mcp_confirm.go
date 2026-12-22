//go:build !windows

package main

import (
	"errors"
	"os/exec"
	"runtime"
)

func confirmMCPNative(c mcpCfg, isNew bool) error {
	msg := formatMCPConfirmPrompt(c, isNew)
	switch runtime.GOOS {
	case "darwin":
		script := `on run argv
	display dialog (item 1 of argv) with title "Guanaco — Confirm Tool Server" buttons {"Cancel", "Allow"} default button "Cancel" cancel button "Cancel" with icon caution
end run`
		if err := exec.Command("osascript", "-e", script, msg).Run(); err != nil {
			return errors.New("cancelled in macOS confirmation dialog")
		}
		return nil
	default:
		if p, err := exec.LookPath("zenity"); err == nil {
			if err := exec.Command(p, "--question", "--title=Guanaco — Confirm Tool Server", "--no-markup", "--text="+zenityText(msg)).Run(); err != nil {
				return errors.New("cancelled in confirmation dialog")
			}
			return nil
		}
		if p, err := exec.LookPath("kdialog"); err == nil {
			if err := exec.Command(p, "--title", "Guanaco — Confirm Tool Server", "--warningyesno", kdialogText(msg)).Run(); err != nil {
				return errors.New("cancelled in confirmation dialog")
			}
			return nil
		}
		return errors.New("cannot confirm MCP server without a desktop dialog (install zenity/kdialog or start Guanaco with -allow-mcp-edit)")
	}
}
