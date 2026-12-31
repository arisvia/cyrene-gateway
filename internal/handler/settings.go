package handler

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/arisvia/cyrene-gateway/internal/auth"
	"github.com/arisvia/cyrene-gateway/internal/db"
	"github.com/arisvia/cyrene-gateway/internal/provider"
	"github.com/arisvia/cyrene-gateway/internal/rtk"
)

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := s.DB.GetSettings()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get settings"})
		return
	}
	// Redact PasswordHash from settings response and populate HasPassword flag
	sanitized := *settings
	sanitized.HasPassword = settings.PasswordHash != ""
	sanitized.PasswordHash = ""
	if sanitized.AccountRoutingStrategy == "" {
		sanitized.AccountRoutingStrategy = provider.RoutingStrategyAffinity
	}
	normalizeAutoCheckinSettings(&sanitized)
	writeJSON(w, http.StatusOK, sanitized)
}

func normalizeAutoCheckinSettings(s *db.Settings) {
	if s == nil {
		return
	}
	if !isValidHHMM(s.AutoCheckinStartTime) {
		s.AutoCheckinStartTime = "10:10"
	}
	if s.AutoCheckinIntervalHours <= 0 {
		s.AutoCheckinIntervalHours = 24
	} else if s.AutoCheckinIntervalHours > 168 {
		s.AutoCheckinIntervalHours = 168
	}
	if s.AutoCheckinJitterMinutes < 0 {
		s.AutoCheckinJitterMinutes = 0
	} else if s.AutoCheckinJitterMinutes > 360 {
		s.AutoCheckinJitterMinutes = 360
	}
	if s.AutoCheckinStaggerSeconds < 0 {
		s.AutoCheckinStaggerSeconds = 0
	} else if s.AutoCheckinStaggerSeconds > 600 {
		s.AutoCheckinStaggerSeconds = 600
	}
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read request body"})
		return
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil || probe == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	var settings db.Settings
	if err := json.Unmarshal(raw, &settings); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}

	current, err := s.DB.GetSettings()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get settings"})
		return
	}

	// Passwords are only mutated via /api/auth/password; never accept passwordHash from settings API.
	if current != nil {
		settings.PasswordHash = current.PasswordHash
	} else {
		settings.PasswordHash = ""
	}

	// Guard: cannot require login without an initialized password (prevents lockout)
	if settings.RequireLogin && settings.PasswordHash == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "admin password must be configured before enabling login requirement"})
		return
	}
	// Guard: cannot disable login requirement when accessing from public WAN or tunnel domain
	if current != nil && current.RequireLogin && !settings.RequireLogin && auth.IsPublicWANRequest(r) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot disable login requirement when accessing from public WAN"})
		return
	}
	if !rtk.IsValidRTKLevel(settings.RTKLevel) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid rtkLevel: must be lossless, balanced, or aggressive"})
		return
	}
	if !provider.IsValidAccountRoutingStrategy(settings.AccountRoutingStrategy) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid accountRoutingStrategy: must be affinity or balanced"})
		return
	}
	if settings.AccountRoutingStrategy == "" {
		settings.AccountRoutingStrategy = provider.RoutingStrategyAffinity
	}
	if current != nil {
		if _, ok := probe["autoCheckinJitterMinutes"]; !ok {
			settings.AutoCheckinJitterMinutes = current.AutoCheckinJitterMinutes
		}
		if _, ok := probe["autoCheckinStaggerSeconds"]; !ok {
			settings.AutoCheckinStaggerSeconds = current.AutoCheckinStaggerSeconds
		}
	}
	normalizeAutoCheckinSettings(&settings)
	if err := s.DB.SaveSettings(&settings); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save settings"})
		return
	}
	if s.Cache != nil && current != nil && cacheAffectingSettingsChanged(current, &settings) {
		s.Cache.Clear()
	}
	writeJSON(w, http.StatusOK, map[string]string{"ok": "true"})
}

// handlePatchSettings merges a partial JSON object into the existing settings.
// This allows the frontend to update individual fields without needing to send
// the full settings blob.
func (s *Server) handlePatchSettings(w http.ResponseWriter, r *http.Request) {
	var patch map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil || patch == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}

	current, err := s.DB.GetSettings()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to get settings"})
		return
	}
	// Strip case-insensitively so callers cannot overwrite or wipe passwordHash via casing.
	for k := range patch {
		if strings.EqualFold(k, "passwordHash") || strings.EqualFold(k, "hasPassword") {
			delete(patch, k)
		}
	}

	// Marshal current settings, unmarshal patch on top, re-save
	currentBytes, _ := json.Marshal(current)
	var merged map[string]json.RawMessage
	json.Unmarshal(currentBytes, &merged)
	maps.Copy(merged, patch)
	mergedBytes, _ := json.Marshal(merged)

	var updated db.Settings
	if err := json.Unmarshal(mergedBytes, &updated); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid patch data"})
		return
	}
	if current != nil {
		updated.PasswordHash = current.PasswordHash
	} else {
		updated.PasswordHash = ""
	}

	// Guard: cannot require login without an initialized password (prevents lockout)
	if updated.RequireLogin && updated.PasswordHash == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "admin password must be configured before enabling login requirement"})
		return
	}
	// Guard: cannot disable login requirement when accessing from public WAN or tunnel domain
	if current.RequireLogin && !updated.RequireLogin && auth.IsPublicWANRequest(r) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot disable login requirement when accessing from public WAN"})
		return
	}
	if !rtk.IsValidRTKLevel(updated.RTKLevel) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid rtkLevel: must be lossless, balanced, or aggressive"})
		return
	}
	if !provider.IsValidAccountRoutingStrategy(updated.AccountRoutingStrategy) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid accountRoutingStrategy: must be affinity or balanced"})
		return
	}
	if updated.AccountRoutingStrategy == "" {
		updated.AccountRoutingStrategy = provider.RoutingStrategyAffinity
	}
	normalizeAutoCheckinSettings(&updated)
	if err := s.DB.SaveSettings(&updated); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save settings"})
		return
	}
	if s.Cache != nil && cacheAffectingSettingsChanged(current, &updated) {
		s.Cache.Clear()
	}
	writeJSON(w, http.StatusOK, map[string]string{"ok": "true"})
}

func (s *Server) handleGetCacheStats(w http.ResponseWriter, r *http.Request) {
	if s.Cache == nil {
		writeJSON(w, http.StatusOK, map[string]any{"entries": 0, "hits": 0, "misses": 0})
		return
	}
	writeJSON(w, http.StatusOK, s.Cache.Stats())
}

func cacheAffectingSettingsChanged(a, b *db.Settings) bool {
	if a == nil || b == nil {
		return true
	}
	if a.ResponseCacheEnabled != b.ResponseCacheEnabled ||
		a.ResponseCacheTTL != b.ResponseCacheTTL ||
		a.ResponseCacheAll != b.ResponseCacheAll ||
		a.RTKEnabled != b.RTKEnabled ||
		a.RTKLevel != b.RTKLevel ||
		a.CavemanEnabled != b.CavemanEnabled ||
		a.CavemanLevel != b.CavemanLevel ||
		a.PonytailEnabled != b.PonytailEnabled ||
		a.PonytailLevel != b.PonytailLevel ||
		a.LoopGuardEnabled != b.LoopGuardEnabled ||
		a.AutoPromptCache != b.AutoPromptCache ||
		!slices.Equal(a.TokenSaverExclude, b.TokenSaverExclude) {
		return true
	}
	return false
}

func (s *Server) handleClearCache(w http.ResponseWriter, r *http.Request) {
	if s.Cache != nil {
		s.Cache.Clear()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
