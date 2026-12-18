---
slug: codex-cli-terminal
title: Codex CLI 接入
group: 客户端接入
order: 21
intro: 配置 HypiToken API、自动获取模型目录，选择 GPT-6.3 Astra 和 Ultra。
---

## 安装与准备

在 [密钥管理](/app/tokens) 创建 HypiToken 令牌，安装当前版本的 Codex CLI：

```bash
npm install -g @openai/codex
codex --version
```

本文面向首次接入。已有配置请先备份并合并设置，不要覆盖其他服务商、登录或会话。桌面端与 CC Switch 用户见 [桌面端教程](/docs/codex-cli)。

## 配置 HypiToken

推荐在 [密钥管理](/app/tokens) 的「使用令牌 → Codex」中复制生成的配置，或一键导入 CC Switch。两种方式使用相同的模型发现设置。

手动配置时，将下面内容保存到 `~/.codex/config.toml`。原生 Windows 使用 `%USERPROFILE%\.codex\config.toml`；WSL 使用 WSL 用户的目录。设置过 `CODEX_HOME` 时使用该目录。替换 `YOUR_TOKEN_HERE`：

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

密钥只用于此服务商，不需要覆盖 `auth.json` 或退出官方登录。配置文件含密钥，请勿公开；macOS / Linux 可执行 `chmod 600 ~/.codex/config.toml`。

| 配置项 | 用途 |
| --- | --- |
| `model` | 默认使用 GPT-6.3 Astra |
| `model_catalog_url` | 从 HypiToken 获取模型及推理档位 |
| `api_key_model_discovery` | 允许 API Key 接入时读取远端目录；只设置 Base URL 不足以启用 |
| `experimental_bearer_token` | 使用 HypiToken 令牌认证该服务商 |

## 选择模型与 Ultra

启动 `codex`，输入 `/model`，选择 **GPT-6.3 Astra**，再选择 **Ultra**。默认 high 适合日常使用；Ultra 会使用更高推理强度和自动任务委派，耗时与用量可能增加。

如需默认启用 Ultra，将顶层设置改为：

```toml
model_reasoning_effort = "ultra"
```

不要把 Ultra 改写成 xhigh 或 max；它们是不同档位。是否实际成功执行，以正常任务的完成结果及 HypiToken 请求记录为准。

## 模型列表仍是旧的

`codex --version` 显示的是前台版本，菜单可能由另一个常驻 app-server 提供。已确认旧后台 0.163.0 配合未启用模型发现的配置，会只显示内置模型，即使前台已经是 0.174.0。

首次接入后应确认实际使用的配置包含上面两个模型发现设置，并确认运行中的后台版本。单纯修改 API 网关无法更新一个不读取远端目录的客户端。保留原会话和登录，不要通过删除历史排障。

## 其他客户端

- [CC Switch 配置管理](/docs/ccswitch)
- [Codex Desktop App](/docs/codex-cli)
- [Claude Code](/docs/claude-code)
