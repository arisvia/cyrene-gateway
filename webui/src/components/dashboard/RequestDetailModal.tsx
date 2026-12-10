import { type Component, Show, createSignal, createResource } from 'solid-js'
import { Modal, Badge, Button, Spinner, Segmented, Descriptions, CodeBlock, IconMessageSquare, IconSparkles } from 'cyrene-ui'
import { ProviderAvatar } from '@/components/ui'
import { api } from '@/lib/api'
import { useI18n } from '@/i18n'
import { formatNumber as fmtNum, formatCostBasis as fmtCostBasis, timeAgo as fmtTime, timeUnitsFor } from '@/lib/format'
import { fetchModelDisplayNameMap, resolveModelDisplayName, canonicalModelId } from '@/lib/models'
import { clientDisplayWithVersion } from '@/lib/clients'
import type { RequestDetail } from '@/types/domain'
interface RequestDetailModalProps {
  item: RequestDetail | null
  onClose: () => void
}

export const RequestDetailModal: Component<RequestDetailModalProps> = props => {
  const [activeTab, setActiveTab] = createSignal<'overview' | 'payload' | 'raw'>('overview')
  const [modelNameMap] = createResource(fetchModelDisplayNameMap)
  const { t } = useI18n()
  const timeUnits = () => timeUnitsFor(t)


  // 若 item 存在 id，尝试从后端获取更详细的持久化请求数据
  const [fullDetail] = createResource(
    () => props.item?.id,
    async id => {
      if (!id) return null
      try {
        const r = await api<RequestDetail>(`/api/usage/request-details/${encodeURIComponent(id)}`)
        return r || null
      } catch {
        return null
      }
    },
  )

  const detail = () => fullDetail() || props.item

  // Output throughput. Uses completion tokens only: prompt tokens are billed
  // before generation starts, so counting them would inflate the rate on
  // prefill-heavy requests and flatten the difference between models.
  // Prompt-side cache hit. Providers report cached tokens only when they hit;
  // zero means either a miss or a provider that does not report at all, so the
  // rate is shown only when the field is present.
  const cacheHitRate = () => {
    const cached = detail()?.cachedTokens ?? 0
    const prompt = detail()?.promptTokens ?? 0
    if (cached <= 0 || prompt <= 0) return null
    return (cached / prompt) * 100
  }

  const tokensPerSec = () => {
    const out = detail()?.completionTokens ?? 0
    const ms = detail()?.latencyMs ?? 0
    if (out <= 0 || ms < 50) return null
    return out / (ms / 1000)
  }

  // A row persisted before the basis split carries no priceBasis at all. Its
  // cost is a zero because nothing was measured, not because the request was
  // free, so it has to render as unknown rather than falling through to a bare
  // "$0.0000" — the exact confusion the split was added to remove.
  const priceBasis = () => detail()?.priceBasis ?? 'unknown'
  // 清洗并提取对话内容（过滤冗长思考过程 <thinking> ... </thinking>）
  const cleanPayload = () => {
    const raw = detail()
    if (!raw || typeof raw !== 'object') return null
    const d = raw as Record<string, unknown>
    let dataObj = (d.data && typeof d.data === 'object' ? d.data : null) as Record<string, unknown> | null
    if (typeof d.data === 'string') {
      try {
        dataObj = JSON.parse(d.data) as Record<string, unknown>
      } catch { /* ignore */ }
    }
    let input = d.input ?? d.prompt ?? d.messages ?? dataObj?.input ?? dataObj?.prompt ?? dataObj?.messages ?? null
    let output = d.output ?? d.response ?? d.content ?? dataObj?.output ?? dataObj?.response ?? dataObj?.content ?? null

    // 如果为字符串，过滤思考块
    if (typeof output === 'string') {
      output = output.replace(/<thinking>[\s\S]*?<\/thinking>/gi, '').trim()
    } else if (output && typeof output === 'object' && 'content' in output) {
      const content = output.content
      if (typeof content === 'string') {
        output = content.replace(/<thinking>[\s\S]*?<\/thinking>/gi, '').trim()
      }
    }

    return { input, output }
  }

  return (
    <Modal
      open={Boolean(props.item)}
      size="2xl"
      title={t('usage.viewDetailTitle') || 'Request Details'}
      onClose={props.onClose}
      bodyClass="p-0 flex flex-col min-h-0 flex-1"
      header={
        <div class="flex items-center gap-3 min-w-0">
          <ProviderAvatar provider={props.item?.provider || 'default'} name={props.item?.provider} size="sm" class="shrink-0" />
          <div class="min-w-0">
            <div class="text-sm font-semibold text-text flex flex-wrap items-center gap-x-2 gap-y-1 min-w-0">
              <span class="min-w-0 break-words [overflow-wrap:anywhere]">{resolveModelDisplayName(modelNameMap(), props.item?.model, props.item?.provider) || t('common.unknownModel')}</span>
              <Show when={Boolean(props.item?.model && resolveModelDisplayName(modelNameMap(), props.item?.model, props.item?.provider) !== props.item?.model)}>
                <span class="text-xs text-muted font-mono font-normal min-w-0 break-words [overflow-wrap:anywhere]">({canonicalModelId(props.item?.model, props.item?.provider)})</span>
              </Show>
              <Badge tone={props.item?.status === 'ok' ? 'green' : 'red'} class="text-xs shrink-0">
                {props.item?.status || t('common.unknown')}
              </Badge>
            </div>
            <div class="text-xs text-faint font-mono truncate mt-0.5">
              ID: {props.item?.id || '-'} · {props.item?.timestamp ? fmtTime(props.item.timestamp, timeUnits()) : ''}
            </div>
          </div>
        </div>
      }
      footer={
        <Button size="sm" variant="secondary" onClick={props.onClose}>
          {t('common.close')}
        </Button>
      }
    >
      {/* 分段 Tab 切换器 */}
      <div class="px-4 sm:px-6 py-3 border-b border-subtle/40 flex flex-wrap items-center justify-between gap-3 shrink-0 bg-surface-inset/30">
        <Segmented
          value={activeTab()}
          onChange={setActiveTab}
          options={[
            { value: 'overview', label: t('requestDetail.tabs.overview') },
            { value: 'payload', label: t('requestDetail.tabs.payload') },
            { value: 'raw', label: t('requestDetail.tabs.raw') },
          ]}
        />

        <Show when={fullDetail.loading}>
          <div class="flex items-center gap-1.5 text-xs text-faint">
            <Spinner />
            <span>{t('requestDetail.loadingMeta')}</span>
          </div>
        </Show>
      </div>

          {/* 内容区 */}
          <div class="flex-1 min-h-0 min-w-0 overflow-y-auto px-4 sm:px-6 py-5 space-y-5 text-sm">
            {/* 1. 调度概览与 Token KPI */}
            <Show when={activeTab() === 'overview'}>
              <div class="grid grid-cols-2 sm:grid-cols-4 gap-3">
                <div class="p-3.5 rounded-xl bg-surface-inset/40 border border-subtle/60">
                  <div class="text-xs text-faint">{t('requestDetail.promptTokens')}</div>
                  <div class="text-base font-semibold mt-1 tabular-nums text-text">
                    {fmtNum(props.item?.promptTokens ?? 0)}
                  </div>
                </div>
                <div class="p-3.5 rounded-xl bg-surface-inset/40 border border-subtle/60">
                  <div class="text-xs text-faint">{t('requestDetail.completionTokens')}</div>
                  <div class="text-base font-semibold mt-1 tabular-nums text-text">
                    {fmtNum(props.item?.completionTokens ?? 0)}
                  </div>
                </div>
                <div class="p-3.5 rounded-xl bg-surface-inset/40 border border-subtle/60">
                  <div class="text-xs text-faint">{t('requestDetail.totalLatency')}</div>
                  <div class="text-base font-semibold mt-1 tabular-nums text-accent">
                    {props.item?.latencyMs ?? '-'} ms
                  </div>
                </div>
                <div class="p-3.5 rounded-xl bg-surface-inset/40 border border-subtle/60">
                  <div class="text-xs text-faint">{t('requestDetail.estimatedCost')}</div>
                  <div class="text-base font-semibold mt-1 tabular-nums text-text">
                    {fmtCostBasis(props.item?.cost ?? 0, priceBasis())}
                  </div>
                  <Show when={priceBasis() === 'subscription_equivalent'}>
                    <div class="text-[11px] text-faint mt-0.5">{t('requestDetail.costBasis.subscription')}</div>
                  </Show>
                  <Show when={priceBasis() === 'unknown'}>
                    <div class="text-[11px] text-faint mt-0.5">{t('requestDetail.costBasis.unknown')}</div>
                  </Show>
                  <Show when={!!props.item?.priceSource}>
                    <div class="text-[11px] text-faint mt-0.5" title={props.item?.priceProvider || ''}>
                      {props.item?.priceSource}
                      <Show when={props.item?.priceProvider}>
                        <span class="ml-1">· {props.item?.priceProvider}</span>
                      </Show>
                    </div>
                  </Show>
                  <Show when={props.item?.priceVia === 'display_name'}>
                    <div class="text-[11px] text-faint mt-0.5">
                      {t('requestDetail.costBasis.viaDisplayName', { name: props.item?.priceDisplayName || props.item?.model || '' })}
                    </div>
                  </Show>
                </div>
                <div class="p-3.5 rounded-xl bg-surface-inset/40 border border-subtle/60">
                  <div class="text-xs text-faint">{t('requestDetail.throughput')}</div>
                  <div class="text-base font-semibold mt-1 tabular-nums text-text">
                    <Show when={tokensPerSec()} fallback={<span class="text-faint">-</span>}>
                      {tokensPerSec()!.toFixed(1)}
                      <span class="text-xs font-normal text-faint ml-1">tok/s</span>
                    </Show>
                  </div>
                </div>
                <div class="p-3.5 rounded-xl bg-surface-inset/40 border border-subtle/60">
                  <div class="text-xs text-faint">{t('requestDetail.cacheHit')}</div>
                  <div class="text-base font-semibold mt-1 tabular-nums text-text">
                    <Show when={cacheHitRate()} fallback={<span class="text-faint">-</span>}>
                      {cacheHitRate()!.toFixed(1)}
                      <span class="text-xs font-normal text-faint ml-0.5">%</span>
                    </Show>
                  </div>
                </div>
                <div class="p-3.5 rounded-xl bg-surface-inset/40 border border-subtle/60">
                  <div class="text-xs text-faint">{t('requestDetail.turns')}</div>
                  <div class="text-base font-semibold mt-1 tabular-nums text-text">
                    <Show when={detail()?.turns} fallback={<span class="text-faint">-</span>}>
                      {fmtNum(detail()!.turns!)}
                    </Show>
                  </div>
                </div>
              </div>

              {/* 路由与调度属性列表 */}
              <Descriptions
                columns={2}
                items={[
                  { label: t('requestDetail.properties.provider'), value: <span class="font-semibold text-text">{props.item?.provider || '-'}</span> },
                  { label: t('requestDetail.properties.targetModel'), value: <span class="font-mono text-text">{props.item?.model || '-'}</span> },
                  { label: t('requestDetail.properties.endpoint'), value: <span class="font-mono text-faint">{props.item?.endpoint || '/v1/chat/completions'}</span> },
                  { label: t('requestDetail.properties.client'), value: <span class="font-mono text-faint">{clientDisplayWithVersion(detail()?.client, detail()?.clientVersion, t)}</span> },
                  ...(((detail()?.client === 'other' || detail()?.client === 'unknown') && detail()?.clientRaw)
                    ? [{ label: t('requestDetail.properties.clientRaw'), value: <span class="font-mono text-faint text-[11px]">{detail()!.clientRaw}</span>, span: 2 as const }]
                    : []),
                  { label: t('requestDetail.properties.timestamp'), value: <span class="font-mono text-faint">{props.item?.timestamp || '-'}</span> },
                  ...(props.item?.connectionId
                    ? [{ label: t('requestDetail.properties.connectionId'), value: <span class="font-mono text-faint">{props.item?.connectionId}</span> }]
                    : []),
                ]}
              />
            </Show>

            {/* 2. 输入输出摘要（智能过滤思考） */}
            <Show when={activeTab() === 'payload'}>
              <div class="space-y-4">
                {/* 客户端输入 */}
                <div class="space-y-1.5">
                  <div class="font-semibold text-text flex items-center gap-1.5 text-xs">
                    <IconMessageSquare size={14} class="text-accent" />
                    {t('requestDetail.inputContent')}
                  </div>
                  <div class="min-w-0 p-3.5 rounded-xl bg-control/50 text-text border border-control-border/60 font-mono text-xs leading-relaxed max-h-52 overflow-y-auto whitespace-pre-wrap break-words [overflow-wrap:anywhere] select-text">
                    {cleanPayload()?.input
                      ? (typeof cleanPayload()!.input === 'object' ? JSON.stringify(cleanPayload()!.input, null, 2) : String(cleanPayload()!.input))
                      : t('requestDetail.noPromptContent')}
                  </div>
                </div>

                {/* 模型回复 */}
                <div class="space-y-1.5">
                  <div class="font-semibold text-text flex items-center gap-1.5 text-xs">
                    <IconSparkles size={14} class="text-accent-2" />
                    {t('requestDetail.outputContent')}
                  </div>
                  <div class="min-w-0 p-3.5 rounded-xl bg-control/50 text-text border border-control-border/60 font-mono text-xs leading-relaxed max-h-52 overflow-y-auto whitespace-pre-wrap break-words [overflow-wrap:anywhere] select-text">
                    {cleanPayload()?.output
                      ? (typeof cleanPayload()!.output === 'object' ? JSON.stringify(cleanPayload()!.output, null, 2) : String(cleanPayload()!.output))
                      : t('requestDetail.noResponseContent')}
                  </div>
                </div>
              </div>
            </Show>

            {/* 3. 原始元数据 JSON */}
            <Show when={activeTab() === 'raw'}>
              <CodeBlock
                language="json"
                wrap
                maxHeight="20rem"
                code={JSON.stringify(detail(), null, 2)}
              />
            </Show>
          </div>
    </Modal>
  )
}
