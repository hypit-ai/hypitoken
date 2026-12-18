package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUserRoutingPolicyLoad(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		valid      bool
	}{
		{"absent", "{}", true},
		{"valid", "user_routing_policies:\n- name: dedicated\n  user_ids: [93, 94]\n  openai_channel_priority: [station, backup]\n", true},
		{"duplicate user", "user_routing_policies:\n- {name: a, user_ids: [93], openai_channel_priority: [station]}\n- {name: b, user_ids: [93], openai_channel_priority: [backup]}", false},
		{"duplicate name", "user_routing_policies:\n- {name: a, user_ids: [93], openai_channel_priority: [station]}\n- {name: a, user_ids: [94], openai_channel_priority: [backup]}", false},
		{"zero user", "user_routing_policies: [{name: a, user_ids: [0], openai_channel_priority: [station]}]", false},
		{"empty channels", "user_routing_policies: [{name: a, user_ids: [93]}]", false},
		{"duplicate channels", "user_routing_policies: [{name: a, user_ids: [93], openai_channel_priority: [station, station]}]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
			if tc.name == "valid" {
				if p := cfg.UserRoutingPolicy(94); p == nil || p.Name != "dedicated" || p.OpenAIChannelPriority[0] != "station" {
					t.Fatalf("policy=%v", p)
				}
				if cfg.UserRoutingPolicy(95) != nil {
					t.Fatal("policy leaked to another user")
				}
			}
		})
	}
}
