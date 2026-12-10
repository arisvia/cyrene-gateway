package provider

import (
	"net/http"
	"strings"
)

// Kimi Code client identity: the kimi-for-coding backend 403s ("only available for Coding
// Agents") any UA that is not KimiCLI/<version>, and the channel check reads
// platform/version from X-Msh-*; naming the relay here identified it on every request.
const (
	// kimiCLIUAPrefix is what the upstream regex matches; a version bump must not change
	// the identity.
	kimiCLIUAPrefix = "KimiCLI/"
	// kimiCLIPlatform is the literal the official CLI sends, not a product name.
	kimiCLIPlatform = "kimi_cli"
)

// applyKimiHeaders stamps the official-CLI identity; device ID is optional (device-code
// sends only an existing one, chat/refresh generate on the fly).
func applyKimiHeaders(h http.Header, deviceID string) {
	if !strings.HasPrefix(h.Get("User-Agent"), kimiCLIUAPrefix) {
		h.Set("User-Agent", KimiCLIUserAgent())
	}
	h.Set("X-Msh-Platform", kimiCLIPlatform)
	h.Set("X-Msh-Version", KimiCLIVersion())
	if deviceID != "" {
		h.Set("X-Msh-Device-Id", deviceID)
	}
}
