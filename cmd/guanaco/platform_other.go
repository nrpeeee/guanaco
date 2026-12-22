//go:build !windows

package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
)

// Console builds already print fatal errors to stderr (and the log file).
func notifyFatal(string) {}

func hideWindow(*exec.Cmd) {}

// setProcessGroup puts cmd in its own process group and configures Cancel to
// SIGKILL the entire group so no orphaned children survive a timeout or stop.
func setProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// replaceFile atomically replaces to with from. POSIX rename never fails
// because a reader has the target open; see platform_windows.go for Windows.
func replaceFile(from, to string) error { return os.Rename(from, to) }

type llamaJob struct{}

func attachLlamaJob(pid int) (*llamaJob, error) {
	return nil, nil
}

func (j *llamaJob) Close() {}

func terminateProcess(p *os.Process) error {
	return p.Signal(syscall.SIGTERM)
}

func openBrowser(_ context.Context, url, _ string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

// AES-256-GCM. The 32-byte key lives in the OS config dir (e.g.
// ~/.config/Guanaco/credentials.key, mode 0600), NOT next to the data, so a
// copied/backed-up/shared Guanaco-data folder doesn't carry usable keys.

const keyName = "credentials.key"

func loadOrCreateKey(dir string, create bool) ([]byte, error) {
	p := filepath.Join(dir, keyName)
	k, err := readKey(p)
	if err == nil {
		return k, nil
	}
	if !create || !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	k = make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	// Write the key to a private temp file, then publish it with link(2), which
	// fails if the name exists. Readers therefore never see a half-written key,
	// and if another process won the race we use its key instead of replacing it
	// (which would orphan anything it had already sealed).
	tmp, err := os.CreateTemp(dir, keyName+".new-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(k); err != nil {
		tmp.Close()
		return nil, err
	}
	// On disk before it gets its name, or a power cut could leave it empty.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	switch err := os.Link(tmp.Name(), p); {
	case err == nil:
		return k, nil
	case errors.Is(err, os.ErrExist):
		return readKey(p)
	default: // filesystem without hard links: fall back to rename, unless someone beat us to it
		if _, statErr := os.Stat(p); statErr == nil {
			return readKey(p)
		}
		if err := os.Rename(tmp.Name(), p); err != nil {
			return nil, err
		}
		return k, nil
	}
}

func readKey(p string) ([]byte, error) {
	k, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	if len(k) != 32 {
		return nil, errors.New("credential key file is corrupt")
	}
	return k, nil
}

func gcmFor(dir string, create bool) (cipher.AEAD, error) {
	k, err := loadOrCreateKey(dir, create)
	if err != nil {
		return nil, err
	}
	blk, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(blk)
}

var aad = []byte("Guanaco-credentials-v1")

func seal(plain []byte, dir string) ([]byte, error) {
	g, err := gcmFor(dir, true)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, plain, aad), nil
}

func unseal(sealed []byte, dir string) ([]byte, error) {
	g, err := gcmFor(dir, false)
	if err != nil {
		return nil, err
	}
	if len(sealed) < g.NonceSize() {
		return nil, errors.New("credentials file is truncated")
	}
	return g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], aad)
}

func credProtection(dir string) string {
	return "Encrypted with AES-256-GCM; the key is stored separately in " + filepath.Join(dir, keyName) + " (readable only by you)."
}
