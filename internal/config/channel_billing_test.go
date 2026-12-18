package config

import "testing"

func TestClaudeChannelMultipliers(t *testing.T) {
	cfg, err := loadYAML(t, "claude_channel_multipliers:\n  claude-2.json: 0.2\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClaudeChannelMultiplier("claude-2.json") != .2 || cfg.ClaudeChannelMultiplier("other.json") != 1 {
		t.Fatal("channel rate or default did not survive config loading")
	}
	for _, value := range []string{"0", "-0.2", ".nan", ".inf"} {
		if _, err := loadYAML(t, "claude_channel_multipliers:\n  claude-2.json: "+value+"\n"); err == nil {
			t.Fatalf("accepted invalid channel rate %s", value)
		}
	}
}
