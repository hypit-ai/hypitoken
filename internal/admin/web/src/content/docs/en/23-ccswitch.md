---
slug: ccswitch
title: CCSwitch credential manager
group: Tools
order: 23
intro: Manage HypiToken configuration for Codex Desktop App with CC Switch, with optional Claude Code setup.
---

## 1. Download

Official website: **[https://ccswitch.io/](https://ccswitch.io/)**. Download the installer for your system, install it and launch CC Switch.

This guide defaults to Codex Desktop App on native Windows. Claude Code is not required. CC Switch manages configuration; Codex Desktop App runs your tasks.

## 2. Import Codex configuration

1. Install Codex Desktop App and open CC Switch.
2. On the HypiToken [Tokens page](/app/tokens), click **Use token**. **Codex** is selected by default.
3. Click **Open in CC Switch** and confirm the import; importing does not start Routing.
4. Preserve or restore ChatGPT sign-in as described in the [desktop guide](/docs/codex-cli), then quit Codex.
5. Open **Codex → Routing**, click **Start routing**, choose **Route here** on HypiToken and confirm the active marker.
6. Reopen Codex and keep CC Switch running in the background.

| Setting | Value |
| --- | --- |
| Name | HypiToken |
| Base URL | `https://api.novadiffusion.com/v1` |
| API key | Your HypiToken token |
| Windows config folder | `%USERPROFILE%\.codex` |

See [Codex Desktop App setup](/docs/codex-cli) for details. Confirm routing in the HypiToken request log after switching.

## 3. Claude Code (optional)

Install it using the [Claude Code guide](/docs/claude-code), then select the Claude Code tab in Use token and import. Its base URL is `https://api.novadiffusion.com`, without `/v1`; keep it separate from Codex's URL.

## 4. Troubleshooting

- **Nothing opens:** launch CC Switch and retry, or paste the copied import link into it.
- **Configuration has no effect:** enable the correct provider, fully quit and reopen the desktop app.
- **Cannot find config:** enter `%USERPROFILE%\.codex` in File Explorer, or check your custom `CODEX_HOME` directory.
- **Work browser authentication prompt:** preserve ChatGPT sign-in and follow the [desktop guide](/docs/codex-cli).

Terminal and WSL users should use the separate [Codex CLI guide](/docs/codex-cli-terminal).

## Recommended connection mode

Use **Codex → Routing → Start routing**, then choose **Route here** on HypiToken and verify the active marker. Importing alone does not start Routing. Keep ChatGPT sign-in and CC Switch running; see the [desktop guide](/docs/codex-cli) for setup, existing-session limitations and the official-quota exception. Avoid deleting login or session files to repair a conversation.

## GPT-6.3 Astra and Ultra

New imports default to `gpt-6.3-astra` and include `model_catalog_url` plus `[features] api_key_model_discovery = true` so API-key clients load the full HypiToken catalog. The default effort is high; select GPT-6.3 Astra with low, medium, high, xhigh, or max in Codex's `/model` picker.

CC Switch accepts the provider catalog URL but filters global `[features]` settings. For first-time setup, merge the following into the existing `[features]` table in Codex `config.toml` without duplicating the table, or use the complete manual setup from Use token:

```toml
[features]
api_key_model_discovery = true
```

 Preserve official sign-in and history. Foreground and daemon versions can differ; see [CLI setup and troubleshooting](/docs/codex-cli-terminal).
