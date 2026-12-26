/**
 * A modal dialog: labelled, closes on Escape (and backdrop tap on mobile),
 * moves focus in and returns it on close. Presents as a bottom sheet on
 * phone viewports (< 768px).
 */
import { useEffect, useId, useRef, type CSSProperties, type ReactNode } from 'react'
import { DESIGN, ds } from './designSystem'
import { ICON, Icon } from './icons'
import { useViewport } from './viewport'

interface DialogProps {
  title: string
  onClose: () => void
  children: ReactNode
  width?: number
}

export function Dialog({ title, onClose, children, width = 480 }: DialogProps) {
  const { isPhone } = useViewport()
  const titleId = useId()
  const ref = useRef<HTMLDivElement>(null)

  useEffect(() => {
    const previous = document.activeElement as HTMLElement | null
    const first = ref.current?.querySelector<HTMLElement>('input, textarea, select, button:not([data-dialog-close])')
    ;(first ?? ref.current)?.focus()
    return () => previous?.focus?.()
  }, [])

  const onKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === 'Escape') { e.stopPropagation(); onClose(); return }
    if (e.key !== 'Tab' || !ref.current) return
    const items = Array.from(ref.current.querySelectorAll<HTMLElement>('input, textarea, select, button, a[href]')).filter((el) => !el.hasAttribute('disabled'))
    if (items.length === 0) return
    const firstEl = items[0]
    const lastEl = items[items.length - 1]
    if (e.shiftKey && document.activeElement === firstEl) { e.preventDefault(); lastEl.focus() }
    else if (!e.shiftKey && document.activeElement === lastEl) { e.preventDefault(); firstEl.focus() }
  }

  return (
    <div
      style={isPhone ? { ...s.backdrop, ...s.backdropPhone } : s.backdrop}
      onClick={(e) => { if (e.target === e.currentTarget) onClose() }}
    >
      <div
        ref={ref}
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        tabIndex={-1}
        onKeyDown={onKeyDown}
        style={isPhone ? { ...s.panel, ...s.panelPhone } : { ...s.panel, width }}
      >
        {isPhone ? (
          <div style={s.headerPhone}>
            <h2 id={titleId} style={s.title}>{title}</h2>
            <button
              type="button"
              data-dialog-close
              aria-label="Close dialog"
              onClick={onClose}
              style={s.closeBtnPhone}
            >
              <Icon icon={ICON.close} size={18} />
            </button>
          </div>
        ) : (
          <h2 id={titleId} style={s.title}>{title}</h2>
        )}
        {children}
      </div>
    </div>
  )
}

const s: Record<string, CSSProperties> = {
  backdrop: {
    position: 'fixed', inset: 0, background: 'rgba(0,0,0,0.45)', display: 'flex', alignItems: 'center',
    justifyContent: 'center', zIndex: 1000, padding: 16,
  },
  backdropPhone: {
    alignItems: 'flex-end', padding: 0,
  },
  panel: {
    maxWidth: '100%', maxHeight: '90vh', overflowY: 'auto', background: ds.surface, color: ds.textPrimary,
    border: '1px solid var(--ds-border)', borderRadius: DESIGN.radii.xl, padding: 20, display: 'flex',
    flexDirection: 'column', gap: 12, boxSizing: 'border-box',
  },
  panelPhone: {
    width: '100%', maxHeight: '90dvh', borderRadius: '16px 16px 0 0', borderBottom: 'none',
    padding: '16px 16px calc(16px + env(safe-area-inset-bottom, 0px))',
  },
  headerPhone: {
    display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8,
  },
  closeBtnPhone: {
    width: 44, height: 44, minWidth: 44, minHeight: 44, borderRadius: 8, border: 'none',
    background: 'transparent', color: ds.textSecondary, cursor: 'pointer',
    display: 'flex', alignItems: 'center', justifyContent: 'center', flexShrink: 0,
    margin: '-8px -8px -8px 0',
  },
  title: { margin: 0, fontSize: 16, fontWeight: 600 },
}
