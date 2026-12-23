# Reset Saver

A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) plugin that uses your banked usage resets before they expire.

Some coding subscriptions give you a banked reset: a refill of your usage limits that you apply yourself before a deadline. If you forget, it is gone. Reset Saver watches your accounts. When a reset is still unused two minutes before it expires, the plugin uses it for you and tries again if that fails. Until then you can use it yourself as usual.

| Subscription | What it uses | Setup |
| --- | --- | --- |
| Codex (ChatGPT) | Banked resets | None, it finds your accounts in CLIProxyAPI |
| Claude | Banked resets | None |
| Antigravity | Banked resets, once Google offers them | None |
| GLM Coding Plan (Z.ai, BigModel) | 5-hour and weekly reset cards | Add your API key in the settings |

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

## Settings

You can change these in the Management Center or under `plugins.configs.reset-saver` in `config.yaml`. They apply without a restart.

| Setting | Default | Meaning |
| --- | --- | --- |
| `minutes_before_expiry` | `2` | How many minutes before it expires a reset is used, from 1 to 2880 (48 hours). |
| `retries` | `3` | How often to try again if a reset could not be used, from 0 to 10. The tries are spread evenly over the time that is left. With the defaults that is 2:00, 1:30, 1:00 and 0:30 before expiry. |
| `glm_api_keys` | none | GLM Coding Plan API keys whose reset cards should be used too. CLIProxyAPI does not share its own API keys with plugins, so they are needed here as well. |
| `glm_host` | `api.z.ai` | Where the GLM keys belong: `api.z.ai` (international) or `open.bigmodel.cn` (China). |

```yaml
plugins:
  configs:
    reset-saver:
      enabled: true
      minutes_before_expiry: 10
      retries: 5
      glm_api_keys: ["your-glm-key"]
```

Choose a longer time if:

- **The computer running CLIProxyAPI is not always on.** The plugin can only act while the proxy is running, so a reset that expires while the computer sleeps is lost.
- **Several resets expire together.** Only one is used per try, because a second one would find nothing left to refill. A longer time lets you use part of your limit in between.

## What it does

1. Every hour it asks each provider which banked resets your accounts have, and writes the next expiry to the proxy log.
2. When the time comes it checks again and uses the reset that expires first.
3. If the provider cannot be reached or declines, it tries again as often as you set.
4. It clears the proxy's cooldown for that account, so requests can use it again at once.

It leaves disabled accounts alone.

## Good to know

- **A reset can move your weekly limit.** The provider may start a new weekly period from the moment the reset is used. If your limit was about to refill anyway, you gain little. The plugin does not weigh this up, it only stops resets from expiring unused.
- **Some resets cannot be used.** OpenAI declines a reset when none of your limits has been touched. Some Claude resets only work once you have reached a limit. The log shows the reason for every try.
- **Antigravity is not live yet.** As of December 2026 Google has not announced banked resets for Antigravity. The plugin already looks for them, in the format CLIProxyAPI's own source describes. According to [early reports](https://www.testingcatalog.com/google-prepares-reset-button-for-antigravity-banked-resets/), Google will only accept one when less than 20% of your quota is left.
- **These are private endpoints.** The plugin calls the same addresses as the providers' own apps. The providers do not document them and can change them at any time. If that happens, the plugin stops finding resets until it is updated.
- **Testing so far.** The plugin has been tested inside CLIProxyAPI 8.1.1, 8.1.14 and 8.1.36 against simulated providers. No reset on a real account had been used by it when this version was released.

## Privacy

The plugin gets each account's access token from CLIProxyAPI and sends it only to that account's provider: `chatgpt.com`, `api.anthropic.com` or `daily-cloudcode-pa.googleapis.com`. GLM keys go only to the host you chose. Requests go through your global proxy, or through the account's own `proxy_url` if it has one. The plugin stores nothing on disk. Its log lines identify accounts by their auth index and never contain a token or key.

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
