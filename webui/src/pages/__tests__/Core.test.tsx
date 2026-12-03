import { describe, it, expect, vi, afterEach } from 'vitest'
import type { Component } from 'solid-js'
import { render, cleanup, fireEvent, waitFor } from '@solidjs/testing-library'
import { MemoryRouter, Route } from '@solidjs/router'
import { useGatewayStore } from '@/stores/gateway'
import Combos from '@/pages/Combos'
import Usage from '@/pages/Usage'
import Settings from '@/pages/Settings'
import { AsyncState } from 'cyrene-ui'
import { createSignal } from 'solid-js'


vi.mock('@/lib/api', () => ({
  api: vi.fn(), apiPost: vi.fn(), apiPut: vi.fn(), apiPatch: vi.fn(), apiDelete: vi.fn(), setOnUnauthorized: vi.fn(),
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

import { api, apiPatch } from '@/lib/api'

const tick = () => new Promise(r => setTimeout(r, 30))

function mount(Comp: Component) {
  return render(() => (
    <MemoryRouter>
      <Route path="/" component={Comp} />
    </MemoryRouter>
  ))
}

describe('AsyncState', () => {
  afterEach(() => cleanup())

  it('区分加载、失败和已加载为空，并在刷新失败时保留缓存内容', () => {
    const [ready, setReady] = createSignal(false)
    const [error, setError] = createSignal(false)
    const retry = vi.fn()
    const view = render(() => <AsyncState ready={ready()} error={error()} onRetry={retry} fallback={<span>pending</span>}><span>loaded</span></AsyncState>)
    expect(view.getByRole('status').getAttribute('aria-busy')).toBe('true')
    expect(view.queryByText('loaded')).toBeNull()
    setError(true)
    expect(view.queryByRole('status')).toBeNull()
    fireEvent.click(view.getByText('重试'))
    expect(retry).toHaveBeenCalledOnce()
    setError(false)
    setReady(true)
    expect(view.getByText('loaded')).toBeTruthy()
    expect(view.queryByText('pending')).toBeNull()
    setError(true)
    expect(view.getByText('loaded')).toBeTruthy()
    expect(view.getByText('加载失败')).toBeTruthy()
  })
})

describe('Combos 页', () => {
  afterEach(() => cleanup())

  it('空状态显示引导', async () => {
    vi.mocked(api).mockResolvedValue(null)
    await useGatewayStore().loadCore()
    mount(Combos)
    await tick()
    expect(document.body.textContent).toContain('模型组合')
    expect(document.body.textContent).toContain('暂无模型编排组合')
  })

  it('渲染已有组合及其模型与策略', async () => {
    vi.mocked(api).mockImplementation((path: string) => {
      if (path === '/api/combos') {
        return Promise.resolve([
          { id: 'c1', name: 'fast-coding', kind: 'fallback', models: ['anthropic/*', 'openai/*'] },
        ])
      }
      return Promise.resolve({ data: [] })
    })
    await useGatewayStore().loadCore()
    mount(Combos)
    await tick()
    const text = document.body.textContent || ''
    expect(text).toContain('fast-coding')
    expect(text).toContain('故障回退')
    expect(text).toContain('2 个模型')
    expect(text).toContain('anthropic/*')
  })
})

describe('Usage 页', () => {
  afterEach(() => { cleanup(); vi.unstubAllGlobals() })

  it('渲染 KPI 与图表', async () => {
    vi.stubGlobal('EventSource', class extends EventTarget { close() {} })
    vi.mocked(api).mockImplementation((path: string) => {
      if (path.includes('/api/usage/stats')) {
        return Promise.resolve({
          totalRequests: 1234, totalPromptTokens: 50000, totalCompletionTokens: 20000,
          totalCost: 1.5, totalRequestsLifetime: 9999,
          byProvider: { anthropic: { requests: 100, promptTokens: 1, completionTokens: 1 } },
        })
      }
      if (path.includes('/api/usage/chart')) {
        return Promise.resolve([
          { label: 'Mon', tokens: 100 }, { label: 'Tue', tokens: 300 },
        ])
      }
      if (path.includes('/api/usage/request-details')) {
        return Promise.resolve({
          details: [{ timestamp: new Date().toISOString(), model: 'claude-x', status: 'ok', promptTokens: 10, completionTokens: 20, latencyMs: 120 }],
          pagination: { page: 1, pageSize: 20, totalItems: 1, totalPages: 1, hasNext: false, hasPrev: false },
        })
      }
      return Promise.resolve(null)
    })
    await useGatewayStore().loadUsage('7d')
    await useGatewayStore().loadRequestDetails(1, 20)
    mount(Usage)
    await tick()
    let text = document.body.textContent || ''
    expect(text).toContain('用量统计')
    expect(text).toContain('总请求')
    expect(text).toContain('估算成本')
    expect(text).toContain('Token 趋势')
    expect(text).toContain('请求明细')
    // 切换到详情 Tab
    const detailsBtn = document.querySelectorAll('button')
    for (const btn of detailsBtn) {
      if (btn.textContent?.includes('请求明细')) {
        btn.click()
        break
      }
    }
    await tick()
    text = document.body.textContent || ''
    expect(text).toContain('claude-x')
  })
})

describe('Settings 页', () => {
  afterEach(() => cleanup())

  it('首次设置加载失败可重试，加载完成前不展示可编辑的默认表单', async () => {
    const settings = Promise.withResolvers<Record<string, unknown>>()
    vi.mocked(api).mockImplementation(path => path === '/api/settings' ? settings.promise : Promise.resolve(null))
    mount(Settings)
    expect(document.querySelector('[role="status"][aria-busy="true"]')).toBeTruthy()
    expect(document.querySelector('button[role="switch"]')).toBeNull()

    settings.reject(new Error('offline'))
    await waitFor(() => expect(document.body.textContent).toContain('加载失败'))
    expect(document.querySelector('[role="status"][aria-busy="true"]')).toBeNull()
    const retry = Array.from(document.querySelectorAll('button')).find(b => b.textContent === '重试')!
    vi.mocked(api).mockResolvedValue({ hasPassword: true, apiKeyRpm: 42 })
    fireEvent.click(retry)
    await waitFor(() => expect(document.querySelector<HTMLInputElement>('input[type="number"]')?.value).toBe('42'))
    expect(document.body.textContent).not.toContain('加载失败')
  })

  it('渲染全部设置项含访问控制、响应精确缓存与令牌节省引擎', async () => {
    vi.mocked(api).mockImplementation((path: string) => {
      if (path === '/api/settings') {
        return Promise.resolve({
          requireLogin: false, requireApiKey: true, apiKeyRpm: 5,
          comboStrategy: 'fallback', rtkEnabled: true, cavemanEnabled: true, cavemanLevel: 'lite',
          ponytailEnabled: true, ponytailLevel: 'lite', loopGuardEnabled: true,
          responseCacheEnabled: true, responseCacheTTL: 3600, responseCacheAll: false,
          tokenSaverExclude: ['deepseek'],
        })
      }
      if (path === '/api/cache/stats') {
        return Promise.resolve({
          hits: 42, misses: 8, hitRate: 0.84, entries: 50, maxEntries: 1000, bytesUsed: 102400, tokensSaved: 12500,
        })
      }
      return Promise.resolve(null)
    })
    await useGatewayStore().loadSettings()
    mount(Settings)
    await tick()

    const text = document.body.textContent || ''
    expect(text).toContain('访问控制')
    expect(text).toContain('多账号调度策略')
    expect(text).toContain('Cache 命中 / 省钱优先')
    expect(text).toContain('额度均衡消耗')
    expect(text).toContain('要求 API Key')
    expect(text).toContain('API Key 速率限制')
    expect(text).toContain('响应精确缓存')
    expect(text).toContain('缓存命中率')
    expect(text).toContain('84.0%')
    expect(text).toContain('累计节省 Token')
    expect(text).toContain('12,500')
    expect(text).toContain('令牌节省引擎')
    expect(text).toContain('RTK 压缩')
    expect(text).toContain('深度截断 (aggressive)')
    expect(text).toContain('Caveman 极简表达')
    expect(text).toContain('Ponytail 极简代码')
    expect(text).toContain('循环守卫')
    expect(text).toContain('默认开启')
    const loopGuardSwitch = document.querySelector('[role="switch"][aria-label="循环守卫"]')
    expect(loopGuardSwitch?.getAttribute('aria-checked')).toBe('true')
    expect(text).toContain('排除提供商名单')
    expect(text).toContain('deepseek')
    expect(text).toContain('+ qoder-cn')
    expect(text).toContain('+ codebuddy-cn')
    expect(text).toContain('+ antigravity')
    expect(text).toContain('+ grok-cli')
    expect(text).not.toContain('+ deepseek')
    expect(text).not.toContain('+ openai')
    expect(text).toContain('全部已保存')
    for (const input of document.querySelectorAll('input[type="password"]')) {
      expect(input.parentElement?.classList.contains('grid')).toBe(true)
      expect(input.classList.contains('flex-1')).toBe(false)
      expect(input.classList.contains('min-h-9')).toBe(true)
    }
    const excludeTagInput = document.querySelector('input[placeholder*="qoder-cn"]')
    expect(excludeTagInput?.parentElement?.classList.contains('ui-field')).toBe(true)
  })

  it('RTK 启用时显示压缩级别选择并在切换为无损清理时自动保存', async () => {
    vi.mocked(api).mockImplementation((path: string) => {
      if (path === '/api/settings') {
        return Promise.resolve({
          requireLogin: false, requireApiKey: true, apiKeyRpm: 5,
          rtkEnabled: true, rtkLevel: 'aggressive',
          tokenSaverExclude: [],
        })
      }
      return Promise.resolve(null)
    })
    vi.mocked(apiPatch).mockResolvedValue(null as never)
    await useGatewayStore().loadSettings()
    mount(Settings)
    await tick()

    const rtkTrigger = Array.from(document.body.querySelectorAll('button')).find(
      b => b.textContent?.includes('深度截断 (aggressive)'),
    ) as HTMLButtonElement | undefined
    expect(rtkTrigger).toBeTruthy()
    rtkTrigger!.click()
    await tick()

    const optionTexts = Array.from(document.body.querySelectorAll('[role="option"]')).map(el => el.textContent?.trim())
    expect(optionTexts).toEqual(expect.arrayContaining([
      '仅无损清理 (lossless)',
      '温和截断 (balanced)',
      '深度截断 (aggressive)',
    ]))

    const losslessOpt = Array.from(document.body.querySelectorAll('[role="option"]')).find(
      el => el.textContent?.includes('仅无损清理 (lossless)'),
    ) as HTMLButtonElement | undefined
    expect(losslessOpt).toBeTruthy()
    losslessOpt!.click()
    await tick()

    expect(vi.mocked(apiPatch)).toHaveBeenCalledWith('/api/settings', { rtkLevel: 'lossless' })
  })

  it('未知 rtkLevel 时默认展示 aggressive 且排除名单大小写不敏感去重', async () => {
    let currentSettings = {
      requireLogin: false, requireApiKey: true, apiKeyRpm: 5,
      rtkEnabled: true, rtkLevel: 'legacy-unknown',
      tokenSaverExclude: ['deepseek'],
    }
    vi.mocked(api).mockImplementation((path: string) => {
      if (path === '/api/settings') return Promise.resolve(currentSettings)
      return Promise.resolve(null)
    })
    vi.mocked(apiPatch).mockImplementation((_path: string, body?: unknown) => {
      if (body && typeof body === 'object') {
        currentSettings = { ...currentSettings, ...body }
      }
      return Promise.resolve(null as never)
    })
    mount(Settings)
    await tick()

    expect(document.body.textContent).toContain('深度截断 (aggressive)')

    const patchCallsBefore = vi.mocked(apiPatch).mock.calls.length
    const input = document.body.querySelector('input[placeholder*="qoder-cn"]') as HTMLInputElement
    input.value = 'DeepSeek'
    input.dispatchEvent(new Event('input', { bubbles: true }))
    fireEvent.keyDown(input, { key: 'Enter' })
    await tick()

    expect(vi.mocked(apiPatch).mock.calls.length).toBe(patchCallsBefore)
    const chips = Array.from(document.body.querySelectorAll('span.font-mono > span')).map(el => el.textContent?.trim())
    expect(chips).toEqual(['deepseek'])
  })

  it('支持在设置页中交互式添加与移除排除提供商并即时自动保存', async () => {
    let currentSettings = {
      requireLogin: false, requireApiKey: true, apiKeyRpm: 5,
      rtkEnabled: true,
      tokenSaverExclude: ['deepseek'],
    }
    vi.mocked(api).mockImplementation((path: string) => {
      if (path === '/api/settings') {
        return Promise.resolve(currentSettings)
      }
      return Promise.resolve(null)
    })
    vi.mocked(apiPatch).mockImplementation((path: string, body?: unknown) => {
      if (path === '/api/settings' && body && typeof body === 'object') {
        currentSettings = { ...currentSettings, ...body }
      }
      return Promise.resolve(null as never)
    })
    mount(Settings)
    await tick()

    expect(document.body.textContent).toContain('deepseek')
    expect(document.body.textContent).toContain('全部已保存')

    // 输入并按 Enter 添加 ollama
    const input = document.body.querySelector('input[placeholder*="qoder-cn"]') as HTMLInputElement
    expect(input).toBeTruthy()
    input.value = 'ollama'
    input.dispatchEvent(new Event('input', { bubbles: true }))
    fireEvent.keyDown(input, { key: 'Enter' })
    await tick()

    expect(document.body.textContent).toContain('ollama')

    // 点击移除 deepseek
    const deepseekRemoveBtn = document.body.querySelector('button[aria-label="清除 deepseek"]') as HTMLButtonElement | null
    expect(deepseekRemoveBtn).toBeTruthy()
    deepseekRemoveBtn!.click()
    await tick()

    // deepseek chip 已被移除
    const chips = Array.from(document.body.querySelectorAll('span.font-mono > span')).map(el => el.textContent?.trim())
    expect(chips).toContain('ollama')
    expect(chips).not.toContain('deepseek')
  })

  it('设置项即时自动保存并在表单刷新后展示最新值', async () => {
    vi.mocked(api).mockResolvedValue({ hasPassword: true, apiKeyRpm: 5 })
    const store = useGatewayStore()
    await store.loadSettings()
    mount(Settings)
    const rpm = document.querySelector<HTMLInputElement>('input[type="number"]')!
    expect(rpm.value).toBe('5')
    expect(document.body.textContent).toContain('全部已保存')
  })

  it('未编辑的缓存表单在后台刷新后显示最新设置', async () => {
    vi.mocked(api).mockResolvedValue({ hasPassword: true, apiKeyRpm: 5 })
    const store = useGatewayStore()
    await store.loadSettings()
    const refresh = Promise.withResolvers<Record<string, unknown>>()
    vi.mocked(api).mockImplementation(path => path === '/api/settings' ? refresh.promise : Promise.resolve(null))
    mount(Settings)
    const rpm = document.querySelector<HTMLInputElement>('input[type="number"]')!
    expect(rpm.value).toBe('5')
    refresh.resolve({ hasPassword: true, apiKeyRpm: 10 })
    await waitFor(() => expect(rpm.value).toBe('10'))
    expect(document.body.textContent).toContain('全部已保存')
  })

  it('未设置密码时禁用要求登录开关以防锁死，并给出警示文案', async () => {
    vi.mocked(api).mockImplementation((path: string) => {
      if (path === '/api/settings') {
        return Promise.resolve({
          hasPassword: false,
          requireLogin: false,
        })
      }
      return Promise.resolve(null)
    })
    await useGatewayStore().loadSettings()
    mount(Settings)
    await tick()

    const text = document.body.textContent || ''
    expect(text).toContain('未初始化密码')
    expect(text).toContain('请先在下方设置管理密码再开启要求登录')
    const requireLoginToggle = document.body.querySelector('button[role="switch"][disabled]') as HTMLButtonElement
    expect(requireLoginToggle).toBeTruthy()
    expect(requireLoginToggle.disabled).toBe(true)
  })

  it('支持在多账号调度策略卡片切换均衡消耗模式并自动保存', async () => {
    vi.mocked(api).mockImplementation((path: string) => {
      if (path === '/api/settings') {
        return Promise.resolve({
          requireLogin: false, requireApiKey: false, accountRoutingStrategy: 'affinity',
        })
      }
      return Promise.resolve(null)
    })
    vi.mocked(apiPatch).mockResolvedValue(null as never)
    await useGatewayStore().loadSettings()
    mount(Settings)
    await tick()

    expect(document.body.textContent).toContain('省钱 · Cache 优先')
    const balancedBtn = Array.from(document.body.querySelectorAll('button')).find(
      b => b.textContent?.includes('额度均衡消耗'),
    ) as HTMLButtonElement | undefined
    expect(balancedBtn).toBeTruthy()
    balancedBtn!.click()
    await tick()

    expect(vi.mocked(apiPatch)).toHaveBeenCalledWith('/api/settings', { accountRoutingStrategy: 'balanced' })
  })
})
