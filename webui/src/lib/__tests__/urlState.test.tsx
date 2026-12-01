import { describe, it, expect, afterEach } from 'vitest'
import { render, cleanup, fireEvent, waitFor } from '@solidjs/testing-library'
import { MemoryRouter, Route } from '@solidjs/router'
import { createMemoryHistory } from '@solidjs/router'
import { useUrlState, useUrlText } from '@/lib/urlState'

// URL-persisted view state (LiteLLM console parity): a hand-edited or stale URL
// must restore the view, invalid values must fall back, and writes must replace
// history rather than pile up back-button entries.
describe('useUrlState', () => {
  afterEach(cleanup)

  function setup(initial: string) {
    const history = createMemoryHistory()
    history.set({ value: initial })
    const isDim = (v: string): v is 'a' | 'b' => v === 'a' || v === 'b'
    let read!: () => 'a' | 'b'
    let write!: (v: 'a' | 'b') => void
    const Probe = () => {
      const [r, w] = useUrlState('dim', 'a', isDim)
      read = r
      write = w
      return <span data-testid="v">{r()}</span>
    }
    const view = render(() => (
      <MemoryRouter history={history}>
        <Route path="/page" component={Probe} />
      </MemoryRouter>
    ))
    return { view, history, read: () => read(), write: (v: 'a' | 'b') => write(v) }
  }

  it('restores a valid value from the URL', () => {
    const { view } = setup('/page?dim=b')
    expect(view.getByTestId('v').textContent).toBe('b')
  })

  it('falls back to default for an invalid URL value', () => {
    const { view } = setup('/page?dim=bogus')
    expect(view.getByTestId('v').textContent).toBe('a')
  })

  it('writes deviations to the URL and clears them at the default', async () => {
    const { view, history, write } = setup('/page')
    expect(view.getByTestId('v').textContent).toBe('a')
    write('b')
    await waitFor(() => expect(view.getByTestId('v').textContent).toBe('b'))
    expect(history.get()).toContain('dim=b')
    write('a')
    await waitFor(() => expect(history.get()).not.toContain('dim='))
  })

  it('free-text variant round-trips arbitrary strings', async () => {
    const history = createMemoryHistory()
    history.set({ value: '/page?q=hello%20world' })
    let write!: (v: string) => void
    const Probe = () => {
      const [r, w] = useUrlText('q')
      write = w
      return <input data-testid="q" value={r()} onInput={e => w(e.currentTarget.value)} />
    }
    const view = render(() => (
      <MemoryRouter history={history}>
        <Route path="/page" component={Probe} />
      </MemoryRouter>
    ))
    const input = view.getByTestId('q') as HTMLInputElement
    expect(input.value).toBe('hello world')
    fireEvent.input(input, { target: { value: 'next' } })
    await waitFor(() => expect(history.get()).toContain('q=next'))
    write('')
    await waitFor(() => expect(history.get()).not.toContain('q='))
  })
})