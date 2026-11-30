import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, cleanup, fireEvent } from '@solidjs/testing-library'
import App from '@/App'
import { api } from '@/lib/api'
import { resetGatewayStoreForTesting } from '@/stores/gateway'

vi.mock('@/lib/api', () => ({
  api: vi.fn(() => Promise.resolve(null)),
  apiPost: vi.fn(() => Promise.resolve(null)),
  apiPut: vi.fn(() => Promise.resolve(null)),
  apiPatch: vi.fn(() => Promise.resolve(null)),
  apiDelete: vi.fn(() => Promise.resolve(null)),
  setOnUnauthorized: vi.fn(),
 }))
const mockToast = vi.hoisted(() => ({
  toasts: () => [],
  success: vi.fn(),
  error: vi.fn(),
  warning: vi.fn(),
  info: vi.fn(),
  dismiss: vi.fn(),
  clear: vi.fn(),
}))
vi.mock('cyrene-ui', async importOriginal => {
  const actual = await importOriginal<typeof import('cyrene-ui')>()
  return {
    ...actual,
    toast: mockToast,
    useToast: () => mockToast,
  }
})

// 回归：此前侧栏 <A> 位于 <Route> 之外 → 整页抛错白屏
describe('App 根组件（白屏回归与快捷命令面板）', () => {
  afterEach(() => {
    cleanup()
    resetGatewayStoreForTesting()
    if (typeof window !== 'undefined') window.location.hash = ''
    vi.mocked(api).mockReset()
  })

  it('应用能完整挂载且侧栏 <A> 不抛路由错误', async () => {
    vi.mocked(api).mockResolvedValue(null)
    const errors: string[] = []
    const origError = console.error
    console.error = (...args: unknown[]) => { errors.push(args.map(String).join(' ')); origError(...args) }

    let container: HTMLElement | undefined
    expect(() => { container = render(() => <App />).container }).not.toThrow()
    await new Promise(r => setTimeout(r, 60))

    console.error = origError

    const text = document.body.textContent || ''
    // 未抛 "can be only used inside a Route"
    expect(errors.join(' ')).not.toContain('inside a Route')
    // 侧栏真实渲染
    expect(text).toContain('Cyrene Gateway')
    expect(text).toContain('提供商')
    expect(text).toContain('用量')
    expect(document.body.querySelector('a[href*="settings"]')).toBeTruthy()
    expect(text).toContain('运行中')
    expect(container).toBeTruthy()
  })

  it('Ctrl+K 打开全局命令面板并支持筛选跳转', async () => {
    vi.mocked(api).mockImplementation((path: string) => {
      if (path === '/api/auth/status') return Promise.resolve({ requireLogin: false, authenticated: true })
      if (path === '/api/providers') {
        return Promise.resolve([
          { id: 'conn-1', provider: 'anthropic', name: 'Claude Team', isActive: true, priority: 1, authType: 'api-key' },
        ])
      }
      return Promise.resolve(null)
    })

    render(() => <App />)
    await new Promise(r => setTimeout(r, 60))

    fireEvent.keyDown(window, { key: 'k', ctrlKey: true })
    await new Promise(r => setTimeout(r, 20))

    const text = document.body.textContent || ''
    expect(text).toContain('页面导航')
    expect(text).toContain('已接入提供商')
    expect(text).toContain('Claude Team')
    expect(text).toContain('快捷操作')

    const input = document.body.querySelector('input[aria-label="搜索页面、已配置连接或快捷操作..."]') as HTMLInputElement
    expect(input).toBeTruthy()
    input.value = '用量'
    fireEvent.input(input)
    await new Promise(r => setTimeout(r, 20))

    fireEvent.keyDown(window, { key: 'Enter' })
    await new Promise(r => setTimeout(r, 40))
    expect(window.location.hash).toBe('#/usage')
  })

  it('未登录认证锁定时禁用命令面板入口与快捷键', async () => {
    vi.mocked(api).mockImplementation((path: string) => {
      if (path === '/api/auth/status') return Promise.resolve({ requireLogin: true, authenticated: false })
      return Promise.resolve(null)
    })

    render(() => <App />)
    await new Promise(r => setTimeout(r, 60))

    expect(document.body.querySelector('button[aria-label="打开快捷命令面板"]')).toBeNull()
    fireEvent.keyDown(window, { key: 'k', ctrlKey: true })
    await new Promise(r => setTimeout(r, 20))

    expect(document.body.querySelector('input[aria-label="搜索页面、已配置连接或快捷操作..."]')).toBeNull()
  })
})
