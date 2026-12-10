export interface Provider {
  id: string
  provider: string
  name?: string
  authType: string
  email?: string
  priority: number
  isActive: boolean
  data?: Record<string, unknown>
  createdAt?: string
  updatedAt?: string
}

export interface RegistryProvider {
  id: string
  name: string
  category: string
  authType: string
  apiType?: string
  authModes?: string[]
  priority?: number
  baseUrl?: string
  website?: string
  hasFree?: boolean
  deviceCodeUrl?: string
  loginUrl?: string
  authorizeUrl?: string
  headers?: Record<string, string>
  models?: string[]
  apiKeyUrl?: string
  brand?: string
  region?: string
  authHint?: string
  color?: string
  capabilities?: string[]
  campaignKind?: string
}

export interface RegistryCategory {
  category: string
  count: number
  providers: RegistryProvider[]
}

export interface Combo {
  id: string
  name: string
  kind: string
  models: string[]
  createdAt?: string
}

export interface ApiKey {
  id: string
  name?: string
  key: string
  isActive: boolean
  allowedModels?: string[]
  rpm?: number
  dailyTokenBudget?: number
  monthlyTokenBudget?: number
  systemPrompt?: string
  expiresAt?: string
  createdAt?: string
}

export interface ApiKeyInput {
  name: string
  allowedModels?: string[]
  rpm?: number
  dailyTokenBudget?: number
  monthlyTokenBudget?: number
  systemPrompt?: string
  expiresAt?: string
}

export interface ProxyPool {
  id: string
  name: string
  proxyUrl: string
  type: string
  isActive: boolean
  strictProxy?: boolean
}

export interface Endpoint {
  label: string
  url: string
  type: string
}

export interface ProviderModel {
  id?: string
  name: string
  enabled?: boolean
  isFree?: boolean
  priceFactor?: number
  contextLength?: number
  maxOutputTokens?: number
  /** Unix seconds; models.dev release date. Absent when the catalog has none. */
  created?: number
  capabilities?: string[]
  modalities?: string[]
  source?: string
  canEdit?: boolean
  hasOverride?: boolean
  /** Trailing-30-day request count, for "most used" sorting. */
  usage30dRequests?: number
  /** Trailing-30-day prompt+completion tokens. */
  usage30dTokens?: number
}

export interface UsageDimensionItem {
  requests: number
  promptTokens: number
  completionTokens: number
  cost?: number
  /** Prompt-side tokens served from the provider's cache. */
  cachedTokens?: number
  /** Non-ok outcomes, for deriving a success rate. */
  failed?: number
  /** Part of `cost` that is a list-price equivalent on a flat-fee channel. */
  subscriptionCost?: number
  /** Rows in this bucket no rate card covered; they contribute 0 to `cost`. */
  unpricedRequests?: number
}

export interface UsageStats {
  totalRequests?: number
  totalRequestsLifetime?: number
  totalPromptTokens?: number
  totalCompletionTokens?: number
  totalCost?: number
  /** Part of `totalCost` that is a subscription-channel list-price equivalent. */
  totalSubscriptionCost?: number
  /** Requests in the window no rate card covered. */
  totalUnpricedRequests?: number
  /** Prompt tokens served from cache, window-wide. */
  totalCachedTokens?: number
  /** Non-ok outcomes, window-wide. */
  totalFailed?: number
  period?: string
  /** Where the window totals came from: "history" (rows rescanned) or "daily"
   *  (pre-aggregated blobs). The basis split is authoritative only for the
   *  former; the panel uses this to explain a legacy blob's missing counts. */
  totalsSource?: 'history' | 'daily'
  byProvider?: Record<string, UsageDimensionItem>
  byModel?: Record<string, UsageDimensionItem>
  byKey?: Record<string, UsageDimensionItem>
  byEndpoint?: Record<string, UsageDimensionItem>
  byClient?: Record<string, UsageDimensionItem>
  /** Requests per observed version, nested under the client name. */
  clientVersions?: Record<string, Record<string, number>>
  /** Dispatching key id to the name recorded at request time. */
  keyNames?: Record<string, string>
  last10Minutes?: { minute: string; requests: number }[]
}

export interface RequestDetail {
  id?: string
  timestamp?: string
  provider?: string
  model?: string
  status?: string
  promptTokens?: number
  completionTokens?: number
  cost?: number
  /**
   * What `cost` means on this row:
   * - `metered`: money spent at the provider's per-token rate
   * - `subscription_equivalent`: what the same tokens would cost at list price on
   *   a flat-fee channel — a comparison figure, not spend
   * - `unknown`: no rate card covered this row; `cost` is 0 because nothing was
   *   measured, not because it was free
   */
  priceBasis?: 'metered' | 'subscription_equivalent' | 'unknown'
  /** Rate-card provenance, e.g. "models.dev:> 272000" for a long-context tier. */
  priceSource?: string
  /** Vendor whose rate card priced the row. */
  priceProvider?: string
  /**
   * How the rate card was found: `id` for a direct (provider, model) hit, or
   * `display_name` when the upstream id was opaque and the provider's catalog
   * label resolved it. The latter is the one that needs explaining, since the
   * vendor it names is not the channel's own.
   */
  priceVia?: 'id' | 'display_name'
  /** The catalog label a `display_name` lookup matched on. */
  priceDisplayName?: string
  latencyMs?: number
  connectionId?: string
  endpoint?: string
  client?: string
  /** Version parsed from the UA beside `client`. */
  clientVersion?: string
  /** Raw User-Agent, present only when `client` fell through to "other". */
  clientRaw?: string
  /** Prompt tokens served from the provider's cache. */
  cachedTokens?: number
  /** User-message count: how many exchanges the conversation had. */
  turns?: number
}

export interface Pagination {
  page: number
  pageSize: number
  totalItems: number
  totalPages: number
  hasNext: boolean
  hasPrev: boolean
}

export interface ProviderUsage {
  provider: string
  requests: number
  promptTokens: number
  completionTokens: number
  cost: number
  connections: number
  activeConnections: number
  quotaLimit?: number
  quotaUsed?: number
  overQuota?: boolean
}


export interface LiveUsageEvent {
  requestId?: string
  sequence?: number
  type?: 'accepted' | 'routing' | 'upstream_connected' | 'streaming' | 'completed' | 'failed' | 'cancelled' | 'fallback' | 'request'
  timestamp?: string
  provider?: string
  model?: string
  status?: string
  latencyMs?: number
  endpoint?: string
  client?: string
  promptTokens?: number
  completionTokens?: number
}
export type BadgeTone = 'green' | 'amber' | 'red' | 'gray' | 'blue' | 'purple' | 'cyan' | 'pink' | 'violet' | 'teal' | 'rose' | 'orange' | 'indigo'
