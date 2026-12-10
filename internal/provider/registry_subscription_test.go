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

// TestIsSubscriptionConnection_UsesTheConnectionsOwnAuthMode pins the bug this
// function exists to fix: reading the channel default labelled a metered api-key
// connection as a subscription, so its real spend was subtracted from the spend
// total, and labelled an openai OAuth connection as metered, so a subscription's
// list-price equivalent was counted as money spent.
func TestIsSubscriptionConnection_UsesTheConnectionsOwnAuthMode(t *testing.T) {
	cases := []struct {
		id, authType string
		want         bool
		why          string
	}{
		// Channels that default to oauth but accept a metered api-key.
		{"kimi", "api-key", false, "kimi's api-key routes to the metered Moonshot endpoint"},
		{"qoder-cn", "api-key", false, "an api-key is metered whatever the channel default"},
		{"qoder", "api-key", false, "an api-key is metered whatever the channel default"},
		{"xai", "api-key", false, "xai's api-key is the pay-per-token console"},
		{"claude", "api-key", false, "an api-key is metered whatever the channel default"},
		{"codebuddy", "api-key", false, "an api-key is metered whatever the channel default"},
		{"codebuddy-cn", "api-key", false, "an api-key is metered whatever the channel default"},
		// The same channels on their subscription mode.
		{"kimi", "oauth", true, "oauth is the flat-fee coding plan"},
		{"qoder-cn", "oauth", true, "production traffic: every connection is oauth"},
		{"antigravity", "oauth", true, "oauth-only channel"},
		{"antigravity", "access_token", true, "access_token is an oauth credential"},
		// A channel that defaults to api-key but accepts oauth.
		{"openai", "oauth", true, "oauth routes to the ChatGPT subscription backend"},
		{"openai", "api-key", false, "the platform api-key is metered"},
		// No auth type recorded: fall back to the channel default.
		{"qoder-cn", "", true, "no auth type falls back to the channel default"},
		{"openai", "", false, "no auth type falls back to the channel default"},
		// Unknown channel stays metered.
		{"not-a-provider", "oauth", false, "an unknown channel is metered by default"},
		{"not-a-provider", "", false, "an unknown channel is metered by default"},
	}
	for _, c := range cases {
		if got := IsSubscriptionConnection(c.id, c.authType); got != c.want {
			t.Errorf("IsSubscriptionConnection(%q, %q) = %v, want %v (%s)", c.id, c.authType, got, c.want, c.why)
		}
	}
}

// TestIsSubscriptionConnection_DualAuthChannels pins that every channel offering
// both modes is classified by the mode, so a newly added dual-auth channel
// cannot silently regress to reading the default.
func TestIsSubscriptionConnection_DualAuthChannels(t *testing.T) {
	checked := 0
	for id, p := range Registry {
		hasOAuth, hasAPIKey := false, false
		for _, m := range p.AuthModes {
			switch m {
			case "oauth":
				hasOAuth = true
			case "api-key":
				hasAPIKey = true
			}
		}
		if !hasOAuth || !hasAPIKey {
			continue
		}
		checked++
		if IsSubscriptionConnection(id, "api-key") {
			t.Errorf("%s: an api-key connection must be metered", id)
		}
		if !IsSubscriptionConnection(id, "oauth") {
			t.Errorf("%s: an oauth connection must be a subscription", id)
		}
	}
	if checked == 0 {
		t.Fatal("no dual-auth channel was found in the registry")
	}
	t.Logf("checked %d dual-auth channels", checked)
}
