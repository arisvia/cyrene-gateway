import { type Component, Show } from 'solid-js'
import { useI18n } from '@/i18n'
import { CodeBlock, CopyButton, Modal, useToast } from 'cyrene-ui'

export interface RawPayload {
  title: string
  request: unknown
  response: unknown
}

interface RawJsonModalProps {
  data: () => RawPayload | null
  onClose: () => void
}

/** 单轮请求/响应原始报文对照，数据由轮次卡片注入。 */
const RawJsonModal: Component<RawJsonModalProps> = props => {
  const { t } = useI18n()
  const toast = useToast()

  return (
  <Show when={props.data()}>
    {data => {
      const reqJson = () => JSON.stringify(data().request, null, 2)
      const resJson = () => JSON.stringify(data().response, null, 2)
      return (
      <Modal
        open={true}
        title={`${t('playground.rawJsonModalTitle')} - ${data().title}`}
        onClose={() => props.onClose()}
      >
        <div class="space-y-4">
          <div class="space-y-1.5">
            <div class="flex flex-wrap items-center justify-between gap-2 text-xs font-medium text-muted">
              <span>{t('playground.requestPayload')}</span>
              <CopyButton
                variant="ghost"
                size="sm"
                class="text-accent"
                text={reqJson()}
                label={t('playground.copyRequestJson')}
                onCopied={ok => {
                  if (ok) toast.success(t('toast.copySuccess', { label: t('playground.copyRequestJson') }))
                  else toast.info(reqJson())
                }}
              />
            </div>
            <CodeBlock copyable={false} wrap maxHeight="10rem" code={reqJson()} />
          </div>

          <div class="space-y-1.5">
            <div class="flex flex-wrap items-center justify-between gap-2 text-xs font-medium text-muted">
              <span>{t('playground.responsePayload')}</span>
              <CopyButton
                variant="ghost"
                size="sm"
                class="text-accent"
                text={resJson()}
                label={t('playground.copyResponseJson')}
                onCopied={ok => {
                  if (ok) toast.success(t('toast.copySuccess', { label: t('playground.copyResponseJson') }))
                  else toast.info(resJson())
                }}
              />
            </div>
            <CodeBlock copyable={false} wrap maxHeight="14rem" code={resJson()} />
          </div>
        </div>
      </Modal>
      )
    }}
  </Show>
  )
}

export default RawJsonModal
