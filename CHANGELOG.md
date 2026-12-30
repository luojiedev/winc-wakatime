# Changelog

All notable changes to `winc-wakatime` will be documented in this file.

## [0.1.0] - 2026-12-30

### Added
- Initial Winc v0.4.0 code plugin implementation (`community.wakatime`) in Go.
- Automatic document tracking across all languages via `main.documents: ["*"]` plus `winc/activeEditorChanged`, `winc/documentSaved`, and `winc/selectionChanged`.
- Official WakaTime heartbeat throttling (2-minute debounce, immediate flush on file switch or save).
- Asynchronous `wakatime-cli` execution with automatic binary discovery, timeout control, and API key redaction.
- Status bar integration (`winc/setStatus`) displaying today's coding time and interactive actions to refresh status or open the WakaTime dashboard.
- Localization support for `en-US` and `zh-CN`.
