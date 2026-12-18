import assert from "node:assert/strict";
import { test } from "node:test";
import { buildCCSwitchURL, claudeCodeConfig, claudeCodeEnv, codexConfigToml, codexConfig } from "../src/lib/onboarding-links";

const config = { token: "sk-test-only", baseUrl: "https://gateway.example/", providerName: "Test Gateway" };

test("Claude imports only provider connection settings, including when a caller supplies a model", () => {
  const expected = new URLSearchParams({
    resource: "provider", app: "claude", name: config.providerName,
    endpoint: "https://gateway.example", apiKey: config.token,
    homepage: "https://gateway.example", enabled: "true",
  });
  for (const opts of [undefined, { model: "claude-sonnet-5" }]) {
    assert.equal(buildCCSwitchURL(config, "claude", opts), `ccswitch://v1/import?${expected}`);
  }
});

test("Codex imports its default model and Responses endpoint", () => {
  const p = new URL(buildCCSwitchURL(config, "codex")).searchParams;
  assert.equal(p.get("model"), "gpt-6.3-astra");
  assert.equal(p.get("endpoint"), "https://gateway.example/v1");
});

test("model and credential characters round-trip without duplicate encoding", () => {
  const token = "sk-test+only/&=中文";
  const model = "vendor/model+custom&value=1";
  const p = new URL(buildCCSwitchURL({ ...config, token, providerName: "测试服务商" }, "codex", { model })).searchParams;
  assert.equal(p.get("apiKey"), token);
  assert.equal(p.get("name"), "测试服务商");
  assert.equal(p.get("model"), model);
  for (const key of ["icon", "fableModel", "haikuModel", "sonnetModel", "opusModel"]) assert.equal(p.has(key), false);
});

test("empty optional model fields are omitted as in New API", () => {
  const p = new URL(buildCCSwitchURL(config, "codex", { model: "" })).searchParams;
  for (const key of ["model", "haikuModel", "sonnetModel", "opusModel", "icon"]) assert.equal(p.has(key), false);
});

for (const os of ["macOS", "Linux", "Windows"] as const) {
  test(`${os} Claude shell setup selects the real local classifier without bypassing permissions`, () => {
    const prefix = os === "Windows" ? "$env:" : "export ";
    assert.equal(
      claudeCodeEnv(config, os),
      [
        `${prefix}ANTHROPIC_BASE_URL="https://gateway.example"`,
        `${prefix}ANTHROPIC_AUTH_TOKEN="${config.token}"`,
        `${prefix}CLAUDE_CODE_AUTO_MODE_SERVER="0"`,
      ].join("\n"),
    );
  });

  test(`${os} Claude settings preserve auth and only configure local auto-mode classification`, () => {
    const snippet = claudeCodeConfig(config, os);
    const settings = JSON.parse(snippet.slice(snippet.indexOf("{"), snippet.lastIndexOf("}") + 1));
    assert.deepEqual(settings, {
      env: {
        ANTHROPIC_BASE_URL: "https://gateway.example",
        ANTHROPIC_AUTH_TOKEN: config.token,
        CLAUDE_CODE_AUTO_MODE_SERVER: "0",
      },
    });
  });
}


test("CC Switch carries exactly the manual discovery configuration", () => {
  for (const providerName of ["HypiToken", "中文服务商", 'Quoted "provider"']) {
    const cfg = {...config, providerName};
    const params = new URL(buildCCSwitchURL(cfg, "codex")).searchParams;
    const payload = JSON.parse(Buffer.from(params.get("config")!, "base64").toString("utf8"));
    assert.equal(payload.config, codexConfigToml(cfg));
    assert.match(payload.config, /model_catalog_url = "https:\/\/gateway.example\/v1\/models"/);
    assert.match(payload.config, /api_key_model_discovery = true/);
    assert.match(payload.config, /experimental_bearer_token = "sk-test-only"/);
    assert.match(payload.config, /requires_openai_auth = false/);
  }
});
test("custom model survives full CC Switch payload", () => {
 const model = 'vendor/model+custom';
 const p = new URL(buildCCSwitchURL(config,"codex",{model})).searchParams;
 const payload = JSON.parse(Buffer.from(p.get("config")!,"base64").toString("utf8"));
 assert.equal(payload.config,codexConfigToml(config,model));
});
for (const os of ["macOS","Linux","Windows"] as const) {
 test(`${os} new-user setup carries discovery and preserves official auth`, () => {
  const snippet=codexConfig(config,os);
  assert.ok(snippet.includes(codexConfigToml(config)));
  assert.ok(!snippet.includes("auth.json"));
 });
}
