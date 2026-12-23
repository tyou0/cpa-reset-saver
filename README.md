# Reset Saver

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) plugin that uses your banked Codex and Claude resets before they expire.

OpenAI and Anthropic sometimes give subscribers a banked reset: a refill of your usage limits that you apply yourself before a deadline. If you forget, it is gone. Reset Saver watches the accounts signed in to CLIProxyAPI. When a reset is still unused two minutes before it expires, the plugin uses it for you. Until then you can use it yourself as usual.

## Install

Open the plugin store in the CLIProxyAPI Management Center, install **Reset Saver** and enable it. Plugins must be switched on in `config.yaml`:

```yaml
plugins:
  enabled: true
```

To install by hand, download the zip for your system from the [latest release](https://github.com/tyou0/cpa-reset-saver/releases/latest). Put the file inside it in your plugins folder, for example `plugins/linux/amd64/`, then add this to `config.yaml`:

```yaml
plugins:
  enabled: true
  configs:
    reset-saver:
      enabled: true
```

The release has builds for macOS, Linux (glibc 2.28 or newer) and Windows, each for amd64 and arm64.

## Setting

| Setting | Default | Meaning |
| --- | --- | --- |
| `minutes_before_expiry` | `2` | How many minutes before it expires a reset is used, from 1 to 2880 (48 hours). |

You can change it in the Management Center or under `plugins.configs.reset-saver`. It applies without a restart. Choose a longer time if:

- **The computer running CLIProxyAPI is not always on.** The plugin can only act while the proxy is running, so a reset that expires while the computer sleeps is lost.
- **Several resets expire together.** Each one needs some usage to clear. A longer time lets you use part of your limit between them.

## What it does

1. Every hour it asks OpenAI and Anthropic which banked resets each account has, and writes the next expiry to the proxy log.
2. When the time comes it checks again and uses the reset that expires first.
3. It clears the proxy's cooldown for that account, so requests can use it again at once.
4. If the provider cannot be reached or declines, it tries again until the reset expires.

It leaves disabled accounts and API keys alone.

## Good to know

- **A reset can move your weekly limit.** The provider may start a new weekly period from the moment the reset is used. If your limit was about to refill anyway, you gain little. The plugin does not weigh this up, it only stops resets from expiring unused.
- **Some resets cannot be used.** OpenAI declines a reset when none of your limits has been touched. Some Claude resets only work once you have reached a limit. The plugin logs the answer and the reset expires.
- **These are private endpoints.** The plugin calls the same addresses as the Codex and Claude Code apps and the Management Center. The providers do not document them and can change them at any time. If that happens, the plugin stops finding resets until it is updated.
- **Testing so far.** The plugin has been tested inside CLIProxyAPI 8.1.36 against simulated providers. No reset on a real account had been used by it when this version was released.

## Privacy

The plugin gets each account's access token from CLIProxyAPI and sends it only to `chatgpt.com` or `api.anthropic.com`. Requests go through your global proxy, or through the account's own `proxy_url` if it has one. The plugin stores nothing on disk. Its log lines identify accounts by their auth index.

## Build and test

You need Go 1.26 or newer and a C compiler.

```sh
go test ./...

# The compiled plugin inside a real CLIProxyAPI, with made-up accounts and no network
CPA_BIN=/path/to/cli-proxy-api go test -v -run TestInsideCLIProxyAPI ./...

go build -buildmode=c-shared -o reset-saver.so .   # .dylib on macOS, .dll on Windows
```

Pushing a tag such as `v0.1.0` builds, tests and publishes a release.

## License

[Apache 2.0](LICENSE)
