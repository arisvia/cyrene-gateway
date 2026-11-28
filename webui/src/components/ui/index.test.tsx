import { afterEach, describe, expect, it } from 'vitest'
import { cleanup, render } from '@solidjs/testing-library'
import { AuthBadge, CyreneLogo, ProviderAvatar } from './index'

afterEach(() => {
  cleanup()
})

describe('gateway UI components', () => {
  it('draws CyreneLogo from the shared brand palette tokens', () => {
    const view = render(() => <CyreneLogo />)
    const stops = view.container.querySelectorAll('linearGradient:first-child stop')
    expect(Array.from(stops, stop => stop.getAttribute('stop-color'))).toEqual([
      'var(--brand-mint)', 'var(--brand-cyan)', 'var(--brand-indigo)', 'var(--brand-violet)',
    ])
  })

  it('uses theme color for monochrome brands and preserves multicolor artwork', () => {
    const view = render(() => (
      <>
        <ProviderAvatar provider="openai" name="OpenAI" />
        <ProviderAvatar provider="gemini" name="Gemini" />
      </>
    ))
    const monochrome = view.getByRole('img', { name: 'OpenAI' })
    expect(monochrome.tagName).toBe('SPAN')
    expect(monochrome.classList.contains('bg-current')).toBe(true)
    expect(monochrome.style.maskImage).toContain('data:image/svg+xml')
    expect(view.getByRole('img', { name: 'Gemini' }).tagName).toBe('IMG')
  })

  it('normalizes AuthBadge labels', () => {
    const view = render(() => (
      <>
        <AuthBadge authType="oauth" />
        <AuthBadge authType="api-key" />
        <AuthBadge authType="access_token" />
        <AuthBadge authType="none" />
      </>
    ))
    expect(view.getByText('OAuth')).toBeTruthy()
    expect(view.getByText('API Key')).toBeTruthy()
    expect(view.getByText('Access Token')).toBeTruthy()
    expect(view.getByText('None')).toBeTruthy()
  })
})
