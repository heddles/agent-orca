/**
 * Responsive viewport hook built on `window.matchMedia` + `useSyncExternalStore`.
 *
 * Breakpoints:
 *  - phone:   < 768px
 *  - tablet:  768px – 1023px
 *  - desktop: >= 1024px
 *
 * Defaults to `desktop` when `window` or `matchMedia` is unavailable (SSR / jsdom)
 * so existing desktop unit tests keep their exact behavior without mocking.
 */
import { useSyncExternalStore } from 'react'

export const BREAKPOINTS = {
  phone: 768,
  desktop: 1024,
} as const

export type ViewportKind = 'phone' | 'tablet' | 'desktop'

export interface ViewportState {
  kind: ViewportKind
  /** Viewport width < 768px. */
  isPhone: boolean
  /** Viewport width 768px – 1023px. */
  isTablet: boolean
  /** Viewport width >= 1024px. */
  isDesktop: boolean
  /** Viewport width < 1024px (phone or tablet; drawer navigation). */
  isCompact: boolean
}

const PHONE_QUERY = `(max-width: ${BREAKPOINTS.phone - 1}px)`
const COMPACT_QUERY = `(max-width: ${BREAKPOINTS.desktop - 1}px)`

const STATES: Record<ViewportKind, ViewportState> = {
  phone: { kind: 'phone', isPhone: true, isTablet: false, isDesktop: false, isCompact: true },
  tablet: { kind: 'tablet', isPhone: false, isTablet: true, isDesktop: false, isCompact: true },
  desktop: { kind: 'desktop', isPhone: false, isTablet: false, isDesktop: true, isCompact: false },
}

export function getViewportKind(): ViewportKind {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return 'desktop'
  }
  if (window.matchMedia(PHONE_QUERY).matches) return 'phone'
  if (window.matchMedia(COMPACT_QUERY).matches) return 'tablet'
  return 'desktop'
}

function subscribeViewport(onStoreChange: () => void): () => void {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return () => {}
  }
  const phoneMql = window.matchMedia(PHONE_QUERY)
  const compactMql = window.matchMedia(COMPACT_QUERY)
  const listen = (mql: MediaQueryList) => {
    if (typeof mql.addEventListener === 'function') {
      mql.addEventListener('change', onStoreChange)
      return () => mql.removeEventListener('change', onStoreChange)
    }
    if (typeof mql.addListener === 'function') {
      mql.addListener(onStoreChange)
      return () => mql.removeListener(onStoreChange)
    }
    return () => {}
  }
  const unsubPhone = listen(phoneMql)
  const unsubCompact = listen(compactMql)
  return () => {
    unsubPhone()
    unsubCompact()
  }
}

export function useViewport(): ViewportState {
  const kind = useSyncExternalStore<ViewportKind>(subscribeViewport, getViewportKind, () => 'desktop')
  return STATES[kind]
}
