import { type Component, For, Show, Switch, Match, createSignal, createEffect, on, onMount } from 'solid-js'
import DataPanel from '@/components/settings/DataPanel'
import { useGatewayStore } from '@/stores/gateway'
import AppearancePanel from '@/components/settings/AppearancePanel'
import { useSystemOps } from '@/stores/systemOps'
import SystemOpsPanel from '@/components/settings/SystemOps'
import {
  Card, Badge, Button, Input, Select, Switch as UISwitch, TagInput, FormField, PageHeader, Segmented, StatusDot, TabTransition, Skeleton, AsyncState, modal,
  IconLock, IconKey, IconLayers, IconZap, IconSparkles, IconInfo, IconGift,
  IconRotateCcw,
  useToast,
} from 'cyrene-ui'
import { formatUptime, formatVersion, formatBytes, uptimeUnitsFor } from '@/lib/format'
import { api, apiPost } from '@/lib/api'
import { useI18n } from '@/i18n'

interface CacheStats {
  hits: number
  misses: number
  hitRate: number
  entries: number
  maxEntries: number
  bytesUsed: number
  tokensSaved: number
}

const VALID_RTK_LEVELS = new Set(['lossless', 'balanced', 'aggressive'])

const OAUTH_CLI_SUGGESTIONS = [
  'qoder-cn', 'qoder',
  'codebuddy-cn', 'codebuddy',
  'antigravity', 'grok-cli',
  'claude', 'kimi', 'cursor', 'github',
]

const Settings: Component = () => {
  const { t } = useI18n()
  const rtkOptions = () => [
    { value: 'lossless', label: t('settings.tokenSaver.rtkLevels.lossless') },
    { value: 'balanced', label: t('settings.tokenSaver.rtkLevels.balanced') },
    { value: 'aggressive', label: t('settings.tokenSaver.rtkLevels.aggressive') },
  ]

  const cavemanOptions = () => [
    { value: 'lite', label: t('settings.tokenSaver.cavemanLevels.lite') },
    { value: 'full', label: t('settings.tokenSaver.cavemanLevels.full') },
    { value: 'ultra', label: t('settings.tokenSaver.cavemanLevels.ultra') },
    { value: 'wenyan-lite', label: t('settings.tokenSaver.cavemanLevels.wenyanLite') },
    { value: 'wenyan', label: t('settings.tokenSaver.cavemanLevels.wenyan') },
    { value: 'wenyan-ultra', label: t('settings.tokenSaver.cavemanLevels.wenyanUltra') },
  ]

  const ponytailOptions = () => [
    { value: 'lite', label: t('settings.tokenSaver.ponytailLevels.lite') },
    { value: 'full', label: t('settings.tokenSaver.ponytailLevels.full') },
    { value: 'ultra', label: t('settings.tokenSaver.ponytailLevels.ultra') },
  ]
  const uptimeUnits = () => uptimeUnitsFor(t)
  const store = useGatewayStore()
  const { restarting } = useSystemOps()
  const toast = useToast()
  const [saving, setSaving] = createSignal(false)
  const [pw, setPw] = createSignal('')
  const [hasPw, setHasPw] = createSignal(!!store.settings().hasPassword)
  const initialized = () => store.loaded.settings

  createEffect(on([store.settings, () => store.loaded.settings], ([settings, ready]) => {
    if (ready) {
      setHasPw(!!settings.hasPassword)
    }
  }))

  // 响应缓存状态
  const [cacheStats, setCacheStats] = createSignal<CacheStats | null>(null)
  const [clearingCache, setClearingCache] = createSignal(false)
  const [refreshingStats, setRefreshingStats] = createSignal(false)

  // 设置分类 Tab
  type ActiveTabType = 'gateway' | 'appearance' | 'data' | 'ops'
  const [activeTab, setActiveTab] = createSignal<ActiveTabType>('gateway')
  function handleTabChange(tab: ActiveTabType) {
    setActiveTab(tab)
    if (typeof window !== 'undefined') {
      window.scrollTo({ top: 0, behavior: 'smooth' })
    }
  }

  const routingStrategy = () => store.settings().accountRoutingStrategy === 'balanced' ? 'balanced' : 'affinity'
  const autoCheckinInterval = () => {
    const raw = Number(store.settings().autoCheckinIntervalHours)
    return raw === 6 || raw === 12 || raw === 24 ? String(raw) : '24'
  }
  const autoCheckinStartTime = () => {
    const raw = store.settings().autoCheckinStartTime
    return typeof raw === 'string' && /^\d{2}:\d{2}$/.test(raw) ? raw : '10:10'
  }
  const autoCheckinJitter = () => {
    const raw = store.settings().autoCheckinJitterMinutes
    return typeof raw === 'number' && Number.isFinite(raw) ? raw : 60
  }
  const autoCheckinStagger = () => {
    const raw = store.settings().autoCheckinStaggerSeconds
    return typeof raw === 'number' && Number.isFinite(raw) ? raw : 30
  }
  const autoCheckinIntervalOptions = () => [
    { value: '24', label: t('settings.autoCheckin.intervalDaily') },
    { value: '12', label: t('settings.autoCheckin.interval12h') },
    { value: '6', label: t('settings.autoCheckin.interval6h') },
  ]

  // Auto-save setting change directly via PATCH /api/settings
  const debounceTimers: Record<string, ReturnType<typeof setTimeout>> = {}

  async function updateSetting(patch: Record<string, unknown>) {
    setSaving(true)
    try {
      await store.saveSettings(patch, { silent: true })
    } catch {
      // toast surfaced by api.ts
    } finally {
      setSaving(false)
    }
  }

  function updateSettingDebounced(k: string, v: unknown, delay = 400) {
    clearTimeout(debounceTimers[k])
    debounceTimers[k] = setTimeout(() => {
      delete debounceTimers[k]
      void updateSetting({ [k]: v })
    }, delay)
  }

  const excludedProviders = () => {
    const list = store.settings().tokenSaverExclude
    return Array.isArray(list) ? (list as string[]) : []
  }
  const quickSuggestions = () => {
    const configuredOAuth = store.providers()
      .filter(p => p.authType === 'oauth')
      .map(p => p.provider)
    const merged = Array.from(new Set([...configuredOAuth, ...OAUTH_CLI_SUGGESTIONS]))
    const excludedLower = new Set(excludedProviders().map(p => p.toLowerCase()))
    return merged.filter(p => !excludedLower.has(p.toLowerCase()))
  }

  async function fetchCacheStats() {
    try {
      const res = await api<CacheStats>('/api/cache/stats')
      setCacheStats(res)
    } catch {
      // ignore
    }
  }

  async function handleRefreshStats() {
    setRefreshingStats(true)
    try {
      await fetchCacheStats()
      toast.success(t('toast.cacheStatsRefreshed'))
    } finally {
      setRefreshingStats(false)
    }
  }

  async function handleClearCache() {
    const ok = await modal.confirm({
      title: t('settings.cache.clearConfirmTitle'),
      message: t('settings.cache.clearConfirmMessage'),
      variant: 'danger',
    })
    if (!ok) return
    setClearingCache(true)
    try {
      await apiPost('/api/cache/clear')
      toast.success(t('toast.cacheCleared'))
      await fetchCacheStats()
    } catch {
      // Error surfaced by api.ts
    } finally {
      setClearingCache(false)
    }
  }

  onMount(() => {
    void store.loadSettings()
    void store.loadProvidersOnly()
    void fetchCacheStats()
  })

  async function changePassword() {
    if (pw().length < 8) {
      toast.warning(t('toast.passwordMinLength'))
      return
    }
    try {
      await store.setPassword(pw())
      setPw('')
      setHasPw(true)
      toast.success(t('toast.passwordUpdateSuccess'))
    } catch {
      // Error surfaced by api.ts
    }
  }

  return (
    <div class="max-w-3xl mx-auto space-y-6 stagger">
      <PageHeader
        title={t('settings.title')}
        subtitle={t('settings.subtitle')}
        actions={
          <Show when={activeTab() === 'gateway'}>
            <div class="flex items-center gap-1.5 text-xs text-faint">
              <StatusDot status={saving() ? 'idle' : 'active'} tone={saving() ? 'amber' : 'green'} size="xs" />
              <span>{saving() ? t('common.saving') : t('common.saved')}</span>
            </div>
          </Show>
        }
      />

      {/* 紧凑型吸顶分类切换器 */}
      <div class="sticky top-17 z-20 glass-panel py-2.5 rounded-2xl px-3 flex flex-col sm:flex-row sm:items-center justify-between gap-2.5 transition-all">
        <Segmented
          class="shrink-0"
          options={[
            { value: 'gateway', label: t('settings.tabs.gateway') },
            { value: 'appearance', label: t('settings.tabs.appearance') },
            { value: 'data', label: t('settings.tabs.data') },
            { value: 'ops', label: t('settings.tabs.ops') },
          ]}
          value={activeTab()}
          onChange={handleTabChange}
        />
        <div class="text-xs text-faint flex items-center gap-1.5 px-0.5 min-w-0 overflow-hidden">
          <Show when={activeTab() === 'gateway'}>
            <span class="w-1.5 h-1.5 rounded-full bg-accent animate-pulse shrink-0" />
            <span class="truncate">{t('settings.hosts.gateway')}</span>
          </Show>
          <Show when={activeTab() === 'appearance'}>
            <span class="w-1.5 h-1.5 rounded-full bg-warning shrink-0" />
            <span class="truncate">{t('settings.hosts.appearance')}</span>
          </Show>
          <Show when={activeTab() === 'data'}>
            <span class="w-1.5 h-1.5 rounded-full bg-success shrink-0" />
            <span class="truncate">{t('settings.hosts.data')}</span>
          </Show>
          <Show when={activeTab() === 'ops'}>
            <span class="w-1.5 h-1.5 rounded-full bg-info shrink-0" />
            <span class="truncate">{t('settings.hosts.ops')}</span>
          </Show>
        </div>
      </div>

      <TabTransition
        value={activeTab()}
        order={['gateway', 'appearance', 'data', 'ops']}
      >
        {tab => (
          <Switch>
            <Match when={tab === 'gateway'}>
              <AsyncState ready={initialized()} error={store.loadErrors.settings} onRetry={() => store.loadSettings()} fallback={
                <div class="space-y-3.5">
                  <For each={[0, 1, 2]}>{() => <Card class="p-5 space-y-4"><Skeleton class="h-5 w-32" /><Skeleton class="h-32 w-full" /></Card>}</For>
                </div>
              }>
              <div class="space-y-3.5">

        {/* 访问控制卡片 */}
        <Card class="p-5 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-3 border-b border-subtle/50 pb-3">
            <div class="flex flex-wrap items-center gap-2 min-w-0">
              <IconLock size={16} class="text-accent shrink-0" />
              <h3 class="text-sm font-semibold">{t('settings.access.cardTitle')}</h3>
            </div>
            <Badge tone={store.settings().requireLogin || store.settings().requireApiKey ? 'blue' : 'gray'}>
              {store.settings().requireLogin || store.settings().requireApiKey ? t('settings.access.protected') : t('settings.access.open')}
            </Badge>
          </div>
          <div class="p-4 rounded-xl bg-surface-inset space-y-4">
            <div class="flex items-start justify-between gap-4">
              <FormField
                label={t('settings.access.requireLogin')}
                hint={
                  store.isWan()
                    ? t('settings.access.requireLoginWanLocked')
                    : hasPw()
                      ? t('settings.access.requireLoginHint')
                      : t('settings.access.requireLoginNoPw')
                }
              >
                <span />
              </FormField>
              <UISwitch
                ariaLabel={t('settings.access.requireLogin')}
                checked={store.isWan() || !!store.settings().requireLogin}
                disabled={store.isWan() || !hasPw()}
                onChange={v => {
                  if (store.isWan()) return
                  if (v && !hasPw()) {
                    toast.warning(t('toast.setAdminPasswordFirst'))
                    return
                  }
                  void updateSetting({ requireLogin: v })
                }}
              />
            </div>

            <div class="flex items-start justify-between gap-4 pt-3 border-t border-subtle/50">
              <FormField label={t('settings.access.requireApiKey')} hint={t('settings.access.requireApiKeyHint')}>
                <span />
              </FormField>
              <UISwitch
                ariaLabel={t('settings.access.requireApiKey')}
                checked={!!store.settings().requireApiKey}
                onChange={v => updateSetting({ requireApiKey: v })}
              />
            </div>

            <div class="pt-3 border-t border-subtle/50">
              <FormField label={t('settings.access.rpmLimit')} hint={t('settings.access.rpmLimitHint')}>
                <Input
                  type="number"
                  class="w-full! sm:w-36! mt-1"
                  value={String(store.settings().apiKeyRpm ?? 0)}
                  onInput={v => updateSettingDebounced('apiKeyRpm', Number(v) || 0)}
                />
              </FormField>
            </div>
          </div>
        </Card>

        {/* 管理密码卡片 */}
        <Card class="p-5 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-3 border-b border-subtle/50 pb-3">
            <div class="flex flex-wrap items-center gap-2 min-w-0">
              <IconKey size={16} class="text-accent shrink-0" />
              <h3 class="text-sm font-semibold">{t('settings.access.managePassword')}</h3>
            </div>
            <Badge tone={hasPw() ? 'green' : 'amber'}>
              {hasPw() ? t('settings.access.pwConfigured') : t('settings.access.pwUnset')}
            </Badge>
          </div>
          <div class="p-4 rounded-xl bg-surface-inset min-w-0">
            <FormField label={t('settings.access.changePassword')} hint={t('settings.access.pwHelpText')}>
              <div class="grid grid-cols-1 sm:grid-cols-[minmax(0,1fr)_auto] items-center gap-2.5 pt-1">
                <Input
                  type="password"
                  autoComplete="new-password"
                  value={pw()}
                  onInput={setPw}
                  placeholder={t('settings.pwPlaceholder')}
                  class="min-w-0"
                />
                <Button
                  variant="secondary"
                  disabled={pw().length < 8}
                  onClick={changePassword}
                  class="shrink-0"
                >
                  {t('settings.updatePassword')}
                </Button>
              </div>
            </FormField>
          </div>
        </Card>

        {/* 多账号调度策略卡片 */}
        <Card class="p-5 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-3 border-b border-subtle/50 pb-3">
            <div class="flex flex-wrap items-center gap-2 min-w-0">
              <IconLayers size={16} class="text-accent shrink-0" />
              <h3 class="text-sm font-semibold">{t('settings.routing.title')}</h3>
            </div>
            <Badge tone={routingStrategy() === 'balanced' ? 'blue' : 'green'}>
              {routingStrategy() === 'balanced' ? t('settings.routing.badgeBalanced') : t('settings.routing.badgeAffinity')}
            </Badge>
          </div>
          <div class="p-4 rounded-xl bg-surface-inset space-y-3">
            <FormField label={t('settings.routing.strategyLabel')} hint={t('settings.routing.strategyHint')}>
              <div class="pt-1">
                <Segmented
                  value={routingStrategy()}
                  onChange={v => void updateSetting({ accountRoutingStrategy: v })}
                  options={[
                    { value: 'affinity', label: t('settings.routing.affinityLabel') },
                    { value: 'balanced', label: t('settings.routing.balancedLabel') },
                  ]}
                  size="sm"
                />
              </div>
            </FormField>
            <p class="text-xs leading-relaxed text-muted">
              {routingStrategy() === 'balanced' ? t('settings.routing.balancedDesc') : t('settings.routing.affinityDesc')}
            </p>
          </div>
        </Card>

        {/* 每日活动自动签到策略卡片 */}
        <Card class="p-5 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-3 border-b border-subtle/50 pb-3">
            <div class="flex flex-wrap items-center gap-2 min-w-0">
              <IconGift size={16} class="text-accent shrink-0" />
              <h3 class="text-sm font-semibold">{t('settings.autoCheckin.title')}</h3>
            </div>
            <Badge tone="blue">{t('settings.autoCheckin.badge')}</Badge>
          </div>
          <div class="grid grid-cols-1 sm:grid-cols-2 gap-4 bg-surface-inset p-4 rounded-xl">
            <FormField label={t('settings.autoCheckin.intervalLabel')} hint={t('settings.autoCheckin.intervalHint')}>
              <Select
                value={autoCheckinInterval()}
                options={autoCheckinIntervalOptions()}
                onChange={v => void updateSetting({ autoCheckinIntervalHours: Number(v) || 24 })}
              />
            </FormField>
            <FormField label={t('settings.autoCheckin.startTimeLabel')} hint={t('settings.autoCheckin.startTimeHint')}>
              <Input
                type="time"
                value={autoCheckinStartTime()}
                onInput={v => {
                  if (/^\d{2}:\d{2}$/.test(v)) {
                    updateSettingDebounced('autoCheckinStartTime', v)
                  }
                }}
              />
            </FormField>
            <FormField label={t('settings.autoCheckin.jitterLabel')} hint={t('settings.autoCheckin.jitterHint')}>
              <Input
                type="number"
                min={0}
                max={360}
                value={String(autoCheckinJitter())}
                onInput={v => {
                  const n = Number(v)
                  if (Number.isFinite(n)) {
                    updateSettingDebounced('autoCheckinJitterMinutes', Math.min(360, Math.max(0, Math.trunc(n))))
                  }
                }}
              />
            </FormField>
            <FormField label={t('settings.autoCheckin.staggerLabel')} hint={t('settings.autoCheckin.staggerHint')}>
              <Input
                type="number"
                min={0}
                max={600}
                value={String(autoCheckinStagger())}
                onInput={v => {
                  const n = Number(v)
                  if (Number.isFinite(n)) {
                    updateSettingDebounced('autoCheckinStaggerSeconds', Math.min(600, Math.max(0, Math.trunc(n))))
                  }
                }}
              />
            </FormField>
          </div>
          <p class="text-xs leading-relaxed text-muted">
            {t('settings.autoCheckin.accountOptInNote')}
          </p>
        </Card>

        {/* 响应精确缓存卡片 */}
        <Card class="p-5 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-3 border-b border-subtle/50 pb-3">
            <div class="flex flex-wrap items-center gap-2 min-w-0">
              <IconZap size={16} class="text-accent shrink-0" />
              <h3 class="text-sm font-semibold">{t('settings.cache.title')}</h3>
              <Badge tone="blue">{t('settings.cache.badge')}</Badge>
            </div>
            <div class="flex items-center gap-1.5">
              <Button
                size="sm"
                variant="ghost"
                loading={refreshingStats()}
                onClick={handleRefreshStats}
                title={t('settings.refreshStatsTitle')}
              >
                {t('common.refresh')}
              </Button>
              <Button
                size="sm"
                variant="ghost"
                class="text-danger hover:text-danger hover:bg-danger/10"
                loading={clearingCache()}
                onClick={handleClearCache}
                title={t('settings.clearCacheTitle')}
              >
                {t('settings.cache.clearCache')}
              </Button>
            </div>
          </div>

          {/* 缓存指标数据小横条：移动端 2 列，平板及以上 4 列 */}
          <div class="grid grid-cols-2 sm:grid-cols-4 gap-4 bg-surface-inset p-4 rounded-xl text-xs wrap-anywhere">
            <div class="space-y-0.5">
              <span class="text-faint block text-xs">{t('settings.cache.hitRate')}</span>
              <span class="font-semibold text-foreground text-sm">
                {((cacheStats()?.hitRate ?? 0) * 100).toFixed(1)}%
              </span>
              <span class="text-xs leading-relaxed text-muted block mt-0.5">
                {t('settings.cache.hitsAndMisses', { hits: cacheStats()?.hits ?? 0, misses: cacheStats()?.misses ?? 0 })}
              </span>
            </div>
            <div class="space-y-0.5">
              <span class="text-faint block text-xs">{t('settings.cache.tokensSaved')}</span>
              <span class="font-semibold text-accent text-sm">
                {(cacheStats()?.tokensSaved ?? 0).toLocaleString()}
              </span>
              <span class="text-xs leading-relaxed text-muted block mt-0.5">{t('settings.cache.directSavings')}</span>
            </div>
            <div class="space-y-0.5">
              <span class="text-faint block text-xs">{t('settings.cache.entries')}</span>
              <span class="font-semibold text-foreground text-sm">
                {cacheStats()?.entries ?? 0} / {cacheStats()?.maxEntries ?? 1000}
              </span>
              <span class="text-xs leading-relaxed text-muted block mt-0.5">{t('settings.cache.lruPool')}</span>
            </div>
            <div class="space-y-0.5">
              <span class="text-faint block text-xs">{t('settings.cache.memory')}</span>
              <span class="font-semibold text-foreground text-sm">
                {formatBytes(cacheStats()?.bytesUsed ?? 0)}
              </span>
              <span class="text-xs leading-relaxed text-muted block mt-0.5">{t('settings.cache.entrySizeLimit')}</span>
            </div>
          </div>
          {/* 控制项 */}
          <div class="space-y-3.5">
            <div class="flex items-start justify-between gap-4">
              <FormField label={t('settings.cache.enabled')} hint={t('settings.cache.enabledHint')}>
                <span />
              </FormField>
              <UISwitch
                ariaLabel={t('settings.cache.enabled')}
                checked={!!store.settings().responseCacheEnabled}
                onChange={v => {
                  if (v && !store.settings().responseCacheTTL) {
                    void updateSetting({ responseCacheEnabled: true, responseCacheTTL: 3600 })
                  } else {
                    void updateSetting({ responseCacheEnabled: v })
                  }
                }}
              />
            </div>

            <Show when={!!store.settings().responseCacheEnabled}>
              <div class="space-y-3 pt-3 border-t border-subtle/50">
                <FormField label={t('settings.cache.ttl')} hint={t('settings.cache.ttlHint')}>
                  <Input
                    type="number"
                    class="w-full! sm:w-36! mt-1"
                    value={String(store.settings().responseCacheTTL ?? 3600)}
                    onInput={v => updateSettingDebounced('responseCacheTTL', Math.max(1, Number(v) || 3600))}
                  />
                </FormField>
                <div class="flex items-start justify-between gap-4 pt-3 border-t border-subtle/50">
                  <FormField label={t('settings.cache.enableAllRequests')} hint={t('settings.cache.enableAllRequestsHint')}>
                    <span />
                  </FormField>
                  <UISwitch
                    ariaLabel={t('settings.cache.enableAllRequests')}
                    checked={!!store.settings().responseCacheAll}
                    onChange={v => updateSetting({ responseCacheAll: v })}
                  />
                </div>
              </div>
            </Show>
          </div>
        </Card>

        {/* 令牌节省引擎卡片 */}
        <Card class="p-5 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-3 border-b border-subtle/50 pb-3">
            <div class="flex flex-wrap items-center gap-2 min-w-0">
              <IconSparkles size={16} class="text-accent shrink-0" />
              <h3 class="text-sm font-semibold">{t('settings.tokenSaver.title')}</h3>
              <Badge tone="gray">RTK · Caveman · Ponytail · AutoCache</Badge>
            </div>
          </div>

          {/* 压缩策略模块 */}
          <div class="p-4 rounded-xl bg-surface-inset space-y-4">
            {/* RTK 压缩 */}
            <div class="space-y-3">
              <div class="flex items-start justify-between gap-4">
                <FormField label={t('settings.tokenSaver.rtkTitle')} hint={t('settings.tokenSaver.rtkHint')}>
                  <span />
                </FormField>
                <UISwitch
                  ariaLabel={t('settings.tokenSaver.rtkTitle')}
                  checked={!!store.settings().rtkEnabled}
                  onChange={v => {
                    if (v && !store.settings().rtkLevel) {
                      void updateSetting({ rtkEnabled: true, rtkLevel: 'aggressive' })
                    } else {
                      void updateSetting({ rtkEnabled: v })
                    }
                  }}
                />
              </div>
              <Show when={!!store.settings().rtkEnabled}>
                <div class="pl-3 sm:pl-4 border-l-2 border-accent/40">
                  <FormField label={t('settings.tokenSaver.compressionLevel')} hint={t('settings.rtkLevelHint')}>
                    <Select
                      value={VALID_RTK_LEVELS.has(String(store.settings().rtkLevel || 'aggressive')) ? String(store.settings().rtkLevel || 'aggressive') : 'aggressive'}
                      options={rtkOptions()}
                      onChange={v => updateSetting({ rtkLevel: v })}
                      class="w-full mt-1"
                    />
                  </FormField>
                </div>
              </Show>
            </div>

            {/* Caveman 极简表达 */}
            <div class="space-y-3 pt-3 border-t border-subtle/50">
              <div class="flex items-start justify-between gap-4">
                <FormField label={t('settings.tokenSaver.cavemanTitle')} hint={t('settings.tokenSaver.cavemanHint')}>
                  <span />
                </FormField>
                <UISwitch
                  ariaLabel={t('settings.tokenSaver.cavemanTitle')}
                  checked={!!store.settings().cavemanEnabled}
                  onChange={v => {
                    if (v && !store.settings().cavemanLevel) {
                      void updateSetting({ cavemanEnabled: true, cavemanLevel: 'lite' })
                    } else {
                      void updateSetting({ cavemanEnabled: v })
                    }
                  }}
                />
              </div>
              <Show when={!!store.settings().cavemanEnabled}>
                <div class="pl-3 sm:pl-4 border-l-2 border-accent/40">
                  <FormField label={t('settings.tokenSaver.compressionLevel')} hint={t('settings.cavemanHint')}>
                    <Select
                      value={String(store.settings().cavemanLevel || 'lite')}
                      options={cavemanOptions()}
                      onChange={v => updateSetting({ cavemanLevel: v })}
                      class="w-full mt-1"
                    />
                  </FormField>
                </div>
              </Show>
            </div>

            {/* Ponytail 极简代码 */}
            <div class="space-y-3 pt-3 border-t border-subtle/50">
              <div class="flex items-start justify-between gap-4">
                <FormField label={t('settings.tokenSaver.ponytailTitle')} hint={t('settings.tokenSaver.ponytailHint')}>
                  <span />
                </FormField>
                <UISwitch
                  ariaLabel={t('settings.tokenSaver.ponytailTitle')}
                  checked={!!store.settings().ponytailEnabled}
                  onChange={v => {
                    if (v && !store.settings().ponytailLevel) {
                      void updateSetting({ ponytailEnabled: true, ponytailLevel: 'lite' })
                    } else {
                      void updateSetting({ ponytailEnabled: v })
                    }
                  }}
                />
              </div>
              <Show when={!!store.settings().ponytailEnabled}>
                <div class="pl-3 sm:pl-4 border-l-2 border-accent/40">
                  <FormField label={t('settings.tokenSaver.compressionLevel')} hint={t('settings.ponytailHint')}>
                    <Select
                      value={String(store.settings().ponytailLevel || 'lite')}
                      options={ponytailOptions()}
                      onChange={v => updateSetting({ ponytailLevel: v })}
                      class="w-full mt-1"
                    />
                  </FormField>
                </div>
              </Show>
            </div>

            {/* 循环守卫 */}
            <div class="flex items-start justify-between gap-4 pt-3 border-t border-subtle/50">
              <FormField label={t('settings.tokenSaver.loopGuardTitle')} hint={t('settings.tokenSaver.loopGuardHint')}>
                <span />
              </FormField>
              <UISwitch
                ariaLabel={t('settings.tokenSaver.loopGuardTitle')}
                checked={!!store.settings().loopGuardEnabled}
                onChange={v => updateSetting({ loopGuardEnabled: v })}
              />
            </div>

            {/* 自动提示词缓存打点 */}
            <div class="flex items-start justify-between gap-4 pt-3 border-t border-subtle/50">
              <FormField label={t('settings.tokenSaver.autoPromptCacheTitle')} hint={t('settings.tokenSaver.autoPromptCacheHint')}>
                <span />
              </FormField>
              <UISwitch
                ariaLabel={t('settings.tokenSaver.autoPromptCacheTitle')}
                checked={!!store.settings().autoPromptCache}
                onChange={v => updateSetting({ autoPromptCache: v })}
              />
            </div>
          </div>

          {/* 排除名单模块 */}
          <div class="pt-4 border-t border-subtle/50 space-y-3">
            <FormField
              label={t('settings.tokenSaver.exclusionsTitle')}
              hint={t('settings.tokenSaver.exclusionsHint')}
            >
              <TagInput
                values={excludedProviders()}
                onChange={vals => void updateSetting({ tokenSaverExclude: vals })}
                placeholder={t('settings.excludePlaceholder')}
                ariaLabel={t('settings.tokenSaver.exclusionsTitle')}
                suggestions={quickSuggestions().map(name => ({ value: name }))}
                class="mt-1"
              />
            </FormField>
          </div>
        </Card>
              </div>
              </AsyncState>
            </Match>
            <Match when={tab === 'appearance'}>
              <AppearancePanel />
            </Match>
            <Match when={tab === 'data'}>
              <DataPanel />
            </Match>
            <Match when={tab === 'ops'}>
              <SystemOpsPanel />
            </Match>
          </Switch>
        )}
      </TabTransition>

      {/* ── 底部状态信息 ── */}
      <Card class="p-4 text-xs text-faint">
        <div class="flex flex-col sm:flex-row sm:items-center justify-between gap-3">
          <div class="flex flex-wrap items-center gap-2.5 min-w-0">
            <div class="w-6 h-6 rounded-lg bg-accent/10 border border-accent/20 flex items-center justify-center shrink-0">
              <IconInfo size={14} class="text-accent" />
            </div>
            <span class="font-semibold text-foreground whitespace-nowrap">Cyrene Gateway</span>
            <span
              class="font-mono text-xs px-2 py-0.5 rounded-full bg-control text-muted border border-subtle whitespace-nowrap"
              title={`${t('settings.fullVersion')}: v${store.version() || 'dev'}`}
            >
              v{formatVersion(store.version())}
            </span>
          </div>
          <div class="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-faint sm:justify-end">
            <div class="flex items-center gap-1 whitespace-nowrap">
              <StatusDot status={store.health().db === 'ok' ? 'active' : 'paused'} tone={store.health().db === 'ok' ? 'green' : 'amber'} size="xs" />
              <span>{t('common.database')}:</span>
              <span class="font-medium text-foreground">{store.health().db === 'ok' ? `${t('common.ready')} (WAL)` : t('common.checking')}</span>
            </div>
            <span class="text-subtle select-none hidden sm:inline">•</span>
            <div class="flex items-center gap-1 whitespace-nowrap">
              <span>{t('common.activeConns')}:</span>
              <span class="font-medium font-mono text-foreground">{store.activeConnections()} / {store.providers().length}</span>
            </div>
            <span class="text-subtle select-none hidden sm:inline">•</span>
            <div class="flex items-center gap-1 whitespace-nowrap">
              <span>{t('common.uptime')}:</span>
              <span class="font-medium font-mono text-foreground">{formatUptime(Number(store.health().uptimeSeconds), uptimeUnits())}</span>
            </div>
          </div>
        </div>
      </Card>

      {/* ── 重启全屏探活与重连遮罩 ── */}
      <Show when={restarting()}>
        <div class="fixed inset-0 z-50 flex items-center justify-center bg-overlay/60 backdrop-blur-sm p-4 animate-fade-in">
          <Card class="max-w-md w-full p-6 text-center space-y-4 shadow-glass-hover border border-accent/30">
            <div class="w-12 h-12 rounded-full bg-accent/10 border border-accent/20 flex items-center justify-center mx-auto text-accent">
              <IconRotateCcw size={24} class="animate-spin" />
            </div>
            <div class="space-y-1.5">
              <h3 class="text-base font-semibold">{t('settings.ops.restartingModalTitle')}</h3>
              <p class="text-xs text-faint leading-relaxed">{t('settings.ops.restartingModalDesc')}</p>
            </div>
            <div class="flex items-center justify-center gap-2 text-xs font-mono text-accent pt-1">
              <span class="inline-block w-2 h-2 rounded-full bg-accent animate-ping" />
              <span>{t('settings.ops.reconnecting')}</span>
            </div>
          </Card>
        </div>
      </Show>
    </div>
  )
}

export default Settings
