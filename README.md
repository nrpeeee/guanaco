# Guanaco

[![CI](https://github.com/nrpeeee/guanaco/actions/workflows/ci.yml/badge.svg)](https://github.com/nrpeeee/guanaco/actions/workflows/ci.yml)
![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white)
![Windows and Linux](https://img.shields.io/badge/platform-Windows%20%7C%20Linux-555)
![Local-first](https://img.shields.io/badge/local--first-Ollama%20%7C%20llama.cpp%20%7C%20ComfyUI-d9a273)
[![MIT license](https://img.shields.io/badge/license-MIT-555)](LICENSE)

A local-first chat client for [Ollama](https://ollama.com), [llama.cpp](https://github.com/ggml-org/llama.cpp) and [ComfyUI](https://github.com/comfyanonymous/ComfyUI), with optional cloud providers. It runs as a desktop app or in your browser: a Go backend with a plain JavaScript frontend embedded in one binary.

The interface is graphite with one accent: **fawn** marks what runs on your machine, **slate** marks what leaves it.

![Welcome screen](docs/screenshots/welcome.webp)

## Features

- **Local models:** Ollama (pull, delete, unload), llama.cpp (`llama-server` is started for you when the provider is enabled) and local image generation.
- **Image and music generation:** `/image` and `/music`. Music uses ComfyUI with ACE-Step 1.5; bundled image workflow is Z-Image-Turbo.
- **Cloud providers (off until you set them up):** OpenAI, Anthropic, Google Gemini and any OpenAI-compatible endpoint. A chat only uses the provider you pick; there is no fallback to another one.
- **Chat:** file and folder attachments, side-by-side model comparison, system prompt profiles, prompt library, JSON Schema output, thinking controls.
- **Previews:** web pages, React components and diagrams render in a sandboxed side panel.
- **Documents:** index your own files and add relevant passages to questions. Excerpts are not sent to cloud models unless you allow it.
- **Web search:** DuckDuckGo or SearXNG.
- **Tools (MCP):** local models only, and you approve calls. `guanaco mcp-sandbox` is a built-in code-running tool server that uses WSL containers, Docker or Podman.
- **Voice:** read replies aloud; dictate through a local whisper server or the browser.
- **Your data:** chats are JSON files on disk, with export, import, backup and restore.

![Chat view](docs/screenshots/chat.webp)

![Model picker with local and cloud providers](docs/screenshots/model-picker.webp)

![Provider settings](docs/screenshots/providers.webp)

<sub>Screenshots use demo data.</sub>

## Install

Prebuilt Windows and Linux downloads are on the [releases page](https://github.com/nrpeeee/guanaco/releases). To build from source, you need [Go](https://go.dev/dl/) 1.26 or newer. Either way you also need at least one model backend (Ollama is enabled by default).

```sh
git clone https://github.com/nrpeeee/guanaco.git
cd guanaco
```

### Windows

```bat
scripts\install.bat
```

Builds `Guanaco.exe` in the repository folder and adds a desktop shortcut. `scripts\install-web.bat` builds the browser edition, `Guanaco-Web.exe`, instead.

### Linux

The desktop edition needs a C compiler and the development packages for GTK 4, WebKitGTK 6.0 and X11.

```sh
./scripts/install.sh       # desktop edition
./scripts/install-web.sh   # browser edition, no GTK needed
```

Both install to `~/.local/bin` and add an app menu entry. `./scripts/app-image.sh` packages the browser edition as an AppImage in `dist/` (it downloads pinned, checksum-verified build tools if needed).

### Build by hand

```sh
go build -tags desktop ./cmd/guanaco   # desktop window
go build ./cmd/guanaco                 # opens in a browser
```

## Keyboard shortcuts

On macOS, use Cmd in place of Ctrl.

| Shortcut | Action |
|---|---|
| `Ctrl+Shift+O` | New chat |
| `Ctrl+K` | Search chats |
| `Ctrl+/` | Open the model picker |
| `Ctrl+.` | Show or hide the sidebar |
| `Enter` / `Shift+Enter` | Send / new line |
| `Ctrl+Enter` | Send (also when "Enter sends" is off) |
| `/` | Prompt library and commands |
| `Tab` | Jump to the next `{{placeholder}}` |
| `Esc` | Close a dialog, menu or preview, or stop a reply |

Desktop edition only:

| Shortcut | Action |
|---|---|
| `Ctrl+Shift+G` | Show or hide Guanaco from anywhere (where the system allows global shortcuts) |
| `Ctrl+N` | New chat |
| `Ctrl+W` | Hide to tray |
| `Ctrl+Q` | Quit |

Closing the desktop window hides it to the tray.

## Options

| Flag | Default | Meaning |
|---|---|---|
| `-port` | `3000` | Port to listen on (tries the next few if busy) |
| `-ollama` | `OLLAMA_HOST` or `http://127.0.0.1:11434` | Ollama URL |
| `-data` | see below | Data folder |
| `-browser` | `app` on Windows, else `tab` | Frameless Chromium window or normal tab (also `GUANACO_BROWSER`) |
| `-no-browser` | off | Don't open a browser |
| `-no-llama` | off | Don't auto-start `llama-server` |
| `-lan` | off | Allow other devices, with an access key |
| `-lan-cloud` | off | With `-lan`, also allow cloud providers and Ollama's cloud models |
| `-allow-mcp-edit` | off | Skip the OS confirmation when adding or editing MCP commands |
| `-version` | | Print the version |

llama.cpp is looked for in `~/llama.cpp`, with models in its `models` folder. Override with `LLAMA_DIR`, `LLAMA_MODELS`, `LLAMA_PORT`, `LLAMA_CTX`, `LLAMA_MAX_MODELS` and `LLAMA_EXTRA_ARGS`.

## Data and privacy

A `data` folder next to the executable is used if it exists. Otherwise:

- Windows: `%LocalAppData%\Guanaco`
- macOS: `~/Library/Application Support/Guanaco/data`
- Linux: `$XDG_DATA_HOME/guanaco` (default `~/.local/share/guanaco`)

API keys are encrypted (Windows DPAPI; AES-256-GCM elsewhere) and left out of backups and exports. Keys can also come from `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY` or `GOOGLE_API_KEY`.

By default Guanaco listens on loopback only. `-lan` serves **plain HTTP**, so use it only on a network you trust.

## Development

```sh
go test -tags desktop -race ./...
go vet -tags desktop ./...
node --check web/js/<file>.js
```

## License

[MIT](LICENSE). Bundled third-party code and fonts keep their own licenses, in [web/vendor/licenses](web/vendor/licenses).
