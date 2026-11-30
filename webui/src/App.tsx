import { type Component, type JSX, Show, createSignal, onMount, createEffect, lazy, Suspense } from 'solid-js'
import { HashRouter, Route, A, useLocation } from '@solidjs/router'
import { useGatewayStore } from './stores/gateway'
import { useBackgroundStore } from './stores/background'
import { ThemeToggle, LanguageToggle } from './components/layout/Sidebar'
import { GatewayCommandPalette, NAV_GROUPS } from './components/layout/GatewayCommandPalette'
import { useI18n } from './i18n'
import { AppShell, type AppShellNavItem, Toaster, ModalHost, Skeleton, Button, IconButton, Kbd, BackToTop, IconLogout, IconSearch } from 'cyrene-ui'
import { CyreneLogo } from './components/ui'
import { LoginModal } from './components/layout/LoginModal'
import Home from './pages/Home'
const Providers = lazy(() => import('./pages/Providers'))
const ProviderDetail = lazy(() => import('./pages/ProviderDetail'))
const Combos = lazy(() => import('./pages/Combos'))
const Usage = lazy(() => import('./pages/Usage'))
const Quota = lazy(() => import('./pages/Quota'))
const Media = lazy(() => import('./pages/Media'))
const LogsPage = lazy(() => import('./pages/Logs'))
const ProxyPools = lazy(() => import('./pages/ProxyPools'))
const Settings = lazy(() => import('./pages/Settings'))
const Playground = lazy(() => import('./pages/Playground'))

const App: Component = () => {
  const store = useGatewayStore()
  const bgStore = useBackgroundStore()
  const { t } = useI18n()
  const [cmdOpen, setCmdOpen] = createSignal(false)
  const isMac = typeof navigator !== 'undefined' && /Mac|iPhone|iPad/.test(navigator.platform)
  onMount(() => {
    store.loadCore()
    bgStore.init()
  })

  // 布局作为 root 传入 Router：这样侧栏/头部里的 <A> 处于路由上下文内
  const Layout: Component<{ children?: JSX.Element }> = props => {
    const location = useLocation()
    const cmdEnabled = () => !store.requireLogin() || store.authenticated()
    const pageTitle = () => {
      const titles = {
        providers: 'nav.providers', playground: 'nav.playground', combos: 'nav.combos',
        usage: 'nav.usage', quota: 'nav.quota', media: 'nav.media',
        'proxy-pools': 'nav.proxies', logs: 'nav.logs', settings: 'nav.settings',
      } as const
      const route = location.pathname.split('/')[1] as keyof typeof titles
      return t(titles[route] ?? 'nav.home')
    }

    createEffect(() => {
      location.pathname
      window.scrollTo(0, 0)
      setCmdOpen(false)
    })

    createEffect(() => {
      if (!cmdEnabled()) setCmdOpen(false)
    })

    const navItems = (): AppShellNavItem[] =>
      NAV_GROUPS.flatMap(g =>
        g.items.map(item => ({
          id: item.href,
          label: t(item.labelKey),
          icon: <item.icon />,
          href: item.href,
          group: t(g.groupKey),
          active: item.end
            ? location.pathname === item.href
            : location.pathname === item.href || location.pathname.startsWith(`${item.href}/`),
        })),
      )

    const Brand = () => (
      <div class="flex items-center gap-3 min-w-0">
        <CyreneLogo class="w-8 h-8 shrink-0" />
        <div class="min-w-0">
          <div class="text-sm font-bold leading-tight truncate text-foreground">Cyrene Gateway</div>
        </div>
      </div>
    )

    const WallpaperLayer = () => (
      <div class="w-full h-full overflow-hidden bg-bg">
        {/* 1. LQIP 极速微缩占位层：0ms 同步直出，平滑模糊铺满，消灭加载跳白 */}
        <Show when={bgStore.config().thumbnail}>
          <img
            src={bgStore.config().thumbnail}
            alt=""
            aria-hidden="true"
            class="absolute inset-0 w-full h-full object-cover transition-opacity duration-700 ease-out"
            style={{
              filter: `blur(${Math.max(16, (bgStore.config().blur ?? 0) + 12)}px)`,
              opacity: (bgStore.config().opacity ?? 1) * 0.95,
              transform: 'scale(1.08)',
            }}
          />
        </Show>
        {/* 2. 高清全量壁纸层：从 IndexedDB 异步就绪后 500ms 丝滑淡入无缝替换 */}
        <Show when={bgStore.imageData()}>
          <img
            src={bgStore.imageData()}
            alt=""
            referrerpolicy="no-referrer"
            class="absolute inset-0 w-full h-full object-cover transition-all duration-500 ease-out"
            style={{
              filter: bgStore.config().blur ? `blur(${bgStore.config().blur}px)` : undefined,
              opacity: bgStore.config().opacity ?? 1,
              transform: bgStore.config().blur ? 'scale(1.05)' : undefined,
            }}
          />
        </Show>
      </div>
    )

    const TopBar = () => (
      <>
        <div class="mr-auto hidden md:flex items-center gap-2 text-xs text-muted min-w-0">
          <span class="truncate font-medium">{pageTitle()}</span>
          <span class="text-faint hidden lg:inline" aria-hidden="true">/</span>
          <span class="text-faint hidden lg:inline">{t('nav.tagline')}</span>
        </div>
        <Show when={cmdEnabled()}>
          <Button
            size="sm"
            variant="secondary"
            onClick={() => setCmdOpen(true)}
            aria-label={t('cmd.triggerLabel')}
            title={t('cmd.triggerLabel')}
            class="gap-1.5 text-muted hover:text-foreground px-2.5!"
          >
            <IconSearch size={13} />
            <span class="hidden sm:inline text-xs">{t('cmd.triggerText')}</span>
            <Kbd class="hidden md:inline-flex">{isMac ? '⌘K' : 'Ctrl K'}</Kbd>
          </Button>
        </Show>
        <div class="flex items-center gap-2 text-xs">
          <span class="w-1.5 h-1.5 rounded-full bg-success" />
          <span class="font-medium text-text tabular-nums">{store.activeConnections()}</span>
          <span class="text-muted hidden sm:inline">{t('common.activeConns')}</span>
        </div>
        <Show when={store.requireLogin() && store.authenticated()}>
          <IconButton
            onClick={() => store.logout()}
            title={t('login.logout')}
            aria-label={t('login.logout')}
            class="hover:text-danger"
          >
            <IconLogout size={15} />
          </IconButton>
        </Show>
      </>
    )

    return (
      <div class="selection:bg-accent/25">
        <Toaster />
        <ModalHost />
        <AppShell
          breakpoint="md"
          ambient
          stickyTopBar
          collapseStorageKey="cyrene-sidebar-collapsed"
          scrollStorageKey="cyrene-shell-scroll"
          transparent={bgStore.hasCustomBg()}
          backgroundLayer={bgStore.hasCustomBg() ? <WallpaperLayer /> : undefined}
          brand={<Brand />}
          collapsedBrand={<CyreneLogo class="w-8 h-8 shrink-0" />}
          nav={navItems()}
          renderNavLink={ctx => (
            <A
              href={ctx.item.href!}
              end={ctx.item.href === '/'}
              aria-current={ctx.item.active ? 'page' : undefined}
              onClick={ctx.onClick}
              class={ctx.class}
            >
              {ctx.children}
            </A>
          )}
          sidebarFooter={
            <div class="w-full flex items-center justify-between gap-1">
              <ThemeToggle />
              <LanguageToggle />
            </div>
          }
          topBar={<TopBar />}
          topBarClass="h-13 px-3 sm:px-4 mb-6"
          contentClass="max-w-7xl w-full mx-auto px-4 lg:px-8 pt-3 pb-6 lg:pb-8"
        >
          <Suspense fallback={
            <div class="space-y-5" role="status" aria-label={t('common.loading')} aria-busy="true">
              <Skeleton class="h-7 w-40" />
              <Skeleton class="h-48 w-full" />
            </div>
          }>
            {props.children}
          </Suspense>
          <BackToTop />
        </AppShell>

        <GatewayCommandPalette
          open={cmdOpen()}
          enableShortcut={cmdEnabled()}
          onOpen={() => setCmdOpen(true)}
          onClose={() => setCmdOpen(false)}
        />

        {/* 登录认证拦截弹窗 */}
        <Show when={store.authChecked() && store.requireLogin() && !store.authenticated()}>
          <LoginModal />
        </Show>
      </div>
    )
  }

  return (
    <HashRouter root={Layout}>
      <Route path="/" component={Home} />
      <Route path="/providers" component={Providers} />
      <Route path="/providers/:id" component={ProviderDetail} />
      <Route path="/playground" component={Playground} />
      <Route path="/combos" component={Combos} />
      <Route path="/usage" component={Usage} />
      <Route path="/quota" component={Quota} />
      <Route path="/media" component={Media} />
      <Route path="/proxy-pools" component={ProxyPools} />
      <Route path="/logs" component={LogsPage} />
      <Route path="/settings" component={Settings} />
      <Route path="*" component={Home} />
    </HashRouter>
  )
}

export default App
