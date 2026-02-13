# SSM Tunnels

A small supervisor that keeps AWS SSM port-forwarding sessions alive, with YAML config, optional SSO auto-login, and optional local DNS aliases.

## Features

- Multiple concurrent SSM port-forwarding tunnels.
- Exponential backoff with jitter and max attempts.
- Optional uptime-based attempt reset.
- YAML config with CLI overrides.
- Default config location in `~/.ssm_tunnels/config.yaml`.
- `-init` to create a default config and `-edit` to open it in a terminal editor.
- Optional SSO auto-login (browser with device-code fallback).
- Optional local aliases:
  - `/etc/hosts` mode (legacy, requires sudo).
  - `dnsmasq` mode (recommended with `-dns`).
- `-list-hosts` and `-dry-run` utilities.

## Quick Start

```sh
go run . -init
VISUAL=vim go run . -edit

go run .
```

## Install (Makefile)

```sh
make install
```

If Go is not installed and you are on macOS with Homebrew:

```sh
make bootstrap
```

The binary is installed to `~/bin`. If it is not in your `PATH`, the install target prints the command to add it.

## Config

Default location (when `-config` is not used):

- `~/.ssm_tunnels/config.yaml`

Example:

```yaml
profile: your-aws-profile
documentName: AWS-StartPortForwardingSessionToRemoteHost
maxAttempts: 6
baseBackoff: 1s
maxBackoff: 30s
jitterRatio: 0.25
minUptimeToReset: 60s

dns:
  mode: hosts
  domain: tunnel
  port: 53535

tunnels:
  - name: postgres-15432
    target: i-xxxxxxxxxxxxxxxxx
    localHost: db.tunnel
    parameters: '{"host":["db.example.com"],"portNumber":["5432"],"localPortNumber":["15432"]}'
  - name: redis-16379
    target: i-xxxxxxxxxxxxxxxxx
    localHost: redis.tunnel
    parameters: '{"host":["redis.example.com"],"portNumber":["6379"],"localPortNumber":["16379"]}'
```

### `dns` settings

- `mode`: `none`, `hosts`, or `dnsmasq`.
- `domain`: required for `dnsmasq` (e.g., `tunnel`).
- `port`: local dnsmasq port (default `53535`).

When `-dns` is used, `dns.mode` is forced to `dnsmasq` and hostname aliases are enabled. Without `-dns`, hostname handling is skipped entirely.

## Usage

```sh
go run .
```

### Flags

- `-config <path>`: config file path (default: `~/.ssm_tunnels/config.yaml`).
- `-init`: create default config if missing.
- `-edit`: open default config in terminal editor (`$VISUAL`, `$EDITOR`, fallback `nano`).
- `-dns`: enable dnsmasq aliases and auto-install via Homebrew if missing.
- `-list-hosts`: list `localHost` aliases and exit.
- `-dry-run`: validate config and DNS preflight without starting tunnels.
- `-profile`, `-target`, `-document-name`: config overrides. (`-target` overrides all tunnel targets.)
- `-max-attempts`, `-base-backoff`, `-max-backoff`, `-jitter-ratio`, `-min-uptime-reset`: retry/backoff overrides.

## Local DNS (dnsmasq)

When `-dns` is used:

1. The app checks for `dnsmasq` and installs it with Homebrew on macOS if missing.
2. A per-domain resolver is created once under `/etc/resolver/<domain>` (requires sudo).
3. dnsmasq runs on `127.0.0.1:<port>` and answers only the configured `localHost` names.

Example:

```sh
go run . -dns
```

Then connect using your aliases:

- `db.tunnel:15432`
- `redis.tunnel:16379`

## Notes

- `/etc/hosts` mode edits the system hosts file and requires sudo. Use `dnsmasq` for safer per-run behavior.
- `localHost` aliases are only used when DNS mode is enabled.
- If you see warnings about duplicate `localHost`, pick unique names.
