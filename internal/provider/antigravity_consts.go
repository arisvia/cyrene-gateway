package provider

// Antigravity protocol constants shared across handler, discovery, and usage.
const (
	AntigravityBaseURL  = "https://daily-cloudcode-pa.googleapis.com"
	AntigravityDailyURL = "https://daily-cloudcode-pa.sandbox.googleapis.com"
	// Version-gated: Google 404s tiers this fingerprint predates. Bump only when a new
	// model 404s — a newer UA can demand new headers and 403 the old call shape. Version
	// and cl mirror the official language_server --stamp build and MUST be bumped
	// together; mismatched pairing is itself a fingerprint fail.
	AntigravityUserAgent = "antigravity/hub/2.36.0 (aidev_client; os_type=darwin; arch=arm64; cl=1031268331)"
	AntigravityMetadata  = `{"ideType":"ANTIGRAVITY","platform":"PLATFORM_UNSPECIFIED","pluginType":"GEMINI"}`
)

// AntigravityAPIProviderInternal is the apiProvider enum upstream stamps on its own test
// endpoints.
const AntigravityAPIProviderInternal = "API_PROVIDER_INTERNAL"

// AntigravityInternalEngine flags non-servable catalog entries via upstream's own flags
// (isInternal/INTERNAL = test endpoints; requiresLeadInGeneration = inline-completion
// anchors) instead of id prefixes upstream may rename; verified live: tab_* anchors carry
// neither internal flag, only requiresLeadInGeneration identifies them.
func AntigravityInternalEngine(isInternal bool, apiProvider string, requiresLeadInGeneration bool) bool {
	return isInternal || requiresLeadInGeneration || apiProvider == AntigravityAPIProviderInternal
}
