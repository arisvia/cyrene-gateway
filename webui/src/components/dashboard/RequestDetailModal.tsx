import { type Component, Show, createSignal, createResource } from 'solid-js'
import { Modal, Badge, Button, Spinner, Segmented, IconMessageSquare, IconSparkles } from 'cyrene-ui'
import { ProviderAvatar } from '@/components/ui'
import { api } from '@/lib/api'
import { useI18n } from '@/i18n'
import { formatNumber as fmtNum, formatCost as fmtCost, timeAgo as fmtTime, timeUnitsFor } from '@/lib/format'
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
                    {fmtCost(props.item?.cost ?? 0)}
                  </div>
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
              <div class="rounded-xl border border-subtle/60 bg-surface-inset/30 divide-y divide-subtle/40">
                <div class="px-4 py-3 flex flex-wrap items-start justify-between gap-x-4 gap-y-1 min-w-0 break-words [overflow-wrap:anywhere]">
                  <span class="text-faint">{t('requestDetail.properties.provider')}</span>
                  <span class="font-semibold text-text">{props.item?.provider || '-'}</span>
                </div>
                <div class="px-4 py-3 flex flex-wrap items-start justify-between gap-x-4 gap-y-1 min-w-0 break-words [overflow-wrap:anywhere]">
                  <span class="text-faint">{t('requestDetail.properties.targetModel')}</span>
                  <span class="font-mono text-text">{props.item?.model || '-'}</span>
                </div>
                <div class="px-4 py-3 flex flex-wrap items-start justify-between gap-x-4 gap-y-1 min-w-0 break-words [overflow-wrap:anywhere]">
                  <span class="text-faint">{t('requestDetail.properties.endpoint')}</span>
                  <span class="font-mono text-faint">{props.item?.endpoint || '/v1/chat/completions'}</span>
                </div>
                <div class="px-4 py-3 flex flex-wrap items-start justify-between gap-x-4 gap-y-1 min-w-0 break-words [overflow-wrap:anywhere]">
                  <span class="text-faint">{t('requestDetail.properties.client')}</span>
                  <span class="font-mono text-faint">{clientDisplayWithVersion(detail()?.client, detail()?.clientVersion, t)}</span>
                </div>
                {/* Only meaningful as an explanation of an unclassified client. */}
                {/* Only for the two unparsed buckets: the raw UA explains a
                    failure to name the client, and is noise beside a real name. */}
                <Show when={(detail()?.client === 'other' || detail()?.client === 'unknown') && detail()?.clientRaw}>
                  <div class="px-4 py-3 flex flex-wrap items-start justify-between gap-x-4 gap-y-1 min-w-0 break-words [overflow-wrap:anywhere]">
                    <span class="text-faint">{t('requestDetail.properties.clientRaw')}</span>
                    <span class="font-mono text-faint text-[11px]">{detail()!.clientRaw}</span>
                  </div>
                </Show>
                <div class="px-4 py-3 flex flex-wrap items-start justify-between gap-x-4 gap-y-1 min-w-0 break-words [overflow-wrap:anywhere]">
                  <span class="text-faint">{t('requestDetail.properties.timestamp')}</span>
                  <span class="font-mono text-faint">{props.item?.timestamp || '-'}</span>
                </div>
                <Show when={props.item?.connectionId}>
                  <div class="px-4 py-3 flex flex-wrap items-start justify-between gap-x-4 gap-y-1 min-w-0 break-words [overflow-wrap:anywhere]">
                    <span class="text-faint">{t('requestDetail.properties.connectionId')}</span>
                    <span class="font-mono text-faint">{props.item?.connectionId}</span>
                  </div>
                </Show>
              </div>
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
              <div class="min-w-0 p-4 rounded-xl bg-control/50 text-text border border-control-border/60 font-mono text-xs leading-relaxed overflow-auto max-h-80 select-text">
                <pre class="whitespace-pre-wrap break-words [overflow-wrap:anywhere]">{JSON.stringify(detail(), null, 2)}</pre>
              </div>
            </Show>
          </div>
    </Modal>
  )
}
