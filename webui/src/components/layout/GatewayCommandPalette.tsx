import { createMemo, type Component, type JSX } from 'solid-js'
import { useNavigate } from '@solidjs/router'
import { useI18n, type I18nKey } from '@/i18n'
import { useGatewayStore } from '@/stores/gateway'
import { ProviderAvatar } from '@/components/ui'
import {
  CommandPalette,
  type CommandItem,
  useThemeStore,
  IconHome,
  IconServer,
  IconPlayground,
  IconLayers,
  IconActivity,
  IconClock,
  IconImage,
  IconGlobe,
  IconFileText,
  IconSettings,
  IconSun,
  IconMoon,
} from 'cyrene-ui'

export interface NavItemConfig {
  href: string
  labelKey: I18nKey
  end?: boolean
  icon: () => JSX.Element
  keywords: string[]
}

export interface NavGroupConfig {
  groupKey: I18nKey
  items: NavItemConfig[]
}

/** Shared sidebar and command palette navigation definitions. */
export const NAV_GROUPS: NavGroupConfig[] = [
  {
    groupKey: 'nav.groupAccess',
    items: [
      { href: '/', labelKey: 'nav.home', end: true, icon: () => <IconHome class="w-4 h-4 shrink-0" />, keywords: ['home', 'dashboard', 'keys', 'endpoint', '首页', '控制台', '密钥'] },
      { href: '/providers', labelKey: 'nav.providers', icon: () => <IconServer class="w-4 h-4 shrink-0" />, keywords: ['provider', 'oauth', 'api', '提供商'] },
      { href: '/playground', labelKey: 'nav.playground', icon: () => <IconPlayground class="w-4 h-4 shrink-0" />, keywords: ['playground', 'chat', 'test', 'compare', '演练场'] },
      { href: '/combos', labelKey: 'nav.combos', icon: () => <IconLayers class="w-4 h-4 shrink-0" />, keywords: ['combo', 'fallback', 'round-robin', '组合'] },
      { href: '/usage', labelKey: 'nav.usage', icon: () => <IconActivity class="w-4 h-4 shrink-0" />, keywords: ['usage', 'analytics', 'stats', 'token', '用量'] },
      { href: '/quota', labelKey: 'nav.quota', icon: () => <IconClock class="w-4 h-4 shrink-0" />, keywords: ['quota', 'limit', '配额'] },
    ],
  },
  {
    groupKey: 'nav.groupSystem',
    items: [
      { href: '/media', labelKey: 'nav.media', icon: () => <IconImage class="w-4 h-4 shrink-0" />, keywords: ['media', 'image', 'tts', 'stt', 'video', 'embeddings', '媒体'] },
      { href: '/proxy-pools', labelKey: 'nav.proxies', icon: () => <IconGlobe class="w-4 h-4 shrink-0" />, keywords: ['proxy', 'network', '代理'] },
      { href: '/logs', labelKey: 'nav.logs', icon: () => <IconFileText class="w-4 h-4 shrink-0" />, keywords: ['logs', 'stream', '日志'] },
    ],
  },
]

interface GatewayCommandPaletteProps {
  open: boolean
  enableShortcut: boolean
  onOpen: () => void
  onClose: () => void
}

/** Global Ctrl/Cmd+K command palette for navigation, provider connections, and UI actions. */
export const GatewayCommandPalette: Component<GatewayCommandPaletteProps> = props => {
  const navigate = useNavigate()
  const store = useGatewayStore()
  const theme = useThemeStore()
  const { locale, toggleLocale, t } = useI18n()

  const items = createMemo<CommandItem[]>(() => {
    const navGroup = t('cmd.groupNavigation')
    const navItems: CommandItem[] = [
      ...NAV_GROUPS.flatMap(g =>
        g.items.map(item => ({
          id: `nav:${item.href}`,
          label: t(item.labelKey),
          group: navGroup,
          icon: item.icon(),
          keywords: item.keywords,
          onSelect: () => navigate(item.href),
        })),
      ),
      {
        id: 'nav:/settings',
        label: t('nav.settings'),
        group: navGroup,
        icon: <IconSettings class="w-4 h-4 shrink-0" />,
        keywords: ['settings', 'config', 'rtk', 'cache', 'theme', 'backup', '设置'],
        onSelect: () => navigate('/settings'),
      },
    ]

    const providerGroup = t('cmd.groupProviders')
    const providerItems: CommandItem[] = store.providers().map(p => ({
      id: `provider:${p.id}`,
      label: p.name || p.provider,
      description: p.name && p.name !== p.provider ? p.provider : undefined,
      group: providerGroup,
      icon: <ProviderAvatar provider={p.provider} size="sm" />,
      keywords: [p.provider, p.name || '', p.authType || ''],
      onSelect: () => navigate(`/providers/${p.id}`),
    }))

    const actionGroup = t('cmd.groupActions')
    const isLight = theme.mode() === 'light'
    const actionItems: CommandItem[] = [
      {
        id: 'action:theme',
        label: isLight ? t('sidebar.switchToDark') : t('sidebar.switchToLight'),
        group: actionGroup,
        icon: isLight ? <IconMoon size={15} /> : <IconSun size={15} />,
        keywords: ['theme', 'dark', 'light', '主题', '暗色', '亮色'],
        onSelect: () => theme.toggleMode(),
      },
      {
        id: 'action:locale',
        label: locale() === 'zh-CN' ? t('sidebar.switchToEnglish') : t('sidebar.switchToChinese'),
        group: actionGroup,
        icon: <IconGlobe size={15} />,
        keywords: ['language', 'locale', 'zh', 'en', '语言', '中文', '英文'],
        onSelect: () => toggleLocale(),
      },
    ]

    return [...navItems, ...providerItems, ...actionItems]
  })

  return (
    <CommandPalette
      open={props.open && props.enableShortcut}
      enableShortcut={props.enableShortcut}
      onOpen={props.onOpen}
      onClose={props.onClose}
      placeholder={t('cmd.placeholder')}
      emptyMessage={t('cmd.empty')}
      items={items()}
    />
  )
}
