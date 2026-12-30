# winc-wakatime

[WakaTime](https://wakatime.com) automatic time tracking plugin for **Winc (`>=0.4.0`)**, built as a standalone Go code plugin communicating with Winc over Content-Length framed JSON-RPC 2.0.

## Features

- **Automatic tracking across all languages** via `main.documents: ["*"]`, plus `winc/activeEditorChanged`, `winc/documentSaved`, and `winc/selectionChanged` (also covers >16 MiB large files).
- **Official WakaTime heartbeat throttling**: 2-minute debounce for edits within the same file; immediate heartbeat on file switch or file save (`--write`).
- **Accurate cursor & file metadata**: sends `--lineno`, `--cursorpos`, `--lines-in-file`, and `--alternate-project` without retaining full document bodies in memory.
- **Status bar integration**: shows today's coding time (`wakatime-cli --today --output text`) in the Winc status bar; click to open the WakaTime dashboard.
- **Secure API key handling**: reads the optional `apiKey` secret setting from Winc's system credential store (`winc/getSecret`), falling back to `~/.wakatime.cfg`, and redacts `--key` in debug logs.

## Prerequisites

1. **Winc `>=0.4.0`**
2. **`wakatime-cli`** installed on your machine (lookup order: plugin `cliPath` setting → `~/.wakatime/wakatime-cli` → `PATH`).
   - Install guide: <https://wakatime.com/faq#install-cli>
   - Configure your API key either in `~/.wakatime.cfg` or in **Winc → Settings → Plugins → WakaTime → API Key**.

## Install in Winc (One-Click via Git)

1. Open **Settings → Plugins → Add Plugin → Git URL**.
2. Enter:
   ```text
   https://github.com/luojiedev/winc-wakatime
   ```
3. Winc automatically downloads and verifies the prebuilt binary for your OS/CPU (`macos`, `linux`, `windows` × `arm64`, `x64`) into `.winc-bin/`.
4. Enable **WakaTime** and approve the requested permissions (`file` and `${plugin:dir}/.winc-bin/winc-wakatime`).

## Local Build & Development

```bash
chmod +x scripts/build.sh
./scripts/build.sh
go test ./...
winc plugin check .
```

Then load the plugin in Winc via **Settings → Plugins → Add Plugin → Load Development Plugin** and select this directory.

## Cross-Platform Release Build

To produce ZIP archives and their `size` / `sha256` digests for `main.binaries`:

```bash
./scripts/build.sh --release
```

## License

MIT
