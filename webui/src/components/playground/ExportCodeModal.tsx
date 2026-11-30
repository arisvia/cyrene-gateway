import { type Component, createSignal } from 'solid-js'
import { useI18n } from '@/i18n'
import type { ProtocolOption } from '@/stores/playground'
import type { CodeLang } from '@/lib/playgroundRequest'
import { Badge, CodeBlock, CopyButton, Modal, Segmented, useToast } from 'cyrene-ui'

interface ExportCodeModalProps {
  open: () => boolean
  onClose: () => void
  activeMeta: () => ProtocolOption
  snippet: (lang: CodeLang) => string
}

/** 客户端调用代码导出弹窗：语言选择与复制态只属于这里，不占页面信号。 */
const ExportCodeModal: Component<ExportCodeModalProps> = props => {
  const { t } = useI18n()
  const toast = useToast()
  const [lang, setLang] = createSignal<CodeLang>('curl')

  return (
  <Modal
    open={props.open()}
    title={t('playground.exportCodeModalTitle')}
    onClose={() => props.onClose()}
  >
    <div class="space-y-4">
      <div class="flex items-center justify-between gap-2 flex-wrap">
        <div class="flex flex-wrap items-center gap-2 min-w-0">
          <Segmented
            value={lang()}
            onChange={l => setLang(l as 'curl' | 'python' | 'node')}
            options={[
              { value: 'curl', label: 'cURL' },
              { value: 'python', label: 'Python' },
              { value: 'node', label: 'Node.js / TS' },
            ]}
            size="sm"
          />
          <Badge tone={props.activeMeta().badgeTone} class="text-xs font-mono px-2 py-0.5 uppercase">
            {props.activeMeta().shortLabel}
          </Badge>
        </div>
        <CopyButton
          variant="primary"
          size="sm"
          text={props.snippet(lang())}
          label={t('playground.copyCode')}
          copiedLabel={t('common.copied')}
          onCopied={ok => {
            if (ok) toast.success(t('toast.copySuccess', { label: t('playground.copyClientCode') }))
            else toast.info(props.snippet(lang()))
          }}
        />
      </div>

      <CodeBlock
        copyable={false}
        language={lang() === 'node' ? 'javascript' : lang()}
        maxHeight="min(24rem, 60dvh)"
        code={props.snippet(lang())}
      />
    </div>
  </Modal>
  )
}

export default ExportCodeModal
