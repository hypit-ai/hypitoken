package config

import (
	"fmt"
	"strings"
)

// UserRoutingPolicy is an operator-managed routing group, independent of
// pricing groups and credential ownership. Unavailable preferences fall back
// to normal routing. An account can belong to only one policy.
type UserRoutingPolicy struct {
	Name                  string   `yaml:"name"`
	UserIDs               []int64  `yaml:"user_ids"`
	OpenAIChannelPriority []string `yaml:"openai_channel_priority"`
}

func validateUserRoutingPolicies(policies []UserRoutingPolicy) error {
	names, users := map[string]bool{}, map[int64]bool{}
	for _, p := range policies {
		if p.Name == "" || p.Name != strings.TrimSpace(p.Name) || names[p.Name] || len(p.UserIDs) == 0 || len(p.OpenAIChannelPriority) == 0 {
			return fmt.Errorf("user_routing_policies: require unique names, user_ids and openai_channel_priority")
		}
		names[p.Name] = true
		for _, id := range p.UserIDs {
			if id <= 0 || users[id] {
				return fmt.Errorf("user_routing_policies: user IDs must be positive and belong to only one policy")
			}
			users[id] = true
		}
		channels := map[string]bool{}
		for _, id := range p.OpenAIChannelPriority {
			if id == "" || id != strings.TrimSpace(id) || channels[id] {
				return fmt.Errorf("user_routing_policies: channel IDs must be nonempty and unique within a policy")
			}
			channels[id] = true
		}
	}
	return nil
}

func (c *Config) UserRoutingPolicy(userID int64) *UserRoutingPolicy {
	if c == nil || userID <= 0 {
		return nil
	}
	for i := range c.UserRoutingPolicies {
		for _, id := range c.UserRoutingPolicies[i].UserIDs {
			if id == userID {
				return &c.UserRoutingPolicies[i]
			}
		}
	}
	return nil
}
