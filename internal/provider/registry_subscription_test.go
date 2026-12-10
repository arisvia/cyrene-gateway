package provider

import "testing"

// TestIsSubscriptionChannel pins which channels bill a flat fee rather than per
// token. The classification is what keeps a list-price equivalent out of the
// spend total, so both directions matter: a metered channel mislabelled as a
// subscription would hide real spend, and an unknown id treated as metered is the
// safe default for a custom api-key connection.
func TestIsSubscriptionChannel(t *testing.T) {
	subscription := []string{
		"antigravity", "claude", "cursor", "github", "qoder", "qoder-cn",
		"kimi", "cline", "kilocode", "grok-cli", "codebuddy", "codebuddy-cn",
	}
	for _, id := range subscription {
		if !IsSubscriptionChannel(id) {
			t.Errorf("%s: OAuth channel must be reported as subscription", id)
		}
	}

	metered := []string{
		"openai", "deepseek", "anthropic", "mistral", "groq", "cohere",
		"cerebras", "perplexity", "fireworks", "together", "deepinfra", "nvidia",
		"custom-openai", "custom-anthropic",
		// Unknown ids are custom api-key connections: metered by default, because
		// guessing otherwise would mislabel real spend.
		"not-a-provider", "",
	}
	for _, id := range metered {
		if IsSubscriptionChannel(id) {
			t.Errorf("%s: must not be reported as subscription", id)
		}
	}
}

// TestIsSubscriptionChannel_MatchesRegistryAuthType guards against the helper
// drifting from the registry it derives from: every oauth entry must classify as
// a subscription and no api-key entry may.
func TestIsSubscriptionChannel_MatchesRegistryAuthType(t *testing.T) {
	if len(Registry) == 0 {
		t.Fatal("registry is empty")
	}
	checked := 0
	for id, p := range Registry {
		want := p.AuthType == "oauth"
		if got := IsSubscriptionChannel(id); got != want {
			t.Errorf("%s (authType=%q): IsSubscriptionChannel = %v, want %v", id, p.AuthType, got, want)
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no registry entries were checked")
	}
}
