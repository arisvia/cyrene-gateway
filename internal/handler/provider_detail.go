package handler

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/arisvia/cyrene-gateway/internal/db"
	"github.com/arisvia/cyrene-gateway/internal/model"
	"github.com/arisvia/cyrene-gateway/internal/provider"
)

// customModel is a user-defined model attached to a specific connection.
type customModel struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// loadCustomModels reads the custom model list for a connection from the KV store.
func (s *Server) loadCustomModels(connID string) []customModel {
	raw, err := s.DB.KVGet(model.KVScopeCustomModels, connID)
	if err != nil || raw == "" {
		return nil
	}
	var models []customModel
	if err := json.Unmarshal([]byte(raw), &models); err != nil {
		return nil
	}
	return models
}

// saveCustomModels persists the custom model list for a connection.
func (s *Server) saveCustomModels(connID string, models []customModel) error {
	data, err := json.Marshal(models)
	if err != nil {
		return err
	}
	return s.DB.KVSet(model.KVScopeCustomModels, connID, string(data))
}

// ModelMetaOverride stores user-customized metadata for a model.
type ModelMetaOverride struct {
	DisplayName   string `json:"displayName,omitempty"`
	ContextLength int    `json:"contextLength,omitempty"`
	MaxOutput     int    `json:"maxOutputTokens,omitempty"`
}

// ProviderModelItem represents a model in the provider detail response with its enabled and free status.
type ProviderModelItem struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	ContextLength int    `json:"contextLength,omitempty"`
	MaxOutput     int    `json:"maxOutputTokens,omitempty"`
	// Created is the model's public release stamp in Unix seconds, resolved from
	// the models.dev catalog — the same match that feeds /v1/models. Zero means
	// the catalog has no date for this model, and the panel shows nothing.
	Created     int64   `json:"created,omitempty"`
	PriceFactor float64 `json:"priceFactor,omitempty"`
	Enabled     bool    `json:"enabled"`
	IsFree      bool    `json:"isFree,omitempty"`
	CanEdit     bool    `json:"canEdit"`
	HasOverride bool    `json:"hasOverride,omitempty"`
	// Usage30dRequests / Usage30dTokens aggregate the trailing 30 natural days
	// from the daily usage blobs, so the panel can offer "most used" sorting
	// without a second round trip (new-api model-square parity).
	Usage30dRequests int `json:"usage30dRequests,omitempty"`
	Usage30dTokens   int `json:"usage30dTokens,omitempty"`
}

// handleGetProviderModels returns registry models + live synced models + custom models for a connection.
func (s *Server) handleGetProviderModels(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	conn, err := s.DB.GetConnection(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "connection not found"})
		return
	}
	// 2. 获取实时同步抓取的 Live 缓存模型并合并
	seen := make(map[string]bool)
	cachedPriceFactors := make(map[string]float64)
	cachedFree := make(map[string]bool)
	var unifiedModels []provider.ModelRef
	cachedModels, stale := s.cachedProviderModels(conn.Provider)
	if stale {
		// The 6h auto-sync normally keeps this fresh; reaching here means every
		// attempt failed (dead credential, upstream outage). Re-fetch now rather
		// than showing the operator a multiplier that has since changed upstream.
		// Refresh on a copy: syncConnectionModels rotates the token in place.
		fresh := *conn
		s.claimModelSync(conn.ID, func() { s.syncConnectionModels(&fresh) })
	}
	for _, m := range cachedModels {
		// 过滤生图专用模型（避免在文本会话中展示）
		if strings.Contains(strings.ToLower(m.ID), "-image") {
			continue
		}
		name := m.DisplayName
		if name == "" || name == m.ID {
			name = model.FormatFallbackDisplayName(m.ID)
		}
		seen[m.ID] = true
		if m.PriceFactor > 0 {
			cachedPriceFactors[m.ID] = m.PriceFactor
		}
		cachedFree[m.ID] = m.IsFree
		unifiedModels = append(unifiedModels, provider.ModelRef{
			ID:   m.ID,
			Name: name,
		})
	}
	// 如果缓存为空，但 ProviderInfo 中有预置静态模型，以此兜底
	if len(unifiedModels) == 0 {
		if pInfo, ok := provider.GetProvider(conn.Provider); ok && len(pInfo.Models) > 0 {
			for _, sm := range pInfo.Models {
				if !seen[sm.ID] {
					seen[sm.ID] = true
					unifiedModels = append(unifiedModels, sm)
				}
			}
		}
	}

	// 稳定排序：按模型 ID 进行确定性字母排序，避免 Go Map 乱序造成每次点击刷新顺序跳变
	sort.Slice(unifiedModels, func(i, j int) bool {
		return unifiedModels[i].ID < unifiedModels[j].ID
	})

	// 获取全局禁用模型映射
	disabled := s.loadDisabledModels()
	isModelDisabled := func(modelID string) bool {
		return disabled.has(conn.Provider+"/"+modelID, modelID)
	}
	cacheIndex := s.loadModelCacheIndex()
	overrides, _ := s.DB.KVList(model.KVScopeModelMetaOverrides)

	// Trailing-30-day usage per model id, summed from the daily blobs (the same
	// source the usage dashboard reads). Keys are "model|provider"; only this
	// provider's rows are kept. A failed read degrades to zero counts — sorting
	// is a convenience, never a reason to fail the model list.
	usage30d := make(map[string]db.DayCounter)
	cutoff := time.Now().UTC().Truncate(24 * time.Hour).AddDate(0, 0, -29).Format("2006-01-02")
	if days, derr := s.DB.GetUsageDailyRange(cutoff); derr == nil {
		for _, day := range days {
			for key, c := range day.ByModel {
				modelID, prov, ok := strings.Cut(key, "|")
				if !ok || prov != conn.Provider {
					continue
				}
				acc := usage30d[modelID]
				acc.Requests += c.Requests
				acc.PromptTokens += c.PromptTokens
				acc.CompletionTokens += c.CompletionTokens
				usage30d[modelID] = acc
			}
		}
	}

	buildModelItem := func(id, name string) ProviderModelItem {
		fullID := conn.Provider + "/" + id
		item := ProviderModelItem{
			ID:          id,
			Name:        name,
			PriceFactor: cachedPriceFactors[id],
			Enabled:     !isModelDisabled(id),
			IsFree:      cachedFree[id] || strings.HasSuffix(strings.ToLower(id), "-free") || strings.ToLower(id) == "big-pickle",
		}
		if u, ok := usage30d[id]; ok {
			item.Usage30dRequests = u.Requests
			item.Usage30dTokens = u.PromptTokens + u.CompletionTokens
		}
		// 发布日期只有 models.dev 一个来源，且不受用户覆盖影响，所以在此一次性
		// 按 id + 显示名匹配，与 /v1/models 的 MergeMetadata 同一口径。
		if cat := model.LookupCatalog(id, name); cat != nil {
			item.Created = cat.Created
		}

		// 优先使用用户自定义设置的元数据覆盖
		if overrides != nil && overrides[fullID] != "" {
			var ov ModelMetaOverride
			if err := json.Unmarshal([]byte(overrides[fullID]), &ov); err == nil {
				if ov.DisplayName != "" {
					item.Name = ov.DisplayName
				}
				if ov.ContextLength > 0 {
					item.ContextLength = ov.ContextLength
				} else if cachedMeta, ok := cacheIndex[fullID]; ok && cachedMeta != nil && cachedMeta.ContextLength > 0 {
					item.ContextLength = cachedMeta.ContextLength
				}
				if ov.MaxOutput > 0 {
					item.MaxOutput = ov.MaxOutput
				} else if cachedMeta, ok := cacheIndex[fullID]; ok && cachedMeta != nil && cachedMeta.MaxOutput > 0 {
					item.MaxOutput = cachedMeta.MaxOutput
				}
				item.CanEdit = true
				item.HasOverride = true
				return item
			}
		}

		// 其次使用动态同步或内置模型元数据
		if cachedMeta, ok := cacheIndex[fullID]; ok && cachedMeta != nil {
			item.ContextLength = cachedMeta.ContextLength
			item.MaxOutput = cachedMeta.MaxOutput
			// 规则：只有明确上游动态同步下发了确切元数据（FromUpstream，或 CodeBuddy / Antigravity 上游同步），才锁定编辑；
			// 底层 Catalog 兜底匹配（无论来自缓存同步还是即时兜底），只要上游未明确下发，始终允许用户自由编辑！
			isExplicitUpstream := (cachedMeta.FromUpstream || conn.Provider == "antigravity" || strings.HasPrefix(conn.Provider, "codebuddy")) && conn.Provider != "qoder"
			if isExplicitUpstream && cachedMeta.ContextLength > 0 {
				item.CanEdit = false
			} else {
				item.CanEdit = true
			}
		} else {
			// 未包含确切动态元数据的内置或自定义模型，允许用户自由编辑
			item.CanEdit = true
		}
		// 缓存在写入层已用 models.dev 补齐，详情页优先直读缓存；仅当模型从未进入缓存
		// （自定义项 / 尚未刷新的静态注册表项）时，才用 models.dev 兜底，与 /v1/models
		// 的 MergeMetadata 同一口径，保证两处显示数字一致。仍缺则留空并标记可编辑。
		if item.ContextLength == 0 {
			if cat := model.LookupCatalog(id, name); cat != nil && cat.ContextLength > 0 {
				item.ContextLength = cat.ContextLength
				if item.MaxOutput == 0 {
					item.MaxOutput = cat.MaxOutput
				}
			}
			item.CanEdit = true
		}
		return item
	}

	registryItems := []ProviderModelItem{}
	for _, m := range unifiedModels {
		registryItems = append(registryItems, buildModelItem(m.ID, m.Name))
	}

	// 稳定排序：启用的模型优先排在前面，已禁用的模型沉底，同组内按 ID 字母序稳定排列
	sort.Slice(registryItems, func(i, j int) bool {
		if registryItems[i].Enabled != registryItems[j].Enabled {
			return registryItems[i].Enabled
		}
		return registryItems[i].ID < registryItems[j].ID
	})

	customModels := s.loadCustomModels(conn.ID)
	customItems := []ProviderModelItem{}
	for _, cm := range customModels {
		customItems = append(customItems, buildModelItem(cm.ID, cm.Name))
	}

	sort.Slice(customItems, func(i, j int) bool {
		if customItems[i].Enabled != customItems[j].Enabled {
			return customItems[i].Enabled
		}
		return customItems[i].ID < customItems[j].ID
	})
	regInfo, _ := provider.GetProvider(conn.Provider)
	writeJSON(w, http.StatusOK, map[string]any{
		"provider":       conn.Provider,
		"authType":       conn.AuthType,
		"authModes":      regInfo.AuthModes,
		"defaultHeaders": regInfo.Headers,
		"hasApiKey":      conn.Data.APIKey != "" || conn.Data.AccessToken != "" || conn.Data.RefreshToken != "",
		"isFreeMode":     false,
		"registryModels": registryItems,
		"customModels":   customItems,
	})
}

// handleAddProviderModel adds a custom model to a connection.
func (s *Server) handleAddProviderModel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	conn, err := s.DB.GetConnection(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "connection not found"})
		return
	}

	var req customModel
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model id is required"})
		return
	}
	if req.Name == "" {
		req.Name = req.ID
	}

	models := s.loadCustomModels(conn.ID)
	for _, m := range models {
		if m.ID == req.ID {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "model already exists"})
			return
		}
	}
	models = append(models, req)
	if err := s.saveCustomModels(conn.ID, models); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save model"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"customModels": models})
}

// handleDeleteProviderModel removes a custom model from a connection.
func (s *Server) handleDeleteProviderModel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	conn, err := s.DB.GetConnection(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "connection not found"})
		return
	}

	var req struct {
		ModelID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
		return
	}
	if req.ModelID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model id is required"})
		return
	}

	models := s.loadCustomModels(conn.ID)
	filtered := models[:0]
	for _, m := range models {
		if m.ID != req.ModelID {
			filtered = append(filtered, m)
		}
	}
	if len(filtered) == len(models) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "model not found"})
		return
	}
	if err := s.saveCustomModels(conn.ID, filtered); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete model"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"customModels": filtered})
}

// handleSaveProviderModelMeta updates user-customized metadata for a model.
// POST /api/providers/{id}/models/meta
func (s *Server) handleSaveProviderModelMeta(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	conn, err := s.DB.GetConnection(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "connection not found"})
		return
	}

	var req struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		ContextLength int    `json:"contextLength"`
		MaxOutput     int    `json:"maxOutputTokens"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model id is required"})
		return
	}

	modelID := strings.TrimPrefix(req.ID, conn.Provider+"/")
	fullID := conn.Provider + "/" + modelID
	ov := ModelMetaOverride{
		DisplayName:   req.Name,
		ContextLength: req.ContextLength,
		MaxOutput:     req.MaxOutput,
	}
	data, _ := json.Marshal(ov)
	if err := s.DB.KVSet(model.KVScopeModelMetaOverrides, fullID, string(data)); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save model metadata"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleResetProviderModelMeta clears user-customized metadata for a model.
// DELETE /api/providers/{id}/models/meta
func (s *Server) handleResetProviderModelMeta(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	conn, err := s.DB.GetConnection(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "connection not found"})
		return
	}

	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "model id is required"})
		return
	}

	modelID := strings.TrimPrefix(req.ID, conn.Provider+"/")
	fullID := conn.Provider + "/" + modelID
	s.DB.KVDelete(model.KVScopeModelMetaOverrides, fullID)

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
