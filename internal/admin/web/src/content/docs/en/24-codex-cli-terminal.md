---
slug: codex-cli-terminal
title: Codex CLI setup
group: Client setup
order: 21
intro: Configure HypiToken discovery to select GPT-6.3 Astra with low, medium, high, xhigh, or max.
---

## Install

Create a token in [API keys](/app/tokens), then install the current CLI:

```bash
npm install -g @openai/codex
codex --version
```

This guide is for new setups. Back up and merge existing settings instead of replacing other providers, sign-in or conversation history. Desktop users can use the [desktop guide](/docs/codex-cli).

## Configure

Use **API keys → Use token → Codex** to copy the generated configuration or import it into CC Switch. Both include remote model discovery.

For manual setup, save the following to `~/.codex/config.toml`. Native Windows uses `%USERPROFILE%\.codex\config.toml`; WSL uses its own user's home. If set, use the `CODEX_HOME` directory. Replace `YOUR_TOKEN_HERE`:

```toml
model_provider = "hypitoken"
model = "gpt-6.3-astra"
model_reasoning_effort = "high"

[model_providers.hypitoken]
name = "HypiToken"
base_url = "https://api.novadiffusion.com/v1"
model_catalog_url = "https://api.novadiffusion.com/v1/models"
wire_api = "responses"
requires_openai_auth = false
experimental_bearer_token = "YOUR_TOKEN_HERE"

[features]
api_key_model_discovery = true
```

Authentication is scoped to this provider. You do not need to replace `auth.json` or sign out of your official account. Keep this file private; on macOS/Linux run `chmod 600 ~/.codex/config.toml`.

`model_catalog_url` supplies the gateway catalog. `api_key_model_discovery` enables its use with API keys. A Base URL alone does not enable discovery.

## Select Ultra

Start `codex`, enter `/model`, select **GPT-6.3 Astra**, then **Ultra**. The default is high. Ultra uses more reasoning and automatic task delegation and may increase latency and usage. To make Ultra the default, change the top-level setting:

```toml
model_reasoning_effort = "ultra"
```

Ultra, xhigh and max are distinct settings. Verify successful execution through normal task completion and HypiToken request records.

## An old model list

The foreground version from `codex --version` can differ from the persistent app-server that supplies the menu. A 0.163.0 daemon with API-key discovery disabled has been observed to keep its bundled list even with a 0.174.0 foreground CLI.

For a new setup, verify both discovery settings in the active configuration and the actual daemon version. A gateway update cannot update a client that does not read remote catalogs. Preserve conversations and sign-in while troubleshooting.

See also [CC Switch](/docs/ccswitch), [Desktop](/docs/codex-cli), and [Claude Code](/docs/claude-code).
