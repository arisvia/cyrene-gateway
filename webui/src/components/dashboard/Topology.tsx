import { A } from '@solidjs/router'
import { For, Show, createEffect, createMemo, createSignal, onCleanup, onMount, untrack, type JSX } from 'solid-js'
import { Badge, Card, IconButton, IconRotateCcw } from 'cyrene-ui'
import { CyreneLogo, ProviderAvatar, TopologyGraph } from '@/components/ui'
import { useI18n } from '@/i18n'
import { useGatewayStore } from '@/stores/gateway'
import type { LiveUsageEvent, Provider } from '@/types/domain'

interface TopologyProps {
  providers: Provider[]
  activeConnections?: number
  liveEvents?: LiveUsageEvent[]
}

export function GatewayTopology(props: TopologyProps): JSX.Element {
  const store = useGatewayStore()
  const { t } = useI18n()
  let containerRef: HTMLDivElement | undefined
  const [zoom, setZoom] = createSignal(1)
  const [reducedMotion, setReducedMotion] = createSignal(false)
  const [fitZoom, setFitZoom] = createSignal(1)
  const [pan, setPan] = createSignal({ x: 0, y: 0 })
  const [isDragging, setIsDragging] = createSignal(false)
  const [dragStart, setDragStart] = createSignal({ x: 0, y: 0 })
  const [hoveredNode, setHoveredNode] = createSignal<string | null>(null)
  const [activeHits, setActiveHits] = createSignal<Record<string, { latencyMs?: number; tokensPerSec?: number; expiresAt: number }>>({})
  let hitTimer: ReturnType<typeof setInterval> | undefined

  // Track concurrent providers independently so one request no longer hides another.
  createEffect(() => {
    const now = Date.now()
    const next: Record<string, { latencyMs?: number; tokensPerSec?: number; expiresAt: number }> = {}
    for (const event of (props.liveEvents || []).slice(0, 24)) {
      if (!event.provider) continue
      const ongoing = ['accepted', 'routing', 'upstream_connected', 'streaming', 'fallback'].includes(event.type || event.status || '')
      // Throughput drives the pulse speed: a provider streaming 700 tok/s
      // should look visibly busier than one dribbling 20 tok/s, which latency
      // alone cannot express (a slow first byte and a slow stream look alike).
      const tokens = (event.promptTokens ?? 0) + (event.completionTokens ?? 0)
      const secs = (event.latencyMs ?? 0) / 1000
      const tokensPerSec = tokens > 0 && secs > 0.05 ? tokens / secs : undefined
      next[event.provider] = {
        latencyMs: event.latencyMs,
        tokensPerSec,
        expiresAt: now + (ongoing ? 60_000 : 8_000),
      }
    }
    if (Object.keys(next).length > 0) setActiveHits(previous => ({ ...previous, ...next }))
  })

  onMount(() => {
    hitTimer = setInterval(() => {
      const now = Date.now()
      setActiveHits(previous => {
        const kept = Object.entries(previous).filter(([, hit]) => hit.expiresAt > now)
        // Returning the same reference keeps the graph from re-rendering every
        // second while nothing has actually expired.
        if (kept.length === Object.keys(previous).length) return previous
        return Object.fromEntries(kept)
      })
    }, 1_000)
  })

  onCleanup(() => {
    if (hitTimer) clearInterval(hitTimer)
  })

  const providers = createMemo(() => props.providers || [])
  const activeCount = createMemo(() => providers().filter(p => p.isActive).length)

  // 计算节点放射状环形排布坐标 (以中心 0,0 为原点)
  // 按 provider 唯一归属分组：同品牌合并为一个卡片，右侧动态显示当前激活账号/总账号数
  const nodePositions = createMemo(() => {
    const list = providers()
    if (list.length === 0) return []

    // 聚合同一 provider 的连接
    const map = new Map<string, {
      id: string
      provider: string
      name: string
      color?: string
      accounts: Provider[]
      activeAccount?: Provider
      isActive: boolean
      isHitting: boolean
      recentLatency?: number
    }>()

    for (const p of list) {
      const key = p.provider
      const existing = map.get(key)
      const reg = store.registryList().find(r => r.id === p.provider)
      const color = reg?.color
      if (!existing) {
        map.set(key, {
          id: p.id,
          provider: p.provider,
          name: p.name || p.provider,
          color,
          accounts: [p],
          activeAccount: p.isActive ? p : undefined,
          isActive: p.isActive,
          isHitting: false,
        })
      } else {
        if (!existing.color && color) existing.color = color
        existing.accounts.push(p)
        // 优先采纳激活的账号
        if (p.isActive) {
          existing.isActive = true
          if (!existing.activeAccount) {
            existing.activeAccount = p
          }
        }
      }
    }

    const grouped = Array.from(map.values())
    const count = grouped.length
    if (count === 0) return []
    // 规整放射布局：角度均匀分布，半径恒定（椭圆环适配宽扁容器）。
    // rx 随节点数自适应保证相邻卡片弦距，ry 压缩高度换取更大的缩放比例。
    //
    // ry 的压缩比原为 0.8。卡片高度远小于宽度，纵向辐条两端各只被卡片边缘遮住
    // 约 30px，而横向与斜向辐条进入矩形卡片时遮掉更多，于是纵向辐条虽然几何距离
    // 更短，可见段却最长（0.8 时实测 128px vs 横向 85px），看起来像被拉长。
    // 0.65 时三者可见长度约 93/85/88px，差值落在无法分辨的范围内，同时比 0.62
    // 保留更多纵向空间。
    const rx = count <= 1 ? 235 : Math.max(235, Math.min(340, 110 / Math.sin(Math.PI / count)))
    const ry = Math.min(260, Math.round(rx * 0.65))

    return grouped.map((g, i) => {
      const angle = (i / count) * 2 * Math.PI - Math.PI / 2
      const x = Math.round(Math.cos(angle) * rx)
      const y = Math.round(Math.sin(angle) * ry)
      const hitEntry = Object.entries(activeHits()).find(([provider]) => (
        provider === g.provider ||
        g.accounts.some(a => a.id === provider) ||
        (g.name !== '' && provider.toLowerCase().includes(g.name.toLowerCase()))
      ))
      const hit = hitEntry?.[1]
      const isHitting = !!hit

      return {
        ...g,
        x,
        y,
        isHitting,
        recentLatency: isHitting ? hit?.latencyMs : undefined,
        tokensPerSec: isHitting ? hit?.tokensPerSec : undefined,
        color: g.color || 'var(--accent)',
      }
    })
  })

  // 缩放范围为 30% ~ 200%，重置时恢复适配视窗的比例。
  function zoomIn(): void {
    setZoom(z => Math.min(2.0, Number((z + 0.15).toFixed(2))))
  }

  function zoomOut(): void {
    setZoom(z => Math.max(0.3, Number((z - 0.15).toFixed(2))))
  }

  function resetView(): void {
    setZoom(fitZoom())
    setPan({ x: 0, y: 0 })
  }

  // 鼠标拖拽平移
  function handleMouseDown(e: MouseEvent): void {
    if ((e.target as HTMLElement).closest('button')) return
    setIsDragging(true)
    setDragStart({ x: e.clientX - pan().x, y: e.clientY - pan().y })
  }

  function handleMouseMove(e: MouseEvent): void {
    if (!isDragging()) return
    setPan({ x: e.clientX - dragStart().x, y: e.clientY - dragStart().y })
  }

  function handleMouseUp(): void {
    setIsDragging(false)
  }

  // 滚轮缩放（以视窗绝对中心为原点）
  function handleWheel(e: WheelEvent): void {
    e.preventDefault()
    const delta = e.deltaY < 0 ? 0.08 : -0.08
    setZoom(z => Math.max(0.3, Math.min(2.0, Number((z + delta).toFixed(2)))))
  }

  // 依据节点实际 extent 动态计算适配缩放，取代写死的分母常量。
  function applyFit(): void {
    if (!containerRef) return
    const { width, height } = containerRef.getBoundingClientRect()
    const pts = nodePositions()
    const halfW = pts.reduce((m, p) => Math.max(m, Math.abs(p.x)), 0) + 102
    const halfH = pts.reduce((m, p) => Math.max(m, Math.abs(p.y)), 0) + 38
    const fit = Math.min(1, (width - 32) / (2 * halfW), (height - 144) / (2 * halfH))
    setFitZoom(Math.max(0.3, fit))
    setZoom(Math.max(0.3, fit))
    setPan({ x: 0, y: 0 })
  }

  // provider 数量变化时重算适配；untrack 防止流量心跳状态抖动重置用户缩放。
  createEffect(() => {
    providers().length
    untrack(applyFit)
  })

  onMount(() => {
    window.addEventListener('mouseup', handleMouseUp)
    const motion = window.matchMedia('(prefers-reduced-motion: reduce)')
    const updateMotion = () => setReducedMotion(motion.matches)
    updateMotion()
    motion.addEventListener('change', updateMotion)
    const observer = new ResizeObserver(applyFit)
    if (containerRef) observer.observe(containerRef)
    onCleanup(() => {
      motion.removeEventListener('change', updateMotion)
      observer.disconnect()
    })
  })

  onCleanup(() => {
    window.removeEventListener('mouseup', handleMouseUp)
  })

  return (
    <Card class="h-[460px] sm:h-[480px] overflow-hidden relative border border-subtle/80 animate-fade-in select-none">
      {/* 顶部标题栏与状态指示 */}
      <div class="absolute top-4 left-4 right-4 z-20 flex items-center justify-between gap-4 pointer-events-none">
        <div class="pointer-events-auto px-3 py-1.5 rounded-xl glass-panel shadow-xs backdrop-blur-md">
          <h3 class="text-xs font-semibold flex flex-wrap items-center gap-2 text-foreground">
            {t('topology.title')}
            <Badge tone="green" class="text-xs! px-1.5 py-0">
              {t('topology.activeChannels', { count: activeCount() })}
            </Badge>
          </h3>
          <p class="text-xs text-faint">
            {t('topology.subtitle')}
          </p>
        </div>

        {/* 状态图例 */}
        <div class="hidden sm:flex shrink-0 items-center gap-3 text-xs text-faint pointer-events-auto px-3 py-1.5 rounded-xl glass-panel shadow-xs backdrop-blur-md">
          <span class="flex items-center gap-1.5">
            <span class="w-2 h-2 rounded-full bg-accent" /> {t('topology.legendRouting')}
          </span>
          <span class="flex items-center gap-1.5">
            <span class="w-2 h-2 rounded-full bg-success" /> {t('topology.legendActive')}
          </span>
          <span class="flex items-center gap-1.5">
            <span class="w-2 h-2 rounded-full bg-faint" /> {t('topology.legendInactive')}
          </span>
        </div>
      </div>

      {/* 点阵网格背景 (随平移无缝滚动) */}
      <div
        class="absolute inset-0 pointer-events-none opacity-30 dark:opacity-15"
        style={{
          'background-image': 'radial-gradient(currentColor 1px, transparent 1px)',
          'background-size': '24px 24px',
          'background-position': `${pan().x}px ${pan().y}px`,
        }}
      />

      {/* 画布拖拽与视窗视口 */}
      <div
        ref={containerRef}
        class="w-full h-full relative cursor-grab active:cursor-grabbing overflow-hidden flex items-center justify-center"
        onMouseDown={handleMouseDown}
        onMouseMove={handleMouseMove}
        onWheel={handleWheel}
      >
        {/* 核心缩放图层：严格以 (0,0) 为几何中心对称放大/缩小 */}
        <div
          class="absolute top-1/2 left-1/2 w-0 h-0 transition-transform duration-75 ease-out"
          style={{
            transform: `translate(${pan().x}px, ${pan().y}px) scale(${zoom()})`,
            'transform-origin': '0 0',
          }}
        >
          <TopologyGraph nodes={nodePositions()} hoveredNode={hoveredNode()} reducedMotion={reducedMotion()} />

          {/* 中心枢纽 */}
          <div
            class={`absolute top-0 left-0 -translate-x-1/2 -translate-y-1/2 z-20 w-[180px] h-[52px] px-3 py-2 rounded-2xl glass-float transition-all duration-300 cursor-default flex items-center gap-2.5 ${
              Object.keys(activeHits()).length > 0
                ? 'border-accent ring-2 ring-accent/30 shadow-[0_0_16px_color-mix(in_srgb,var(--accent)_20%,transparent)]'
                : 'border-accent/30 shadow-xs hover:border-accent/50'
            }`}
          >
            <div class="relative shrink-0">
              <CyreneLogo class="w-6 h-6" />
              <span class={`absolute -bottom-0.5 -right-0.5 w-2 h-2 rounded-full ring-2 ring-bg-elevated transition-colors duration-200 ${
                Object.keys(activeHits()).length > 0 ? 'bg-accent shadow-[0_0_6px_var(--accent)]' : 'bg-success'
              }`} />
            </div>
            <div class="min-w-0 flex-1">
              <div class="font-bold text-xs tracking-tight text-foreground truncate flex items-center gap-1">
                <span>Cyrene Gateway</span>
              </div>
              <div class={`text-xs font-medium flex items-center gap-1 transition-colors duration-200 ${
                Object.keys(activeHits()).length > 0 ? 'text-accent font-semibold' : 'text-accent/90'
              }`}>
                <span class="truncate">{Object.keys(activeHits()).length > 0 ? t('topology.routing') : t('topology.core')}</span>
                <span class="shrink-0 text-faint">{t('topology.activeCount', { count: activeCount() })}</span>
              </div>
            </div>
          </div>

          {/* 同品牌上游合并为一个卡片，显示激活账号。 */}
          <For each={nodePositions()}>
            {node => {
              const reg = () => store.registryList().find(r => r.id === node.provider)
              const providerDisplayName = () => reg()?.name || node.provider

              function accountSubtitle(): string {
                if (node.accounts.length > 1) {
                  const activeAccounts = node.accounts.filter(account => account.isActive).length
                  return t('topology.accountsActive', { active: activeAccounts, total: node.accounts.length })
                }
                const account = node.activeAccount || node.accounts[0]
                if (!account) return t('topology.notConfigured')
                if (!account.isActive) return t('common.disabled')
                if (account.email) return account.email
                if (account.name && account.name.trim() !== providerDisplayName() && account.name.trim().toLowerCase() !== node.provider.toLowerCase()) {
                  return account.name
                }
                if (account.data?.credentialHint) return String(account.data.credentialHint)
                if (account.authType === 'api-key') return 'API Key'
                if (account.authType === 'oauth') return t('topology.oauthAuth')
                return account.authType || t('topology.activeNow')
              }

              function nodeStateClass(): string {
                if (!node.isActive) return 'border-subtle/50 opacity-60 hover:opacity-100 focus-visible:opacity-100'
                if (node.isHitting) return 'border-accent ring-2 ring-accent/30 shadow-[0_0_16px_color-mix(in_srgb,var(--accent)_20%,transparent)]'
                if (hoveredNode() === node.id) return 'border-accent/60'
                return 'border-subtle hover:border-accent/50'
              }

              function statusClass(): string {
                if (!node.isActive) return 'bg-faint'
                if (node.isHitting) return 'bg-accent'
                return 'bg-success'
              }

              return (
                <div
                  class="absolute -translate-x-1/2 -translate-y-1/2 z-10 transition-all duration-200 group"
                  style={{
                    left: `${node.x}px`,
                    top: `${node.y}px`,
                  }}
                  onMouseEnter={() => setHoveredNode(node.id)}
                  onMouseLeave={() => setHoveredNode(null)}
                >
                  <A
                    href={`/providers/${node.id}`}
                    onFocus={() => setHoveredNode(node.id)}
                    onBlur={() => setHoveredNode(null)}
                    class={`w-[180px] h-[52px] px-3 py-2 rounded-2xl glass-float border shadow-sm flex items-center gap-2.5 transition-all duration-300 cursor-pointer no-underline ${nodeStateClass()}`}
                  >
                    <ProviderAvatar
                      provider={node.provider}
                      name={providerDisplayName()}
                      color={reg()?.color}
                      size="sm"
                      class="shrink-0"
                    />
                    <div class="min-w-0 flex-1">
                      <div class="text-xs font-semibold text-foreground flex items-center justify-between gap-1">
                        <span class="truncate">{providerDisplayName()}</span>
                        <span class="relative flex h-2.5 w-2.5 shrink-0 items-center justify-center">
                          <Show when={node.isActive && node.isHitting && !reducedMotion()}>
                            <span class="animate-pulse absolute inline-flex h-full w-full rounded-full bg-accent opacity-50" />
                          </Show>
                          <span class={`relative inline-flex rounded-full h-2 w-2 ${statusClass()}`} />
                        </span>
                      </div>
                      <div class="text-xs text-faint font-mono truncate mt-0.5 flex items-center justify-between gap-1">
                        <span class="truncate">{accountSubtitle()}</span>
                        <Show when={node.isHitting && node.recentLatency}>
                          <span class="text-accent shrink-0 font-semibold font-mono">{node.recentLatency}ms</span>
                        </Show>
                      </div>
                    </div>
                  </A>
                </div>
              )
            }}
          </For>
        </div>
      </div>

      {/* 左下角视窗控制器 (缩放/重置) */}
      <div class="absolute bottom-4 left-4 z-20 flex items-center gap-1 glass-float p-1 rounded-xl">
        <IconButton onClick={zoomIn} title={t('topology.zoomIn')} aria-label={t('topology.zoomIn')}>+</IconButton>
        <IconButton onClick={zoomOut} title={t('topology.zoomOut')} aria-label={t('topology.zoomOut')}>−</IconButton>
        <IconButton onClick={resetView} title={t('topology.reset')} aria-label={t('topology.reset')}>
          <IconRotateCcw size={14} />
        </IconButton>
        <span class="text-[10px] text-faint px-1.5 tabular-nums font-mono">
          {Math.round(zoom() * 100)}%
        </span>
      </div>
    </Card>
  )
}
