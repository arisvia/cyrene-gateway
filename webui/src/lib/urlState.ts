import { useSearchParams } from '@solidjs/router'

/**
 * A view-state signal persisted to the URL query string, so refresh / back /
 * share restore the same view (LiteLLM console parity). The default value is
 * never written to the URL — only deviations are, keeping shared links clean.
 * Writes replace history (filtering is not a navigation) and skip auto-scroll.
 *
 * `validate` guards values arriving from a hand-edited or stale URL; an invalid
 * value falls back to the default instead of poisoning the view.
 */
export function useUrlState<T extends string>(key: string, fallback: T, validate: (v: string) => v is T): [() => T, (v: T) => void] {
  const [params, setParams] = useSearchParams<Record<string, string>>()
  const read = (): T => {
    const raw = params[key]
    const value = Array.isArray(raw) ? raw[0] : raw
    if (typeof value !== 'string' || value === '') return fallback
    if (!validate(value)) return fallback
    return value
  }
  const write = (v: T) => {
    setParams({ [key]: v === fallback || v === '' ? undefined : v }, { replace: true })
  }
  return [read, write]
}

/** Free-text variant (search boxes): any string is valid, default is empty. */
export function useUrlText(key: string): [() => string, (v: string) => void] {
  return useUrlState(key, '', (v): v is string => typeof v === 'string')
}