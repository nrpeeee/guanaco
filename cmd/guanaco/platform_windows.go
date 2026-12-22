//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// hideWindow keeps `ollama serve` from opening a console window.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}

// setProcessGroup is a no-op on Windows; process-tree cleanup uses a Job Object
// (attachLlamaJob) in runEngine.
func setProcessGroup(*exec.Cmd) {}

// A -H=windowsgui build has no console, so a failed start used to look like
// "double-click does nothing". This surfaces the reason before we exit.

var procMessageBoxW = syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW")

const mbIconError = 0x10

func notifyFatal(msg string) {
	// An embedded NUL makes UTF16PtrFromString fail, and the dialog would
	// silently never appear.
	text, err := syscall.UTF16PtrFromString(strings.ReplaceAll(msg, "\x00", ""))
	if err != nil {
		return
	}
	caption, _ := syscall.UTF16PtrFromString("Guanaco")
	procMessageBoxW.Call(0,
		uintptr(unsafe.Pointer(text)),
		uintptr(unsafe.Pointer(caption)),
		mbIconError)
}

func confirmMCPNative(c mcpCfg, isNew bool) error {
	title, err := syscall.UTF16PtrFromString("Guanaco — Confirm Tool Server")
	if err != nil {
		return err
	}
	text, err := syscall.UTF16PtrFromString(formatMCPConfirmPrompt(c, isNew))
	if err != nil {
		return err
	}
	const (
		mbYesNo         = 0x00000004
		mbIconWarning   = 0x00000030
		mbDefButton2    = 0x00000100
		mbSetForeground = 0x00010000
		mbTopMost       = 0x00040000
		idYes           = 6
	)
	ret, _, _ := procMessageBoxW.Call(
		0,
		uintptr(unsafe.Pointer(text)),
		uintptr(unsafe.Pointer(title)),
		mbYesNo|mbIconWarning|mbDefButton2|mbSetForeground|mbTopMost,
	)
	if ret != idYes {
		return errors.New("cancelled in Windows confirmation dialog")
	}
	return nil
}

// Windows refuses to replace a file while another handle has it open without
// FILE_SHARE_DELETE, and Go opens files without that flag. Our own lock-free
// readers (Store.Get/List), antivirus scanners and the search indexer all hold
// files open briefly, so a plain rename fails now and then with "Access is
// denied". Those holds last milliseconds: retry for up to about a second.

const (
	errAccessDenied     = syscall.Errno(5)
	errSharingViolation = syscall.Errno(32)
	errLockViolation    = syscall.Errno(33)
)

func replaceFile(from, to string) error {
	var err error
	delay := 5 * time.Millisecond
	for attempt := 0; attempt < 10; attempt++ {
		if err = os.Rename(from, to); err == nil || !transientRenameErr(err) {
			return err
		}
		// Retrying helps with a scanner holding the file briefly, never when
		// the destination is a directory.
		if errors.Is(err, errAccessDenied) {
			if st, statErr := os.Stat(to); statErr == nil && st.IsDir() {
				return err
			}
		}
		time.Sleep(delay)
		if delay < 200*time.Millisecond {
			delay *= 2
		}
	}
	return err
}

func transientRenameErr(err error) bool {
	return errors.Is(err, errAccessDenied) || errors.Is(err, errSharingViolation) || errors.Is(err, errLockViolation)
}

var (
	llamaKernel32             = syscall.NewLazyDLL("kernel32.dll")
	procLlamaCreateJobObjectW = llamaKernel32.NewProc("CreateJobObjectW")
	procLlamaSetInfoJobObject = llamaKernel32.NewProc("SetInformationJobObject")
	procLlamaAssignProcToJob  = llamaKernel32.NewProc("AssignProcessToJobObject")
)

const (
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x00002000
	processSetQuotaAndTerminate       = 0x0100 | 0x0001 // PROCESS_SET_QUOTA | PROCESS_TERMINATE
)

type llamaJob struct {
	h syscall.Handle
}

// attachLlamaJob puts pid into an anonymous Job Object with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so Windows terminates llama-server (and
// frees its VRAM) even if Guanaco.exe crashes or is force-killed.
func attachLlamaJob(pid int) (*llamaJob, error) {
	job, _, err := procLlamaCreateJobObjectW.Call(0, 0)
	if job == 0 {
		return nil, fmt.Errorf("CreateJobObjectW: %w", err)
	}
	jh := syscall.Handle(job)

	// JOBOBJECT_EXTENDED_LIMIT_INFORMATION (little-endian):
	//   offset  0..7 : PerProcessUserTimeLimit (LARGE_INTEGER)
	//   offset  8..15: PerJobUserTimeLimit     (LARGE_INTEGER)
	//   offset 16..19: LimitFlags              (DWORD)
	// Total size is 144 bytes on 64-bit Windows and 112 bytes on 32-bit Windows.
	// Using [18]uint64 guarantees 8-byte alignment and avoids Go 386 int64
	// struct-padding differences from MSVC.
	var info [18]uint64
	info[2] = jobObjectLimitKillOnJobClose
	size := uint32(112)
	if unsafe.Sizeof(uintptr(0)) == 8 {
		size = 144
	}
	ok, _, err := procLlamaSetInfoJobObject.Call(
		uintptr(jh),
		jobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info[0])),
		uintptr(size),
	)
	runtime.KeepAlive(&info)
	if ok == 0 {
		_ = syscall.CloseHandle(jh)
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}

	proc, err := syscall.OpenProcess(processSetQuotaAndTerminate, false, uint32(pid))
	if err != nil {
		_ = syscall.CloseHandle(jh)
		return nil, fmt.Errorf("OpenProcess(%d): %w", pid, err)
	}
	defer syscall.CloseHandle(proc)

	ok, _, err = procLlamaAssignProcToJob.Call(uintptr(jh), uintptr(proc))
	if ok == 0 {
		_ = syscall.CloseHandle(jh)
		return nil, fmt.Errorf("AssignProcessToJobObject(%d): %w", pid, err)
	}
	return &llamaJob{h: jh}, nil
}

// Close closes the Job Object handle. With KILL_ON_JOB_CLOSE set, this
// terminates any processes still assigned to the job.
func (j *llamaJob) Close() {
	if j == nil || j.h == 0 {
		return
	}
	_ = syscall.CloseHandle(j.h)
	j.h = 0
}

func terminateProcess(p *os.Process) error {
	return p.Kill()
}

// DPAPI: the blob can only be decrypted by the same Windows user on the same
// machine. No key material is stored by Guanaco at all.

var (
	crypt32           = syscall.NewLazyDLL("crypt32.dll")
	kernel32          = syscall.NewLazyDLL("kernel32.dll")
	procProtectData   = crypt32.NewProc("CryptProtectData")
	procUnprotectData = crypt32.NewProc("CryptUnprotectData")
	procLocalFree     = kernel32.NewProc("LocalFree")
	dpapiEntropy      = []byte("Guanaco-credentials-v1")
)

const cryptprotectUIForbidden = 0x1

type dataBlob struct {
	cbData uint32
	pbData *byte
}

func newBlob(b []byte) *dataBlob {
	if len(b) == 0 {
		return &dataBlob{}
	}
	return &dataBlob{cbData: uint32(len(b)), pbData: &b[0]}
}

func (b *dataBlob) bytes() []byte {
	if b.pbData == nil || b.cbData == 0 {
		return []byte{}
	}
	out := make([]byte, b.cbData)
	copy(out, unsafe.Slice(b.pbData, b.cbData))
	return out
}

// The blobs are kept in locals and the byte slices they point into are kept
// alive explicitly: the compiler only protects top-level uintptr(unsafe.Pointer(p))
// arguments, not a pointer nested inside a struct, so without KeepAlive the GC
// could free the backing arrays while the DPAPI call is still reading them.
func seal(plain []byte, _ string) ([]byte, error) {
	in, entropy := newBlob(plain), newBlob(dpapiEntropy)
	var out dataBlob
	r, _, err := procProtectData.Call(
		uintptr(unsafe.Pointer(in)), 0,
		uintptr(unsafe.Pointer(entropy)), 0, 0,
		cryptprotectUIForbidden, uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(plain)
	runtime.KeepAlive(dpapiEntropy)
	if r == 0 {
		return nil, errors.New("CryptProtectData: " + err.Error())
	}
	if out.pbData != nil {
		defer procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
	}
	return out.bytes(), nil
}

func unseal(sealed []byte, _ string) ([]byte, error) {
	if len(sealed) == 0 {
		return nil, errors.New("empty credentials file")
	}
	in, entropy := newBlob(sealed), newBlob(dpapiEntropy)
	var out dataBlob
	r, _, err := procUnprotectData.Call(
		uintptr(unsafe.Pointer(in)), 0,
		uintptr(unsafe.Pointer(entropy)), 0, 0,
		cryptprotectUIForbidden, uintptr(unsafe.Pointer(&out)))
	runtime.KeepAlive(sealed)
	runtime.KeepAlive(dpapiEntropy)
	if r == 0 {
		return nil, errors.New("CryptUnprotectData: " + err.Error())
	}
	if out.pbData != nil {
		defer func() { // wipe the plaintext before giving the memory back
			clear(unsafe.Slice(out.pbData, out.cbData))
			procLocalFree.Call(uintptr(unsafe.Pointer(out.pbData)))
		}()
	}
	return out.bytes(), nil
}

func credProtection(string) string {
	return "Encrypted with Windows DPAPI — only your Windows account on this PC can decrypt it."
}

var (
	browserUser32             = syscall.NewLazyDLL("user32.dll")
	procBrowserLoadImageW     = browserUser32.NewProc("LoadImageW")
	procBrowserDestroyIcon    = browserUser32.NewProc("DestroyIcon")
	procBrowserSendNotifyMsgW = browserUser32.NewProc("SendNotifyMessageW")
	procBrowserEnumWindows    = browserUser32.NewProc("EnumWindows")
	procBrowserGetWindowPID   = browserUser32.NewProc("GetWindowThreadProcessId")
	procBrowserIsWindowVis    = browserUser32.NewProc("IsWindowVisible")

	browserEnumMu   sync.Mutex
	browserEnumOnce sync.Once
	browserEnumCB   uintptr
	browserEnumPID  uint32
	browserEnumHits []uintptr
)

const (
	winImageIcon      = 1
	winLRLoadFromFile = 0x0010
	winWMSetIcon      = 0x0080
)

func openBrowser(ctx context.Context, url, mode string) {
	if strings.EqualFold(strings.TrimSpace(mode), "app") {
		if launchChromiumApp(ctx, url) {
			return
		}
		log.Printf("browser: no Chromium browser found for -browser app; falling back to default browser")
	}
	_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

func launchChromiumApp(ctx context.Context, url string) bool {
	exe := findChromiumWindows()
	if exe == "" {
		return false
	}
	localAppData := os.Getenv("LOCALAPPDATA")
	if localAppData == "" {
		localAppData, _ = os.UserCacheDir()
	}
	profileDir := filepath.Join(localAppData, "Guanaco", "browser-profile")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		log.Printf("browser: cannot create profile dir %s: %v", profileDir, err)
		return false
	}

	cmd := exec.Command(exe,
		"--app="+url,
		"--user-data-dir="+profileDir,
		"--no-first-run",
		"--no-default-browser-check",
	)
	if err := cmd.Start(); err != nil {
		log.Printf("browser: failed to start %s: %v", exe, err)
		return false
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()

	if self, err := os.Executable(); err == nil {
		iconPath := filepath.Join(filepath.Dir(self), "assets", "guanaco.ico")
		if st, err := os.Stat(iconPath); err == nil && !st.IsDir() {
			go applyWindowIconLoop(ctx, uint32(cmd.Process.Pid), iconPath, done)
		}
	}
	return true
}

func findChromiumWindows() string {
	pf := os.Getenv("ProgramFiles")
	pf86 := os.Getenv("ProgramFiles(x86)")
	local := os.Getenv("LocalAppData")
	candidates := []string{
		filepath.Join(pf, `BraveSoftware\Brave-Browser\Application\brave.exe`),
		filepath.Join(pf86, `BraveSoftware\Brave-Browser\Application\brave.exe`),
		filepath.Join(local, `BraveSoftware\Brave-Browser\Application\brave.exe`),
		filepath.Join(pf, `Google\Chrome\Application\chrome.exe`),
		filepath.Join(pf86, `Google\Chrome\Application\chrome.exe`),
		filepath.Join(local, `Google\Chrome\Application\chrome.exe`),
		filepath.Join(pf, `Vivaldi\Application\vivaldi.exe`),
		filepath.Join(local, `Vivaldi\Application\vivaldi.exe`),
		filepath.Join(local, `Chromium\Application\chrome.exe`),
		filepath.Join(pf86, `Microsoft\Edge\Application\msedge.exe`),
        filepath.Join(pf, `Microsoft\Edge\Application\msedge.exe`),
		filepath.Join(local, `Thorium\Application\thorium.exe`),
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

func applyWindowIconLoop(ctx context.Context, pid uint32, iconPath string, done <-chan struct{}) {
	p16, err := syscall.UTF16PtrFromString(iconPath)
	if err != nil {
		return
	}
	bigIcon, _, _ := procBrowserLoadImageW.Call(0, uintptr(unsafe.Pointer(p16)), winImageIcon, 256, 256, winLRLoadFromFile)
	smallIcon, _, _ := procBrowserLoadImageW.Call(0, uintptr(unsafe.Pointer(p16)), winImageIcon, 32, 32, winLRLoadFromFile)
	if bigIcon == 0 && smallIcon == 0 {
		return
	}
	applied := 0
	defer func() {
		if applied == 0 {
			if bigIcon != 0 {
				_, _, _ = procBrowserDestroyIcon.Call(bigIcon)
			}
			if smallIcon != 0 {
				_, _, _ = procBrowserDestroyIcon.Call(smallIcon)
			}
		}
	}()

	const (
		maxAttempts = 40 // 20s bounded retry waiting for the browser window
		applyPasses = 3  // re-apply briefly in case Chromium resets on initial load
	)
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if hwnds := visibleWindowsForPID(pid); len(hwnds) > 0 {
			for _, hwnd := range hwnds {
				if bigIcon != 0 {
					_, _, _ = procBrowserSendNotifyMsgW.Call(hwnd, winWMSetIcon, 1, bigIcon)
				}
				if smallIcon != 0 {
					_, _, _ = procBrowserSendNotifyMsgW.Call(hwnd, winWMSetIcon, 0, smallIcon)
				}
			}
			applied++
			if applied >= applyPasses {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-t.C:
		}
	}
}

func visibleWindowsForPID(pid uint32) []uintptr {
	browserEnumOnce.Do(func() {
		browserEnumCB = syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
			vis, _, _ := procBrowserIsWindowVis.Call(hwnd)
			if vis == 0 {
				return 1
			}
			var wpid uint32
			_, _, _ = procBrowserGetWindowPID.Call(hwnd, uintptr(unsafe.Pointer(&wpid)))
			if wpid == browserEnumPID {
				browserEnumHits = append(browserEnumHits, hwnd)
			}
			return 1
		})
	})

	browserEnumMu.Lock()
	defer browserEnumMu.Unlock()
	browserEnumPID = pid
	browserEnumHits = browserEnumHits[:0]
	_, _, _ = procBrowserEnumWindows.Call(browserEnumCB, 0)
	return append([]uintptr(nil), browserEnumHits...)
}
