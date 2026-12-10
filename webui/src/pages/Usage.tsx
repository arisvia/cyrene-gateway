import { type Component, For, Show, Switch, Match, createSignal, createMemo, createResource, onMount, onCleanup } from 'solid-js'
import { useGatewayStore } from '@/stores/gateway'
import { useI18n } from '@/i18n'
import { Card, Badge, Button, IconButton, Select, StatCard, Table, type TableColumn, Pagination, Empty, Skeleton, AsyncState, StatusDot, PageHeader, Segmented, TabTransition, IconEye, Modal, toast } from 'cyrene-ui'
import { apiPost } from '@/lib/api'
import { ProviderAvatar } from '@/components/ui'
import { GatewayTopology } from '@/components/dashboard/Topology'
import { RequestDetailModal } from '@/components/dashboard/RequestDetailModal'
import { formatNumber as fmtNum, formatCost as fmtCost, timeAgo as fmtTime, timeUnitsFor, maskKey } from '@/lib/format'
import { fetchModelDisplayNameMap, resolveModelDisplayName, canonicalModelId } from '@/lib/models'
import { clientDisplayName } from '@/lib/clients'
import { useUrlState } from '@/lib/urlState'

// Cost tracking is live: recordUsage prices each request from the models.dev
// rate card. A window whose rows were all unpriced shows an em dash rather than
// $0.00 — the tokens were never measured, and a zero would claim they were free.
import type { RequestDetail, LiveUsageEvent, UsageDimensionItem } from '@/types/domain'

// One gateway request emits several events (accepted → routing → streaming →
// completed). Identity comes from requestId; the fallback keeps anonymous
// events from collapsing into a single row.
function eventKey(e: LiveUsageEvent): string {
  if (e.requestId) return e.requestId
  return `${e.provider || ''}:${e.model || ''}:${e.endpoint || ''}:${e.timestamp || ''}`
}

const Usage: Component = () => {
  const { t } = useI18n()
  const isPeriod = (v: string): v is '24h' | '7d' | '30d' => v === '24h' || v === '7d' || v === '30d'
  const periods = (): Array<{ value: '24h' | '7d' | '30d'; label: string }> => [
    { value: '24h', label: t('usage.periods.p24h') },
    { value: '7d', label: t('usage.periods.p7d') },
    { value: '30d', label: t('usage.periods.p30d') },
  ]
  const store = useGatewayStore()
  const [subTab, setSubTab] = useUrlState('tab', 'overview', (v): v is 'overview' | 'details' => v === 'overview' || v === 'details')
  const [selectedDetail, setSelectedDetail] = createSignal<RequestDetail | null>(null)
  const [period, setPeriod] = useUrlState('period', '7d', isPeriod)
  const [hoveredPoint, setHoveredPoint] = createSignal<{ label: string; tokens: number } | null>(null)
  const loading = () => store.usagePeriod() !== period()
  const [live, setLive] = createSignal(false)
  const [realtimeEvents, setRealtimeEvents] = createSignal<LiveUsageEvent[]>([])
  const [liveEvents, setLiveEvents] = createSignal<LiveUsageEvent[]>([])
  const [modelNameMap] = createResource(fetchModelDisplayNameMap)
  let es: EventSource | null = null
  let refreshTimer: number | null = null

  // A busy gateway emits many events per second. Coalesce them into one refresh
  // and skip work the user cannot see: hidden tab, the overview tab (which never
  // renders the details table), or paging through history (reloading page N>1
  // under the cursor would yank rows away mid-read).
  function shouldReloadDetails(): boolean {
    if (subTab() !== 'details') return false
    return (store.requestDetailsPagination().page || 1) <= 1
  }

  function scheduleRefresh() {
    if (refreshTimer !== null) return
    refreshTimer = window.setTimeout(() => {
      refreshTimer = null
      if (document.hidden) return
      if (shouldReloadDetails()) {
        store.loadRequestDetails(1, 10)
      }
      store.loadUsage(period())
    }, 1000)
  }
  const timeUnits = () => timeUnitsFor(t)

  function load() {
    setHoveredPoint(null)
    return store.loadUsage(period())
  }
  // Returning to a hidden tab would otherwise show stale numbers until the next
  // event lands, which can be minutes on an idle gateway.
  function onVisible() {
    if (document.hidden) return
    if (refreshTimer !== null) {
      clearTimeout(refreshTimer)
      refreshTimer = null
    }
    store.loadUsage(period())
    if (shouldReloadDetails()) {
      store.loadRequestDetails(1, 10)
    }
  }

  // Details refreshes are skipped while the overview tab is showing, so entering
  // the details tab must fetch a fresh page instead of rendering a stale one.
  function selectSubTab(next: 'overview' | 'details') {
    if (next === 'details' && subTab() !== 'details') {
      store.loadRequestDetails(1, 10)
    }
    setSubTab(next)
  }

  onMount(() => {
    load()
    // The key dimension resolves labels against the live key list, so it must be
    // present even when the user never visited the keys page in this session.
    if (store.apiKeys().length === 0) void store.loadKeys()
    document.addEventListener('visibilitychange', onVisible)
    store.loadRequestDetails(1, 10).then(() => {
      if (liveEvents().length === 0 && store.requestDetails().length > 0) {
        setLiveEvents(store.requestDetails().slice(0, 10).map(rd => ({
          timestamp: rd.timestamp,
          provider: rd.provider,
          model: rd.model,
          status: rd.status,
          promptTokens: rd.promptTokens,
          completionTokens: rd.completionTokens,
          latencyMs: rd.latencyMs,
          endpoint: rd.endpoint,
          client: rd.client,
        })))
      }
    })
    toggleLive()
  })

  onCleanup(() => {
    if (refreshTimer !== null) {
      clearTimeout(refreshTimer)
      refreshTimer = null
    }
    document.removeEventListener('visibilitychange', onVisible)
    es?.close()
    es = null
  })

  function toggleLive() {
    if (live()) {
      es?.close()
      es = null
      setLive(false)
      return
    }

    try {
      es = new EventSource('/api/usage/stream', { withCredentials: true })
      const handleData = (ev: MessageEvent) => {
        try {
          const d = JSON.parse(ev.data)
          if (d && (d.model || d.provider || d.endpoint)) {
            setRealtimeEvents(list => {
              const key = d.requestId || `${d.provider || ''}:${d.model || ''}`
              const withoutCurrent = list.filter(item => (item.requestId || `${item.provider || ''}:${item.model || ''}`) !== key)
              return [d, ...withoutCurrent].slice(0, 24)
            })
            // One request emits accepted → routing → streaming → completed. Keep a
            // single row per request and update it in place so the list does not
            // churn through 30 DOM rows for every stage of every request.
            setLiveEvents(list => {
              const key = eventKey(d)
              const withoutCurrent = list.filter(item => eventKey(item) !== key)
              return [d, ...withoutCurrent].slice(0, 30)
            })
            if (d.type === 'completed' || d.type === 'failed' || d.type === 'request') {
              scheduleRefresh()
            }
          }
        } catch { /* 忽略心跳与解析错误 */ }
      }

      es.onmessage = handleData
      for (const eventName of ['accepted', 'routing', 'upstream_connected', 'streaming', 'request', 'completed', 'failed', 'cancelled']) {
        es.addEventListener(eventName, handleData as EventListener)
      }
      es.addEventListener('connected', () => {
        setLive(true)
      })
      es.onopen = () => {
        setLive(true)
      }
      es.onerror = () => {
        // SSE 断开或重试
        if (es?.readyState === EventSource.CLOSED) {
          setLive(false)
          es?.close()
          es = null
        }
      }
      setLive(true)
    } catch (e: unknown) {
      console.error('[usage] failed to start live events stream:', e)
      setLive(false)
    }
  }

  const chart = () => store.usageChart()
  const maxTokens = createMemo(() => Math.max(1, ...chart().map(c => c.tokens || 0)))

  // 动态计算 X 轴刻度步长，防止 30 天 / 60 天大量标签挤压重叠
  const labelInterval = createMemo(() => {
    const len = chart().length
    if (len <= 8) return 1      // 24h / 7d：全量展示
    if (len <= 15) return 2     // 14d：每隔 1 天展示
    if (len <= 31) return 5     // 30d：每隔 5 天展示（首尾必显）
    return 10                   // 60d+：每隔 10 天展示
  })
  // Window-wide cache hit rate. Derived from the totals rather than summed over
  // the dimension maps: a rate is only correct per prompt-token base, and adding
  // per-dimension percentages together would not be.
  // Reset is destructive and irreversible, so it lives behind a modal that
  // states the record count being deleted rather than firing from a toolbar.
  const [resetOpen, setResetOpen] = createSignal(false)
  const [resetting, setResetting] = createSignal(false)

  async function doResetUsage() {
    setResetting(true)
    try {
      const res = await apiPost<{ deletedHistory: number; deletedDetails: number }>(
        '/api/system/maintenance',
        { action: 'reset_usage' },
      )
      toast.success(t('usage.resetDone', {
        history: String(res.deletedHistory ?? 0),
        details: String(res.deletedDetails ?? 0),
      }))
      setResetOpen(false)
      await store.loadUsage(period())
    } catch {
      // Error surfaced by api.ts
    } finally {
      setResetting(false)
    }
  }

  const cacheHitRate = createMemo(() => {
    const prompt = store.usageStats.totalPromptTokens ?? 0
    const cached = store.usageStats.totalCachedTokens ?? 0
    if (prompt <= 0 || cached <= 0) return null
    return (cached / prompt) * 100
  })

  // The KPI tile shows what was actually spent. A subscription channel's
  // list-price equivalent is a comparison figure, not money out, so it is
  // subtracted here and reported separately — a total that mixes the two is
  // neither a spend figure nor a comparison figure.
  //
  // Three windows must not print a bare "$0.0000", which reads as "this was
  // free" when it means something else:
  //   - nothing priced at all (unpriced rows, or no requests): an em dash;
  //   - every row a subscription equivalent: the tilde form the breakdown rows
  //     already use, so one page does not show $0.0000 and ~$2.25 for the same
  //     condition;
  //   - an empty window: an em dash, because a total of zero over zero requests
  //     is not a measurement.
  const costKpi = createMemo(() => {
    const total = store.usageStats.totalCost ?? 0
    const sub = store.usageStats.totalSubscriptionCost ?? 0
    const unpriced = store.usageStats.totalUnpricedRequests ?? 0
    const requests = store.usageStats.totalRequests ?? 0
    const metered = total - sub
    if (total === 0) return requests > 0 && unpriced > 0 ? '—' : requests > 0 ? fmtCost(0) : '—'
    if (metered <= 0) return `~${fmtCost(sub)}`
    return fmtCost(metered)
  })

  const costKpiHint = createMemo(() => {
    const sub = store.usageStats.totalSubscriptionCost ?? 0
    const unpriced = store.usageStats.totalUnpricedRequests ?? 0
    const parts: string[] = []
    if (sub > 0) parts.push(t('usage.costBasis.subscriptionEquivalent', { amount: fmtCost(sub) }))
    if (unpriced > 0) parts.push(t('usage.costBasis.unpricedRequests', { count: fmtNum(unpriced) }))
    return parts.join(' · ')
  })

  // A bucket that was never priced shows an em dash, not $0.00: zero would
  // claim the traffic was free when it was simply unmeasured. A bucket whose
  // cost is entirely a subscription equivalent shows the figure with a tilde —
  // it is what the tokens would have cost at list price, not money spent.
  function breakdownCostText(item: { cost: number; subscriptionCost: number; unpricedRequests: number; requests?: number }): string {
    if (item.cost === 0) return item.unpricedRequests > 0 || (item.requests ?? 1) === 0 ? '—' : fmtCost(0)
    const metered = item.cost - item.subscriptionCost
    return item.subscriptionCost > 0 && metered <= 0 ? `~${fmtCost(item.subscriptionCost)}` : fmtCost(metered)
  }

  const kpis = createMemo(() => {
    const rate = cacheHitRate()
    // Four tiles on the 4-column grid. Input and output share one tile because
    // five tiles wrap, pushing cost onto a second row and breaking the strip.
    return [
      { label: t('usage.totalRequests'), value: fmtNum(store.usageStats.totalRequests ?? 0) },
      {
        label: t('usage.ioTokens'),
        value: `${fmtNum(store.usageStats.totalPromptTokens ?? 0)} / ${fmtNum(store.usageStats.totalCompletionTokens ?? 0)}`,
      },
      {
        label: t('usage.breakdown.cacheRate'),
        value: rate === null ? '—' : `${rate.toFixed(1)}%`,
      },
      { label: t('usage.estimatedCost'), value: costKpi(), hint: costKpiHint() || undefined },
    ]
  })

  type BreakdownDimension = 'provider' | 'model' | 'key' | 'endpoint' | 'client'

  const [dimension, setDimension] = useUrlState('dim', 'provider', (v): v is BreakdownDimension => ['provider', 'model', 'key', 'endpoint', 'client'].includes(v))
  // Rows are ordered by request volume; the columns carry every other number.
  // A metric picker only ever showed one cell of a dimension x metric grid, so
  // comparing two providers meant flipping it back and forth.

  const breakdownItems = createMemo(() => {
    const stats = store.usageStats
    let raw: Record<string, UsageDimensionItem> | undefined
    const dim = dimension()
    if (dim === 'provider') raw = stats.byProvider
    else if (dim === 'model') raw = stats.byModel
    else if (dim === 'key') raw = stats.byKey
    else if (dim === 'endpoint') raw = stats.byEndpoint
    else if (dim === 'client') raw = stats.byClient

    if (!raw) return []

    const items = Object.entries(raw).map(([key, v]) => {
      let displayName = key
      let keyDeleted = false
      if (dim === 'model') {
        const parts = key.split('|')
        displayName = resolveModelDisplayName(modelNameMap(), parts[0], parts[1]) || parts[0]
      } else if (dim === 'key' && key === 'default') {
        displayName = t('usage.defaultKeyLabel')
      } else if (dim === 'key') {
        // Resolve against the live key list, not the name snapshot stored with
        // each row: a snapshot goes stale the moment the key is renamed. The
        // snapshot is only a fallback for keys deleted since the request.
        const live = store.apiKeys().find(k => k.id === key)
        keyDeleted = !live && key !== 'default'
        if (live) {
          displayName = live.name || maskKey(live.key)
        } else {
          const snapshot = stats.keyNames?.[key]
          displayName = snapshot || (key.startsWith('cg-') ? maskKey(key) : key)
        }
      } else if (dim === 'client') {
        displayName = clientDisplayName(key, t)
      }

      const promptTokens = v.promptTokens || 0
      const completionTokens = v.completionTokens || 0
      const totalTokens = promptTokens + completionTokens
      const requests = v.requests || 0
      const failed = v.failed || 0
      const cachedTokens = v.cachedTokens || 0

      // Cache hit rate is prompt-side by definition: the cached share of the
      // context that was sent, not of the generated output.
      const cacheRate = promptTokens > 0 ? (cachedTokens / promptTokens) * 100 : null
      const successRate = requests > 0 ? ((requests - failed) / requests) * 100 : null

      return {
        key,
        displayName,
        requests,
        promptTokens,
        completionTokens,
        totalTokens,
        cachedTokens,
        cacheRate,
        failed,
        successRate,
        cost: v.cost || 0,
        subscriptionCost: v.subscriptionCost || 0,
        unpricedRequests: v.unpricedRequests || 0,
        // Versions observed for this client, most frequent first. Shown under
        // the name so a dozen patch releases do not become a dozen rows.
        versions: dim === 'client'
          ? Object.entries(stats.clientVersions?.[key] || {}).sort((a, b) => b[1] - a[1]).map(([ver]) => ver)
          : [],
        keyDeleted,
      }
    })

    return items.sort((a, b) => b.requests - a.requests)
  })

  const maxRequests = createMemo(() => Math.max(1, ...breakdownItems().map(i => i.requests)))

  const dimensionLabel = () => {
    switch (dimension()) {
      case 'provider': return t('usage.dimensions.provider')
      case 'model': return t('usage.dimensions.model')
      case 'key': return t('usage.dimensions.key')
      case 'endpoint': return t('usage.dimensions.endpoint')
      case 'client': return t('usage.dimensions.client')
    }
  }

  const detailColumns = (): Array<TableColumn<RequestDetail>> => [
    {
      key: 'timestamp',
      header: t('usage.tableHeaders.time'),
      cell: d => <span class="text-faint font-mono whitespace-nowrap">{fmtTime(d.timestamp, timeUnits())}</span>,
    },
    {
      key: 'model',
      header: t('usage.tableHeaders.model'),
      cell: d => (
        <div class="flex flex-col min-w-0 max-w-[260px]" title={canonicalModelId(d.model, d.provider) || '-'}>
          <span class="font-medium text-foreground truncate">{resolveModelDisplayName(modelNameMap(), d.model, d.provider) || d.model || '-'}</span>
          <Show when={Boolean(d.model && resolveModelDisplayName(modelNameMap(), d.model, d.provider) !== d.model)}>
            <span class="text-[10px] text-faint font-mono truncate">{canonicalModelId(d.model, d.provider)}</span>
          </Show>
        </div>
      ),
    },
    {
      key: 'status',
      header: t('usage.tableHeaders.status'),
      cell: d => <Badge tone={d.status === 'ok' ? 'green' : 'red'}>{d.status || '-'}</Badge>,
    },
    {
      key: 'promptTokens',
      header: t('usage.tableHeaders.prompt'),
      align: 'right',
      cell: d => <span class="tabular-nums">{fmtNum(d.promptTokens ?? 0)}</span>,
    },
    {
      key: 'completionTokens',
      header: t('usage.tableHeaders.completion'),
      align: 'right',
      cell: d => <span class="tabular-nums">{fmtNum(d.completionTokens ?? 0)}</span>,
    },
    {
      key: 'latencyMs',
      header: t('usage.tableHeaders.latency'),
      align: 'right',
      cell: d => <span class="text-faint tabular-nums">{d.latencyMs ?? '-'}ms</span>,
    },
    {
      key: 'client',
      header: t('usage.clientColumn'),
      cell: d => <span class="text-faint text-[11px] whitespace-nowrap">{d.client ? clientDisplayName(d.client, t) : '-'}</span>,
    },
    {
      key: 'details',
      header: t('usage.tableHeaders.details'),
      align: 'right',
      cell: d => (
        <IconButton
          size="sm"
          variant="ghost"
          type="button"
          onClick={() => setSelectedDetail(d)}
          title={t('usage.viewDetailTitle')}
          aria-label={t('usage.viewDetailTitle')}
        >
          <IconEye size={14} />
        </IconButton>
      ),
    },
  ]

  return (
    <div class="space-y-5 stagger">
      <PageHeader
        title={t('usage.title')}
        subtitle={t('usage.subtitle', { count: fmtNum(store.usageStats.totalRequestsLifetime ?? 0) })}
        actions={
          <div class="flex items-center gap-2.5 flex-wrap">
            <Segmented
              value={subTab()}
              onChange={selectSubTab}
              options={[
                { value: 'overview', label: t('usage.overview') },
                { value: 'details', label: `${t('usage.requestDetails')} (${store.requestDetailsPagination().totalItems || 0})` },
              ]}
            />
            <Button variant={live() ? 'danger' : 'secondary'} size="sm" onClick={toggleLive} class="flex items-center gap-2">
              <StatusDot
                status={live() ? 'active' : 'paused'}
                tone={live() ? 'red' : 'accent'}
                size="sm"
              />
              <span>{live() ? t('usage.stopLive') : t('usage.liveEvents')}</span>
            </Button>
            <Button variant="ghost" size="sm" onClick={() => setResetOpen(true)} class="text-xs text-faint hover:text-danger">
              {t('usage.resetStats')}
            </Button>
          </div>
        }
      />

      <TabTransition
        value={subTab()}
        order={['overview', 'details']}
      >
        {tab => (
          <Switch>
            <Match when={tab === 'overview'}>
              <div class="space-y-5">
                <GatewayTopology
                  providers={store.providers()}
                  activeConnections={store.activeConnections()}
                  liveEvents={realtimeEvents()}
                />
                {/* 概览视图：KPI、Token 趋势、按提供商与实时事件 */}
        {/* KPI */}
        <AsyncState ready={!loading()} error={store.loadErrors.usage} onRetry={load} fallback={
          <div class="grid sm:grid-cols-2 lg:grid-cols-4 gap-3">
            <For each={[0, 1, 2, 3]}>{() => <Card class="p-4"><Skeleton class="h-8 w-24" /></Card>}</For>
          </div>
        }>
          <div class="grid sm:grid-cols-2 lg:grid-cols-4 gap-3">
            <For each={kpis()}>
              {k => <StatCard label={k.label} value={k.value} hint={k.hint} />}
            </For>
          </div>
        </AsyncState>
        {/* 图表 */}
        <Card class="p-5">
          <div class="flex flex-col sm:flex-row sm:items-center justify-between gap-3 mb-4">
            <div class="min-w-0 flex-1">
              <div class="flex flex-col items-start justify-center gap-1 h-14 lg:flex-row lg:items-center lg:justify-start lg:gap-2 lg:h-6">
                <h3 class="text-sm font-semibold whitespace-nowrap">{t('usage.tokenTrend')}</h3>
                <span class={`block min-w-0 max-w-full h-6 transition-opacity duration-150 ${hoveredPoint() ? 'opacity-100' : 'opacity-0 pointer-events-none'}`}>
                  <Badge tone="blue" class="max-w-full text-xs font-mono px-2 py-0.5 whitespace-nowrap">
                    <span class="truncate">{hoveredPoint()?.label ?? ''} · {fmtNum(hoveredPoint()?.tokens ?? 0)} Tokens</span>
                  </Badge>
                </span>
              </div>
              <p class="text-xs text-faint mt-0.5 wrap-anywhere">
                {t('usage.chartAggregateHint', { peak: fmtNum(maxTokens()) })}
              </p>
            </div>
            <Select class="w-full sm:w-40 min-w-0 shrink-0" size="sm" value={period()} options={periods()} onChange={v => { if (isPeriod(v)) { setPeriod(v); load() } }} align="right" />
          </div>

          <Show when={!loading()} fallback={<Show when={!store.loadErrors.usage}><Skeleton class="h-48 w-full" /></Show>}>
          <Show when={chart().length > 0} fallback={<Empty message={t('usage.noDataForPeriod')} />}>
            <div class="relative h-48 w-full flex flex-col justify-end pt-6 pb-1">
              {/* 背景水平参考基准线 */}
              <div class="absolute inset-x-0 top-6 bottom-7 flex flex-col justify-between pointer-events-none opacity-40">
                <div class="border-b border-dashed border-subtle w-full flex justify-end">
                  <span class="text-[9px] text-faint font-mono -mt-3.5 mr-1">{fmtNum(maxTokens())}</span>
                </div>
                <div class="border-b border-dashed border-subtle/50 w-full flex justify-end">
                  <span class="text-[9px] text-faint font-mono -mt-3.5 mr-1">{fmtNum(Math.round(maxTokens() / 2))}</span>
                </div>
                <div class="border-b border-subtle w-full" />
              </div>

              {/* 柱状主体：固定高度，flex-col 撑满，绝对防止子级高度崩塌 */}
              <div
                class="relative z-10 h-36 w-full flex items-stretch gap-1 sm:gap-1.5"
                onMouseLeave={() => setHoveredPoint(null)}
              >
                <For each={chart()}>
                  {(c, i) => {
                    const hasTokens = () => (c.tokens || 0) > 0
                    const heightPct = () => hasTokens() ? Math.max(5, Math.round(((c.tokens || 0) / maxTokens()) * 100)) : 0
                    const isVisible = () => i() === 0 || i() % labelInterval() === 0 || i() === chart().length - 1
                    const isHovered = () => hoveredPoint()?.label === c.label

                    return (
                      <div
                        class="flex-1 h-full flex flex-col items-center justify-end min-w-0 group cursor-pointer"
                        onMouseEnter={() => setHoveredPoint(c)}
                      >
                        {/* 柱状高度轨道 */}
                        <div class="relative w-full flex-1 flex items-end justify-center px-0.5">
                          <Show
                            when={hasTokens()}
                            fallback={
                              <div
                                class={`w-full max-w-[20px] h-[3px] rounded-full transition-colors ${
                                  isHovered() ? 'bg-accent' : 'bg-subtle/80 group-hover:bg-subtle'
                                }`}
                                title={`${c.label}: 0 tokens`}
                              />
                            }
                          >
                            <div
                              class={`w-full max-w-[22px] rounded-t transition-all duration-200 ${
                                isHovered()
                                  ? 'bg-accent shadow-sm shadow-accent/40 brightness-110'
                                  : 'bg-accent/75 group-hover:bg-accent'
                              }`}
                              style={{ height: `${heightPct()}%` }}
                              title={`${c.label}: ${fmtNum(c.tokens || 0)} tokens`}
                            />
                          </Show>
                        </div>

                        {/* X 轴日期标注：间距稀疏自适应，不展示文本的柱脚展示微圆点对齐 */}
                        <div class="h-6 w-full flex items-center justify-center pt-1.5 shrink-0">
                          <Show
                            when={isVisible()}
                            fallback={
                              <span
                                class={`w-1 h-1 rounded-full transition-colors ${
                                  isHovered() ? 'bg-accent scale-150' : 'bg-subtle/50 group-hover:bg-faint'
                                }`}
                              />
                            }
                          >
                            <span
                              class={`text-[10px] font-mono transition-colors truncate text-center ${
                                isHovered() ? 'text-accent font-semibold' : 'text-faint group-hover:text-foreground'
                              }`}
                            >
                              {c.label}
                            </span>
                          </Show>
                        </div>
                      </div>
                    )
                  }}
                </For>
              </div>
            </div>
          </Show>
          </Show>
        </Card>

        <div class="grid lg:grid-cols-2 gap-4">
          {/* 多维用量分析 */}
          <Card class="p-5 flex flex-col min-h-[380px]">
            <div class="flex items-center justify-between gap-3 mb-3">
              <div class="flex items-center gap-2 min-w-0">
                <h3 class="text-sm font-semibold truncate">{t('usage.breakdownTitle')}</h3>
                <span class="text-xs text-faint">({breakdownItems().length})</span>
              </div>
            </div>

            <div class="mb-3.5">
              <Segmented
                value={dimension()}
                onChange={setDimension}
                size="sm"
                block
                class="w-full"
                options={[
                  { value: 'provider', label: t('usage.dimensions.provider') },
                  { value: 'model', label: t('usage.dimensions.model') },
                  { value: 'key', label: t('usage.dimensions.key') },
                  { value: 'endpoint', label: t('usage.dimensions.endpoint') },
                  { value: 'client', label: t('usage.dimensions.client') },
                ]}
              />
            </div>

            <Show when={!loading()} fallback={<Show when={!store.loadErrors.usage}><Skeleton class="h-48 w-full" /></Show>}>
              <Show when={breakdownItems().length > 0} fallback={<Empty message={t('common.noData')} />}>
                <div class="flex-1 overflow-y-auto max-h-[320px]">
                  {/* Header labels the columns once; the volume bar stays because
                      relative magnitude is what a table alone cannot convey. */}
                  <div class="grid grid-cols-[minmax(0,1fr)_4.5rem_4.5rem_4rem_4rem] gap-x-3 px-2.5 pb-1.5 text-[10px] text-faint">
                    <span>{dimensionLabel()}</span>
                    <span class="text-right">{t('usage.metrics.requests')}</span>
                    <span class="text-right">{t('usage.breakdown.cacheRate')}</span>
                    <span class="text-right">{t('usage.breakdown.successRate')}</span>
                    <span class="text-right">{t('usage.metrics.cost')}</span>
                  </div>
                  <For each={breakdownItems()}>
                    {item => (
                      <div
                        class="group grid grid-cols-[minmax(0,1fr)_4.5rem_4.5rem_4rem_4rem] items-center gap-x-3 text-xs py-2 px-2.5 rounded-lg hover:bg-hover transition-colors"
                        title={`${item.displayName}
${t('usage.metrics.requests')}: ${fmtNum(item.requests)}${item.failed > 0 ? ` (${fmtNum(item.failed)} ${t('usage.breakdown.failed')})` : ''}
${t('usage.metrics.promptTokens')}: ${fmtNum(item.promptTokens)}
${t('usage.metrics.completionTokens')}: ${fmtNum(item.completionTokens)}
${t('usage.metrics.totalTokens')}: ${fmtNum(item.totalTokens)}
${t('usage.breakdown.cacheRate')}: ${item.cacheRate !== null ? item.cacheRate.toFixed(1) + '%' : '—'} (${fmtNum(item.cachedTokens)})
${t('usage.breakdown.successRate')}: ${item.successRate !== null ? item.successRate.toFixed(1) + '%' : '—'}
${t('usage.metrics.cost')}: ${breakdownCostText(item)}`}
                      >
                        <div class="min-w-0">
                          <div class="flex items-center gap-2 min-w-0">
                            <Show when={dimension() === 'provider'}>
                              <ProviderAvatar provider={item.key} size="sm" class="w-5 h-5 rounded-md shrink-0" />
                            </Show>
                            <span class="truncate font-medium text-[11px]" title={item.displayName}>
                              {item.displayName}
                            </span>
                            {/* Historical rows outlive the key they belong to; say
                                so rather than showing a label that looks current. */}
                            <Show when={item.keyDeleted}>
                              <Badge tone="gray" class="text-[9px] px-1 py-0 shrink-0">
                                {t('usage.keyDeleted')}
                              </Badge>
                            </Show>
                          </div>
                          <Show when={item.versions.length > 0}>
                            <div class="flex flex-wrap gap-1 mt-1">
                              <For each={item.versions.slice(0, 3)}>
                                {ver => <Badge tone="gray" class="text-[9px] px-1 py-0 font-mono">{ver}</Badge>}
                              </For>
                              <Show when={item.versions.length > 3}>
                                <span class="text-[9px] text-faint self-center">+{item.versions.length - 3}</span>
                              </Show>
                            </div>
                          </Show>
                          <div class="mt-1 h-1 rounded-full bg-control/70 overflow-hidden">
                            <div
                              class="h-full bg-accent transition-all duration-300 rounded-full"
                              style={{ width: `${Math.max(2, (item.requests / maxRequests()) * 100)}%` }}
                            />
                          </div>
                        </div>

                        <span class="text-right font-mono text-[11px] text-foreground tabular-nums">
                          {fmtNum(item.requests)}
                          <Show when={item.failed > 0}>
                            <span class="text-danger text-[9px] ml-0.5">/{fmtNum(item.failed)}</span>
                          </Show>
                        </span>

                        <span class="text-right font-mono text-[11px] tabular-nums" classList={{'text-success': (item.cacheRate ?? 0) >= 50, 'text-faint': (item.cacheRate ?? 0) < 50}}>
                          <Show when={item.cacheRate !== null} fallback="—">
                            {item.cacheRate!.toFixed(1)}%
                          </Show>
                        </span>

                        <span class="text-right font-mono text-[11px] tabular-nums" classList={{'text-danger': (item.successRate ?? 100) < 95, 'text-faint': (item.successRate ?? 100) >= 95}}>
                          <Show when={item.successRate !== null} fallback="—">
                            {item.successRate!.toFixed(1)}%
                          </Show>
                        </span>

                        <span class="text-right font-mono text-[11px] text-faint tabular-nums">
                          {breakdownCostText(item)}
                        </span>
                      </div>
                    )}
                  </For>
                </div>
              </Show>
            </Show>
          </Card>

          {/* 实时事件 */}
          <Card class="p-5 flex flex-col min-h-[380px]">
            <div class="flex items-center justify-between mb-4">
              <div class="flex items-center gap-2">
                <h3 class="text-sm font-semibold">{t('usage.liveEvents')}</h3>
                <Show when={liveEvents().length > 0}>
                  <span class="text-xs text-faint">({liveEvents().length})</span>
                </Show>
              </div>
              <Show when={live()} fallback={<Badge tone="gray">{t('common.paused')}</Badge>}>
                <Badge tone="green">{t('usage.connecting')}</Badge>
              </Show>
            </div>

            <Show when={liveEvents().length > 0} fallback={<Empty message={live() ? t('usage.waitingEvents') : t('usage.clickLiveToListen')} />}>
              <div class="space-y-2 flex-1 max-h-[360px] overflow-y-auto px-1">
                <For each={liveEvents()}>
                  {e => (
                    <div class="flex flex-col gap-1.5 py-2 px-2.5 rounded-lg border border-subtle/50 bg-surface-inset/30 hover:bg-hover transition-colors">
                      {/* Fixed badge/latency columns keep both edges aligned no matter
                          how long the model id or status text is. */}
                      <div class="grid grid-cols-[auto_minmax(0,1fr)_3.75rem_4rem] items-center gap-x-2 text-xs">
                        <span class="text-faint font-mono text-[10px] whitespace-nowrap">{fmtTime(e.timestamp, timeUnits())}</span>
                        <div class="flex items-baseline gap-1 min-w-0 overflow-hidden" title={canonicalModelId(e.model, e.provider) || e.endpoint || '-'}>
                          <span class="font-medium text-foreground text-[11px] truncate">{resolveModelDisplayName(modelNameMap(), e.model, e.provider) || e.endpoint || '-'}</span>
                          <Show when={Boolean(e.model && resolveModelDisplayName(modelNameMap(), e.model, e.provider) !== e.model)}>
                            <span class="text-[9px] text-faint font-mono truncate hidden sm:inline">({canonicalModelId(e.model, e.provider)})</span>
                          </Show>
                        </div>
                        <div class="flex justify-end min-w-0">
                          <Badge
                            tone={e.status === 'ok' ? 'green' : e.status === 'routing' ? 'blue' : e.status === 'canceled' ? 'amber' : 'red'}
                            class="text-[10px] px-1.5 py-0 max-w-full truncate"
                          >
                            {e.status || '-'}
                          </Badge>
                        </div>
                        <span class="text-right font-mono text-[10px] text-faint tabular-nums whitespace-nowrap">
                          {e.latencyMs != null ? `${e.latencyMs}ms` : ''}
                        </span>
                      </div>
                      <div class="flex items-center justify-between gap-2 text-[10px] text-faint">
                        <span class="font-mono truncate min-w-0" title={e.endpoint}>{e.endpoint || '/v1/chat/completions'}</span>
                        <Show when={e.client}>
                          <span class="shrink-0 text-[10px]">{clientDisplayName(e.client, t)}</span>
                        </Show>
                        <Show when={(e.promptTokens || 0) > 0 || (e.completionTokens || 0) > 0}>
                          <div class="flex items-center gap-2 font-mono whitespace-nowrap shrink-0">
                            <span>in: <span class="text-foreground tabular-nums">{fmtNum(e.promptTokens ?? 0)}</span></span>
                            <span>out: <span class="text-foreground tabular-nums">{fmtNum(e.completionTokens ?? 0)}</span></span>
                          </div>
                        </Show>
                      </div>
                    </div>
                  )}
                </For>
              </div>
            </Show>
          </Card>
        </div>
              </div>
            </Match>
            <Match when={tab === 'details'}>
              <Card class="p-5">
          <div class="flex flex-wrap items-center justify-between gap-2 mb-4">
            <h3 class="text-sm font-semibold">{t('usage.requestDetailsLog')}</h3>
            <span class="text-xs text-faint">{t('usage.totalRecords', { count: store.requestDetailsPagination().totalItems })}</span>
          </div>
          <Show when={store.requestDetails().length > 0} fallback={<Empty message={t('usage.noRecords')} />}>
            <Table
              compact
              columns={detailColumns()}
              data={store.requestDetails()}
              keyField={(_, i) => i}
              class="shadow-none! bg-transparent! border-subtle/60 max-h-[max(12rem,calc(100dvh-320px))] overflow-y-auto"
            />
            {/* 分页 */}
            <div class="flex flex-wrap items-center justify-between gap-3 mt-4 pt-3 border-t border-subtle/50">
              <span class="text-xs text-faint">
                {t('usage.totalRecords', { count: store.requestDetailsPagination().totalItems })}
              </span>
              <Pagination
                page={store.requestDetailsPagination().page}
                totalPages={Math.max(1, store.requestDetailsPagination().totalPages)}
                showSummary
                onChange={p => store.loadRequestDetails(p, 10)}
              />
            </div>
          </Show>
              </Card>
            </Match>
          </Switch>
        )}
      </TabTransition>

      {/* 请求明细详情弹窗 */}
      <RequestDetailModal
        item={selectedDetail()}
        onClose={() => setSelectedDetail(null)}
      />

      {/* 重置统计：明确列出将被删除的记录条数，因为操作不可撤销 */}
      <Modal
        open={resetOpen()}
        title={t('usage.resetStats')}
        size="sm"
        onClose={() => !resetting() && setResetOpen(false)}
        footer={
          <div class="flex items-center gap-2">
            <Button variant="secondary" size="sm" disabled={resetting()} onClick={() => setResetOpen(false)}>
              {t('common.cancel')}
            </Button>
            <Button variant="danger" size="sm" loading={resetting()} onClick={doResetUsage}>
              {t('usage.resetConfirmBtn')}
            </Button>
          </div>
        }
      >
        <div class="space-y-3 text-sm">
          <p class="text-foreground">{t('usage.resetWarn')}</p>
          <p class="text-xs text-faint">
            {t('usage.resetScope', { count: fmtNum(store.usageStats.totalRequests ?? 0) })}
          </p>
        </div>
      </Modal>
    </div>
  )
}

export default Usage
