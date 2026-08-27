# Clipshare

A tiny shared clipboard for machines on a Tailscale tailnet: one plain-text buffer synchronized live between browsers, plus file/image attachments.

- One self-contained Go binary at runtime
- No database, frontend framework, Node, Python, or third-party Go modules
- Plain `<textarea>`: no rich-text formatting
- Live updates via Server-Sent Events (SSE)
- Attachments stored as ordinary files
- Text stored as ordinary `text.txt`
- Defaults to localhost so Tailscale Serve can expose it safely

## Build

Requires Go 1.23 or newer **only on the machine doing the build**.

Build binaries for Linux, Windows, and macOS on amd64 and arm64:

```sh
go run build.go
```

Outputs go into `dist/`.

Build only for the machine you are currently on:

```sh
go run build.go --current
```

## Run

```sh
./clipshare-linux-amd64
```

Defaults:

```text
listen:       127.0.0.1:3210
data:         ./clipshare-data
max text:     128 MiB
max upload:   16 GiB per request
```

The data directory is created automatically:

```text
clipshare-data/
├── text.txt
└── attachments/
```

Options:

```text
-listen string
      address to listen on (default "127.0.0.1:3210")
-data-dir string
      directory for persisted text and attachments (default "./clipshare-data")
-max-text string
      maximum shared text size, e.g. 128M or 0 for unlimited (default "128M")
-max-upload string
      maximum size per upload request, e.g. 16G or 0 for unlimited (default "16G")
```

Size suffixes `K`, `M`, `G`, and `T` use powers of 1024. `max upload` applies to the combined file content in one upload request; selecting multiple files uploads them together. Both limits can be overridden at runtime, and `0` disables the corresponding application-level limit.

## Tailscale

If HTTPS 443 is already being used by another Tailscale Serve service, expose Clipshare on a different HTTPS port:

```sh
tailscale serve --bg --https=8443 http://127.0.0.1:3210
```

Then open the resulting `https://<machine>.<tailnet>.ts.net:8443/` URL from another device on the tailnet.

Keeping Clipshare bound to `127.0.0.1` means it is not directly exposed on the LAN. Tailscale Serve handles the tailnet-facing HTTPS endpoint. HTTPS also allows the browser's Clipboard API to work where supported.

You can instead run Clipshare on any other always-on machine connected to the same tailnet.

## Behavior

Text changes are debounced briefly and sent as the complete text buffer. The server persists them atomically and broadcasts the newest buffer to connected browsers. This intentionally uses last-write-wins semantics rather than CRDT/Google-Docs-style collaborative editing.

Files can be selected, dragged into the page, or pasted from the clipboard. Uploaded files are streamed directly to disk. The UI shows aggregate upload progress (percentage and transferred/total bytes) for the current upload request. Duplicate filenames become `name (2).ext`, `name (3).ext`, and so on.

## Test

```sh
go test ./...
go test -race ./...
```
