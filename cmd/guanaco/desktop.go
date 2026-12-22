//go:build desktop

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"

	"guanaco/web"
)

func init() { desktopRun = runDesktop }

type wailsBridge struct {
	app      *application.App
	win      *application.WebviewWindow
	notifier *notifications.NotificationService
}

func (b *wailsBridge) PickFiles(title string, filters []FileFilter, multiple bool) ([]string, error) {
	d := b.app.Dialog.OpenFile().SetTitle(title)
	for _, f := range filters {
		d.AddFilter(f.DisplayName, f.Pattern)
	}
	d.AddFilter("All Files", "*.*")
	if multiple {
		return d.PromptForMultipleSelection()
	}
	path, err := d.PromptForSingleSelection()
	if err != nil || path == "" {
		return nil, err
	}
	return []string{path}, nil
}

func (b *wailsBridge) PickDirectory(title, defaultDir string) (string, error) {
	d := b.app.Dialog.OpenFile().
		SetTitle(title).
		CanChooseDirectories(true).
		CanChooseFiles(false)
	if defaultDir != "" {
		d.SetDirectory(defaultDir)
	}
	return d.PromptForSingleSelection()
}

func (b *wailsBridge) SaveFile(title, defaultName string, filters []FileFilter) (string, error) {
	d := b.app.Dialog.SaveFile().
		SetMessage(title).
		SetFilename(defaultName)
	for _, f := range filters {
		d.AddFilter(f.DisplayName, f.Pattern)
	}
	d.AddFilter("All Files", "*.*")
	return d.PromptForSingleSelection()
}

func (b *wailsBridge) Notify(id, title, body string) error {
	if b.win != nil && b.win.IsFocused() {
		return nil
	}
	return b.notifier.SendNotification(notifications.NotificationOptions{
		ID:    id,
		Title: title,
		Body:  body,
	})
}

func (b *wailsBridge) OpenPathInFileManager(path string, selectFile bool) error {
	return b.app.Env.OpenFileManager(path, selectFile)
}

func (b *wailsBridge) OpenExternalURL(rawURL string) error {
	return b.app.Browser.OpenURL(rawURL)
}

func (b *wailsBridge) IsDarkMode() bool {
	return b.app.Env.IsDarkMode()
}

type windowState struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

func resolveDataDir() string {
	if desktopDataDir != "" {
		return desktopDataDir
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		return "."
	}
	dir := filepath.Join(cfg, "guanaco")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

func loadWindowState(path string) (windowState, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return windowState{}, false
	}
	var st windowState
	if err := json.Unmarshal(b, &st); err != nil {
		return windowState{}, false
	}
	if st.Width < 640 || st.Height < 480 {
		return windowState{}, false
	}
	return st, true
}

func saveWindowState(path string, st windowState) {
	if st.Width < 640 || st.Height < 480 {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if b, err := json.MarshalIndent(st, "", "  "); err == nil {
		_ = writeAtomic(path, b)
	}
}

func isOnAnyScreen(app *application.App, st windowState) bool {
	for _, s := range app.Screen.GetAll() {
		// Require at least 80x80px of the window to overlap a connected monitor.
		if st.X+st.Width > s.X+80 &&
			st.X < s.X+s.Size.Width-80 &&
			st.Y+st.Height > s.Y+80 &&
			st.Y < s.Y+s.Size.Height-80 {
			return true
		}
	}
	return false
}

func runDesktop(ctx context.Context, uiURL string, quit <-chan struct{}) error {
	u, err := url.Parse(uiURL)
	if err != nil {
		return err
	}
	icon, _ := web.FS.ReadFile("guanaco.png")
	trayIcon, err := web.FS.ReadFile("guanaco-tray-template.png")
	if err != nil {
		trayIcon = icon
	}

	dataDir := resolveDataDir()
	stateFile := filepath.Join(dataDir, "window-state.json")

	notifier := notifications.New()
	var win *application.WebviewWindow
	var quitting atomic.Bool

	showMainWindow := func() {
		if win == nil {
			return
		}
		win.Show()
		win.Restore()
		win.Focus()
	}

	toggleMainWindow := func() {
		if win == nil {
			return
		}
		if win.IsVisible() && win.IsFocused() {
			win.Hide()
			return
		}
		showMainWindow()
	}

	app := application.New(application.Options{
		Name:        "Guanaco",
		Description: "Local-first chat for Ollama, llama.cpp and cloud models",
		Icon:        icon,
		Services: []application.Service{
			application.NewService(notifier),
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: "app.guanaco.desktop",
			OnSecondInstanceLaunch: func(application.SecondInstanceData) {
				showMainWindow()
			},
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: false,
		},
	})

	win = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:           "main",
		Title:          "Guanaco",
		URL:            u.String(),
		Width:          1100,
		Height:         640,
		MinWidth:       640,
		MinHeight:      480,
		EnableFileDrop: true,
		Windows: application.WindowsWindow{
			DisableIcon: true,
		},
	})

	desktopBridge = &wailsBridge{
		app:      app,
		win:      win,
		notifier: notifier,
	}

	// --- Feature: Remember Window Size & Position (debounced) ---
	var stateMu sync.Mutex
	var saveTimer *time.Timer
	scheduleSaveBounds := func() {
		stateMu.Lock()
		defer stateMu.Unlock()
		if saveTimer != nil {
			saveTimer.Stop()
		}
		saveTimer = time.AfterFunc(500*time.Millisecond, func() {
			if win == nil || !win.IsVisible() {
				return
			}
			x, y := win.Position()
			w, h := win.Size()
			saveWindowState(stateFile, windowState{X: x, Y: y, Width: w, Height: h})
		})
	}
	win.OnWindowEvent(events.Common.WindowDidResize, func(*application.WindowEvent) { scheduleSaveBounds() })
	win.OnWindowEvent(events.Common.WindowDidMove, func(*application.WindowEvent) { scheduleSaveBounds() })

	// --- Feature: Hide to Tray on Close ---
	win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if quitting.Load() {
			return
		}
		win.Hide()
		e.Cancel()
	})

	// --- Feature: Native File Drag-and-Drop ---
    win.OnWindowEvent(events.Common.WindowFilesDropped, func(e *application.WindowEvent) {
		files := registerPickedEntries(e.Context().DroppedFiles())
		if len(files) == 0 {
			return
		}
		if payload, err := json.Marshal(files); err == nil {
			win.ExecJS(fmt.Sprintf(
				`window.dispatchEvent(new CustomEvent("guanaco:files-dropped", { detail: %s }))`,
				payload,
			))
		}
	})

	// --- Feature: Live OS Theme Sync ---
	pushTheme := func() {
		if win == nil {
			return
		}
		win.ExecJS(fmt.Sprintf(
			`window.dispatchEvent(new CustomEvent("guanaco:theme-changed", { detail: { dark: %t } }))`,
			app.Env.IsDarkMode(),
		))
	}
	app.Event.OnApplicationEvent(events.Common.ThemeChanged, func(*application.ApplicationEvent) {
		pushTheme()
	})

	// --- Feature: Native System Tray + Open Data Folder ---
	tray := app.SystemTray.New()
	if runtime.GOOS == "darwin" {
		tray.SetTemplateIcon(trayIcon)
	} else {
		tray.SetIcon(icon)
		tray.SetTooltip("Guanaco")
	}

	trayMenu := app.Menu.New()
	trayMenu.Add("Show / Hide Guanaco").OnClick(func(*application.Context) {
		toggleMainWindow()
	})
	trayMenu.Add("New Chat").OnClick(func(*application.Context) {
		showMainWindow()
		win.ExecJS(`window.dispatchEvent(new CustomEvent("guanaco:new-chat"))`)
	})
	trayMenu.Add("Open Data Folder").OnClick(func(*application.Context) {
		_ = app.Env.OpenFileManager(dataDir, false)
	})
    if desktopLogPath != "" {
		trayMenu.Add("Reveal Log File").OnClick(func(*application.Context) {
			_ = app.Env.OpenFileManager(desktopLogPath, true)
		})
	}
	trayMenu.AddSeparator()
	trayMenu.Add("Quit Guanaco").OnClick(func(*application.Context) {
		quitting.Store(true)
		app.Quit()
	})
	tray.SetMenu(trayMenu)
	tray.OnClick(func() {
		toggleMainWindow()
	})

	// --- Feature: Native Application Menu (ensures Cmd+C/V/X/A on macOS) ---
	appMenu := app.Menu.New()
	if runtime.GOOS == "darwin" {
		appMenu.AddRole(application.AppMenu)
	}
	fileMenu := appMenu.AddSubmenu("File")
	fileMenu.Add("New Chat").SetAccelerator("CmdOrCtrl+N").OnClick(func(*application.Context) {
		showMainWindow()
		win.ExecJS(`window.dispatchEvent(new CustomEvent("guanaco:new-chat"))`)
	})
	fileMenu.Add("Open Data Folder").OnClick(func(*application.Context) {
		_ = app.Env.OpenFileManager(dataDir, false)
	})
	fileMenu.AddSeparator()
	fileMenu.Add("Hide to Tray").SetAccelerator("CmdOrCtrl+W").OnClick(func(*application.Context) {
		win.Hide()
	})
	fileMenu.Add("Quit").SetAccelerator("CmdOrCtrl+Q").OnClick(func(*application.Context) {
		quitting.Store(true)
		app.Quit()
	})
	appMenu.AddRole(application.EditMenu)
	appMenu.AddRole(application.WindowMenu)
	app.Menu.Set(appMenu)

	// --- Feature: Global Quick-Summon Hotkey ---
	_ = app.GlobalShortcut.Register("CmdOrCtrl+Shift+G", func() {
		toggleMainWindow()
	})

	// --- Startup: Restore saved bounds or fall back to fit() ---
	fit := func() {
		scr := app.Screen.GetPrimary()
		if scr == nil || scr.WorkArea.Width <= 0 || scr.WorkArea.Height <= 0 {
			return
		}
		w := min(1280, scr.WorkArea.Width*9/10)
		h := min(860, scr.WorkArea.Height*9/10)
		win.SetSize(w, h)
		win.Center()
	}
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		if st, ok := loadWindowState(stateFile); ok && isOnAnyScreen(app, st) {
			win.SetSize(st.Width, st.Height)
			win.SetPosition(st.X, st.Y)
		} else {
			fit()
		}
		if runtime.GOOS == "darwin" {
			_, _ = notifier.RequestNotificationAuthorization()
		}
	})

	go func() {
		select {
		case <-ctx.Done():
		case <-quit:
		}
		quitting.Store(true)
		app.Quit()
	}()

	if err := app.Run(); err != nil {
		return fmt.Errorf("desktop window: %w", err)
	}
	return nil
}