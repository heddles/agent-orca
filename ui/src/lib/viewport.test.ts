import { describe, it, expect, afterEach } from 'vitest'
import { renderHook, act } from '@testing-library/react'
import { getViewportKind, useViewport } from './viewport'

describe('viewport', () => {
  const originalMatchMedia = window.matchMedia

  afterEach(() => {
    Object.defineProperty(window, 'matchMedia', {
      value: originalMatchMedia,
      configurable: true,
      writable: true,
    })
  })

  it('defaults to desktop when matchMedia is unavailable', () => {
    Object.defineProperty(window, 'matchMedia', {
      value: undefined,
      configurable: true,
      writable: true,
    })
    expect(getViewportKind()).toBe('desktop')
    const { result } = renderHook(() => useViewport())
    expect(result.current).toEqual({
      kind: 'desktop',
      isPhone: false,
      isTablet: false,
      isDesktop: true,
      isCompact: false,
    })
  })

  it('detects phone, tablet, and desktop breakpoints and reacts to changes', () => {
    let width = 390
    const listeners = new Set<() => void>()

    const mockMatchMedia = (query: string) => {
      const m = /\(max-width:\s*(\d+)px\)/.exec(query)
      const max = m ? Number(m[1]) : 0
      return {
        get matches() { return width <= max },
        media: query,
        addEventListener: (_: string, fn: () => void) => listeners.add(fn),
        removeEventListener: (_: string, fn: () => void) => listeners.delete(fn),
        addListener: (fn: () => void) => listeners.add(fn),
        removeListener: (fn: () => void) => listeners.delete(fn),
        dispatchEvent: () => true,
        onchange: null,
      }
    }

    Object.defineProperty(window, 'matchMedia', {
      value: mockMatchMedia,
      configurable: true,
      writable: true,
    })

    const { result } = renderHook(() => useViewport())
    expect(result.current).toEqual({
      kind: 'phone',
      isPhone: true,
      isTablet: false,
      isDesktop: false,
      isCompact: true,
    })

    act(() => {
      width = 820
      listeners.forEach((fn) => fn())
    })
    expect(result.current).toEqual({
      kind: 'tablet',
      isPhone: false,
      isTablet: true,
      isDesktop: false,
      isCompact: true,
    })

    act(() => {
      width = 1280
      listeners.forEach((fn) => fn())
    })
    expect(result.current).toEqual({
      kind: 'desktop',
      isPhone: false,
      isTablet: false,
      isDesktop: true,
      isCompact: false,
    })
  })
})
