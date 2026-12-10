import { useSearchParams } from '@solidjs/router'

/**
 * View-state signal persisted to the URL query so refresh/back/share restore the view.
 * Only deviations from the default are written; writes replace history and skip
 * auto-scroll. `validate` guards hand-edited/stale URLs — invalid values fall back.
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