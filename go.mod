module guanaco

go 1.26.0

// Builds with an older Go download this release first: earlier 1.26.x
// releases have security fixes missing from the HTTP server and TLS code.
toolchain go1.27.5

require (
	git.sr.ht/~jackmordaunt/go-toast/v2 v2.0.3 // indirect
	github.com/coder/websocket v1.8.14 // indirect
	github.com/ebitengine/purego v0.11.1 // indirect
	github.com/go-ole/go-ole v1.3.0 // indirect
	github.com/godbus/dbus/v5 v5.2.2 // indirect
	github.com/wailsapp/wails/v3 v3.1.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/term v0.46.0 // indirect
)
