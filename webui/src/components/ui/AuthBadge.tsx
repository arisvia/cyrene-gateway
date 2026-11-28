import type { Component } from 'solid-js'
import { Badge } from 'cyrene-ui'

// 统一认证类型徽章 (AuthBadge: 统一 API Key 与 OAuth 标签视觉规范)
export const AuthBadge: Component<{ authType?: string; class?: string }> = props => {
  const norm = () => {
    const t = (props.authType || '').toLowerCase().trim()
    if (t === 'oauth') return 'OAuth'
    if (t === 'api-key') return 'API Key'
    if (t === 'access_token') return 'Access Token'
    if (t === 'none') return 'None'
    return props.authType || ''
  }
  return (
    <Badge tone="blue" class={`text-[10px] h-5 px-2 font-medium shrink-0 ${props.class ?? ''}`}>
      {norm()}
    </Badge>
  )
}
