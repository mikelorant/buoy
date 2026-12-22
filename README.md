# buoy

<p align="center"><img src="assets/logo.svg" alt="buoy logo" width="180" /></p>

Check local Docker or Podman container images against remote registries and pull updates interactively.

## What it does

`buoy` inspects your local images and checks remote registries for:

- **Digest refreshes** — same tag with a newer SHA
- **Newer semver tags** — patch, minor, or major version updates

It shows what will change and lets you select and pull updates with an explicit confirmation prompt before anything is downloaded.

## Install

```sh
go install github.com/mikelorant/buoy/cmd/buoy@latest
```

Or build from source:

```sh
git clone https://github.com/mikelorant/buoy.git
cd buoy
task build # or: go build -o bin/buoy ./cmd/buoy
```

## Usage

Run the interactive TUI (default):

```sh
buoy
```

Keybindings:

| Key | Action |
| --- | --- |
| `↑/↓` or `j/k` | Move cursor |
| `space` | Toggle image selection |
| `a` / `n` | Select all / none |
| `enter` / `u` | Review & confirm updates |
| `r` | Rescan images |
| `q` | Quit |

Run a non-interactive check:

```sh
buoy check
buoy check --json
```

## Options

| Flag | Description | Default |
| --- | --- | --- |
| `--runtime` | Container runtime (`auto`, `docker`, `podman`) | `auto` |
| `--icons` | Display Nerd Font status icons (`--icons=false` to disable) | `true` |
| `--concurrency` | Maximum concurrent registry checks | `6` |
| `--json` | Output JSON (on `buoy check`) | `false` |
| `-v, --version` | Show version | |
| `-h, --help` | Show help | |
