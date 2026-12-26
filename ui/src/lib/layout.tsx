/**
 * Layout primitives: page header, section, empty state, sidebar, master-detail,
 * scrollable table wrapper, and responsive definition list.
 * Built on the design-system tokens; the app shell and the pages that were
 * touched for the shell use them instead of per-file style maps.
 */
import { Fragment, useEffect, useRef, useState, type CSSProperties, type ReactNode } from 'react'
import { Link, NavLink, useLocation, useNavigate } from 'react-router'
import { ds } from './designSystem'
import { ICON, Icon, type IconComponent } from './icons'
import { selectionFromPath } from './routes'
import { useViewport } from './viewport'

// ── PageHeader ───────────────────────────────────────────────────────────────

export interface PageHeaderProps {
  title: string
  /** One plain-language sentence saying what this page is for. */
  description?: string
  /** Right-aligned actions (buttons, filters). */
  actions?: ReactNode
  /** Compact padding and omit verbose parent description on phone (< 768px). */
  compactOnMobile?: boolean
}

export function PageHeader({ title, description, actions, compactOnMobile = false }: PageHeaderProps) {
  const { isPhone } = useViewport()
  const showDescription = Boolean(description) && !(isPhone && compactOnMobile)
  return (
    <header
      style={
        isPhone
          ? { ...s.pageHeader, ...(compactOnMobile ? s.pageHeaderPhoneCompact : s.pageHeaderPhone) }
          : s.pageHeader
      }
    >
      <div style={{ minWidth: 0 }}>
        <h1 style={isPhone ? { ...s.pageTitle, ...s.pageTitlePhone } : s.pageTitle}>{title}</h1>
        {showDescription && <p style={s.pageDescription}>{description}</p>}
      </div>
      {actions && (
        <div style={isPhone ? { ...s.pageActions, ...s.pageActionsPhone } : s.pageActions}>
          {actions}
        </div>
      )}
    </header>
  )
}

// ── Section ──────────────────────────────────────────────────────────────────

export function Section({ title, children, actions }: { title?: string; children: ReactNode; actions?: ReactNode }) {
  const { isPhone } = useViewport()
  return (
    <section style={isPhone ? { ...s.section, ...s.sectionPhone } : s.section}>
      {(title || actions) && (
        <div style={s.sectionHead}>
          {title && <h2 style={s.sectionTitle}>{title}</h2>}
          {actions}
        </div>
      )}
      {children}
    </section>
  )
}

/** Scrolling page body with consistent padding. */
export function Page({ children }: { children: ReactNode }) {
  return <div style={s.page}>{children}</div>
}

// ── EmptyState ───────────────────────────────────────────────────────────────

export interface EmptyStateProps {
  icon?: IconComponent
  title: string
  /** What the user can do next. */
  children?: ReactNode
  action?: ReactNode
}

export function EmptyState({ icon, title, children, action }: EmptyStateProps) {
  return (
    <div style={s.empty}>
      {icon && <div style={s.emptyIcon}><Icon icon={icon} size={32} strokeWidth={1.25} /></div>}
      <div style={s.emptyTitle}>{title}</div>
      {children && <div style={s.emptyBody}>{children}</div>}
      {action}
    </div>
  )
}

// ── Sidebar ──────────────────────────────────────────────────────────────────

export interface SidebarItem {
  to: string
  label: string
  icon: IconComponent
  /** Mark active for every path below `to`, not only an exact match. */
  end?: boolean
  /** Count shown as a badge; hidden at 0. */
  badge?: number
  /** Extra text for screen readers when a badge is shown, e.g. "pending". */
  badgeLabel?: string
}

export interface SidebarGroup {
  label?: string
  items: SidebarItem[]
}

export function Sidebar({
  groups,
  label = 'Main',
  touch = false,
  onNavigate,
  style,
}: {
  groups: SidebarGroup[]
  label?: string
  touch?: boolean
  onNavigate?: () => void
  style?: CSSProperties
}) {
  return (
    <nav aria-label={label} style={style ? { ...s.sidebar, ...style } : s.sidebar}>
      {groups.map((g, gi) => (
        <div key={g.label ?? gi} style={s.sidebarGroup}>
          {g.label && <div style={s.sidebarGroupLabel}>{g.label}</div>}
          {g.items.map((item) => (
            <NavLink
              key={item.to}
              to={item.to}
              end={item.end}
              onClick={onNavigate}
              style={({ isActive }) => ({
                ...s.navItem,
                ...(touch ? s.navItemTouch : {}),
                ...(isActive ? s.navItemActive : {}),
              })}
              aria-label={item.badge ? `${item.label}, ${item.badge} ${item.badgeLabel ?? 'new'}` : undefined}
            >
              <Icon icon={item.icon} size={touch ? 16 : 15} ariaHidden={true} />
              <span style={{ flex: 1 }}>{item.label}</span>
              {item.badge ? <span style={s.badge}>{item.badge}</span> : null}
            </NavLink>
          ))}
        </div>
      ))}
    </nav>
  )
}

// ── Sub-navigation (tabs rendered as links) ──────────────────────────────────

export function SubNav({ items, label }: { items: { to: string; label: string; end?: boolean }[]; label: string }) {
  const { isPhone } = useViewport()
  const { pathname } = useLocation()
  const navRef = useRef<HTMLElement>(null)
  const [hasRightFade, setHasRightFade] = useState(false)

  useEffect(() => {
    const nav = navRef.current
    if (!nav) return
    const checkOverflow = () => {
      setHasRightFade(nav.scrollWidth - nav.scrollLeft - nav.clientWidth > 4)
    }
    checkOverflow()
    nav.addEventListener('scroll', checkOverflow, { passive: true })
    window.addEventListener('resize', checkOverflow)
    return () => {
      nav.removeEventListener('scroll', checkOverflow)
      window.removeEventListener('resize', checkOverflow)
    }
  }, [items, isPhone])

  useEffect(() => {
    const active = navRef.current?.querySelector<HTMLElement>('[aria-current="page"]')
    if (active && typeof active.scrollIntoView === 'function') {
      active.scrollIntoView({ inline: 'nearest', block: 'nearest' })
    }
  }, [pathname])

  return (
    <div style={s.subNavWrap}>
      <nav
        ref={navRef}
        aria-label={label}
        className="ao-scroll-x"
        style={isPhone ? { ...s.subNav, ...s.subNavPhone } : s.subNav}
      >
        {items.map((i) => (
          <NavLink
            key={i.to}
            to={i.to}
            end={i.end}
            style={({ isActive }) => ({
              ...s.subNavItem,
              ...(isPhone ? s.subNavItemPhone : {}),
              ...(isActive ? s.subNavItemActive : {}),
            })}
          >
            {i.label}
          </NavLink>
        ))}
      </nav>
      {hasRightFade && <div aria-hidden="true" style={s.subNavFade} />}
    </div>
  )
}

// ── Master-detail ────────────────────────────────────────────────────────────

export interface MasterDetailProps {
  title: string
  list: ReactNode
  children: ReactNode
  /** Index route to return to when tapping Back on phone (< 768px). */
  backTo?: string
  /** Override automatic detection of whether a detail item is currently open. */
  hasDetail?: boolean
}

/** A list pane on the left and the selected item on the right (single-pane drill-down on phone). */
export function MasterDetail({ title, list, children, backTo, hasDetail }: MasterDetailProps) {
  const { isPhone } = useViewport()
  const { pathname } = useLocation()
  const navigate = useNavigate()
  const detailActive = hasDetail ?? (selectionFromPath(pathname) !== null)

  if (isPhone) {
    if (!detailActive) {
      return (
        <div style={s.masterDetail}>
          <aside data-sidebar aria-label={title} style={s.listPanePhone}>
            <div style={s.listHeader}><span style={s.listTitle}>{title}</span></div>
            <div style={s.listScroll}>{list}</div>
          </aside>
        </div>
      )
    }
    return (
      <div style={s.masterDetail}>
        <div style={s.detail}>
          <div style={s.mobileBackBar}>
            {backTo ? (
              <Link to={backTo} style={s.mobileBackLink}>
                <Icon icon={ICON.arrowLeft} size={16} ariaHidden={true} />
                <span>Back to {title}</span>
              </Link>
            ) : (
              <button type="button" onClick={() => navigate(-1)} style={s.mobileBackBtn}>
                <Icon icon={ICON.arrowLeft} size={16} ariaHidden={true} />
                <span>Back to {title}</span>
              </button>
            )}
          </div>
          <div style={s.mobileDetailBody}>{children}</div>
        </div>
      </div>
    )
  }

  return (
    <div style={s.masterDetail}>
      <aside data-sidebar aria-label={title} style={s.listPane}>
        <div style={s.listHeader}><span style={s.listTitle}>{title}</span></div>
        <div style={s.listScroll}>{list}</div>
      </aside>
      <div style={s.detail}>{children}</div>
    </div>
  )
}

/** A small heading used between stacked lists inside a list pane. */
export function ListGroupHeading({ children }: { children: ReactNode }) {
  return <div style={s.listGroupHeading}>{children}</div>
}

// ── ScrollTable ──────────────────────────────────────────────────────────────

export interface ScrollTableProps {
  children: ReactNode
  /** Keep the first column pinned while scrolling horizontally. */
  stickyFirstCol?: boolean
  ariaLabel?: string
  style?: CSSProperties
}

/** Horizontally scrollable table wrapper that never causes page-level overflow. */
export function ScrollTable({ children, stickyFirstCol = false, ariaLabel, style }: ScrollTableProps) {
  return (
    <div
      className={stickyFirstCol ? 'ao-scroll-table-sticky' : undefined}
      role={ariaLabel ? 'region' : undefined}
      aria-label={ariaLabel}
      tabIndex={ariaLabel ? 0 : undefined}
      style={{ ...s.scrollTable, ...style }}
    >
      {children}
    </div>
  )
}

// ── DefinitionList ───────────────────────────────────────────────────────────

export interface DefinitionItem {
  term: ReactNode
  detail: ReactNode
}

/**
 * Responsive key/value `<dl>`: two-column (`max-content 1fr`) on >= 768px and
 * stacked single-column with safe word wrapping on phone (< 768px).
 */
export function DefinitionList({ items, style }: { items: DefinitionItem[]; style?: CSSProperties }) {
  const { isPhone } = useViewport()
  return (
    <dl style={{ ...(isPhone ? s.dlPhone : s.dl), ...style }}>
      {items.map((item, idx) => (
        <Fragment key={idx}>
          <dt style={isPhone ? { ...s.dtPhone, marginTop: idx > 0 ? 8 : 0 } : s.dt}>{item.term}</dt>
          <dd style={isPhone ? s.ddPhone : s.dd}>{item.detail}</dd>
        </Fragment>
      ))}
    </dl>
  )
}

const s: Record<string, CSSProperties> = {
  pageHeader: {
    display: 'flex', alignItems: 'flex-start', justifyContent: 'space-between', gap: 16,
    padding: '20px 24px 12px', flexShrink: 0,
  },
  pageHeaderPhone: {
    flexDirection: 'column', alignItems: 'stretch', gap: 10, padding: '14px 16px 10px',
  },
  pageHeaderPhoneCompact: {
    flexDirection: 'column', alignItems: 'stretch', gap: 8, padding: '10px 16px 6px',
  },
  pageTitle: { margin: 0, fontSize: 20, fontWeight: 700, color: ds.textPrimary, letterSpacing: '-0.2px' },
  pageTitlePhone: { fontSize: 18, overflowWrap: 'anywhere' },
  pageDescription: { margin: '4px 0 0', fontSize: 13, color: ds.textSecondary, maxWidth: 640 },
  pageActions: { display: 'flex', gap: 8, alignItems: 'center', flexShrink: 0 },
  pageActionsPhone: { flexWrap: 'wrap', justifyContent: 'flex-start' },
  page: { flex: 1, overflowY: 'auto', display: 'flex', flexDirection: 'column' },
  section: { padding: '8px 24px 16px' },
  sectionPhone: { padding: '8px 16px 16px' },
  sectionHead: { display: 'flex', alignItems: 'center', justifyContent: 'space-between', marginBottom: 10 },
  sectionTitle: {
    margin: 0, fontSize: 11, fontWeight: 600, textTransform: 'uppercase',
    letterSpacing: '0.08em', color: ds.textSecondary,
  },
  empty: {
    flex: 1, display: 'flex', flexDirection: 'column', alignItems: 'center', justifyContent: 'center',
    gap: 10, padding: 32, textAlign: 'center', color: ds.textMuted,
  },
  emptyIcon: { opacity: 0.5 },
  emptyTitle: { fontSize: 15, fontWeight: 600, color: ds.textPrimary },
  emptyBody: { fontSize: 13, color: ds.textSecondary, maxWidth: 440, lineHeight: 1.5 },
  sidebar: {
    width: 212, flexShrink: 0, borderRight: '1px solid var(--ds-border)', background: ds.surface,
    padding: '12px 8px', display: 'flex', flexDirection: 'column', gap: 14, overflowY: 'auto',
  },
  sidebarGroup: { display: 'flex', flexDirection: 'column', gap: 2 },
  sidebarGroupLabel: {
    padding: '0 10px 4px', fontSize: 10, fontWeight: 600, textTransform: 'uppercase',
    letterSpacing: '0.08em', color: ds.textMuted,
  },
  navItem: {
    display: 'flex', alignItems: 'center', gap: 10, padding: '7px 10px', borderRadius: 6,
    fontSize: 13, fontWeight: 500, color: ds.textSecondary, textDecoration: 'none',
    transitionProperty: 'background-color, color', transitionDuration: '0.15s', transitionTimingFunction: 'ease',
  },
  navItemTouch: {
    minHeight: 44, padding: '10px 12px', fontSize: 14, borderRadius: 8,
  },
  navItemActive: { color: ds.accent, background: 'rgba(59,130,246,.15)' },
  badge: {
    minWidth: 18, padding: '0 5px', borderRadius: 9, background: ds.warning, color: '#111',
    fontSize: 11, fontWeight: 700, lineHeight: '18px', textAlign: 'center', fontVariantNumeric: 'tabular-nums',
  },
  subNavWrap: { position: 'relative', flexShrink: 0, maxWidth: '100%' },
  subNav: {
    display: 'flex', flexWrap: 'nowrap', gap: 4, padding: '0 24px',
    borderBottom: '1px solid var(--ds-border)', flexShrink: 0, maxWidth: '100%',
  },
  subNavPhone: { padding: '0 12px' },
  subNavItem: {
    padding: '8px 12px', fontSize: 13, fontWeight: 500, color: ds.textSecondary, textDecoration: 'none',
    borderBottom: '2px solid transparent', marginBottom: -1, flexShrink: 0, whiteSpace: 'nowrap',
  },
  subNavItemPhone: {
    minHeight: 44, display: 'inline-flex', alignItems: 'center',
  },
  subNavItemActive: { color: ds.accent, borderBottom: '2px solid var(--ds-accent)' },
  subNavFade: {
    position: 'absolute', top: 0, right: 0, bottom: 1, width: 28, pointerEvents: 'none',
    background: 'linear-gradient(to right, transparent, var(--ds-bg))',
  },
  masterDetail: { flex: 1, display: 'flex', overflow: 'hidden', minHeight: 0 },
  listPane: {
    width: 260, flexShrink: 0, borderRight: '1px solid var(--ds-border)', display: 'flex',
    flexDirection: 'column', overflow: 'hidden',
  },
  listPanePhone: {
    width: '100%', flex: 1, display: 'flex', flexDirection: 'column', overflow: 'hidden', minWidth: 0,
  },
  listHeader: { padding: '12px 14px 8px', borderBottom: '1px solid var(--ds-border)' },
  listTitle: {
    fontSize: 11, fontWeight: 600, textTransform: 'uppercase', letterSpacing: '0.08em', color: ds.textSecondary,
  },
  listScroll: { flex: 1, overflowY: 'auto' },
  detail: { flex: 1, overflow: 'hidden', display: 'flex', flexDirection: 'column', minWidth: 0 },
  mobileBackBar: {
    display: 'flex', alignItems: 'center', minHeight: 44, padding: '0 12px',
    borderBottom: '1px solid var(--ds-border)', background: ds.surface, flexShrink: 0,
    position: 'sticky', top: 0, zIndex: 5,
  },
  mobileBackLink: {
    display: 'inline-flex', alignItems: 'center', gap: 6, minHeight: 44, padding: '0 4px',
    fontSize: 14, fontWeight: 500, color: ds.accent, textDecoration: 'none',
  },
  mobileBackBtn: {
    display: 'inline-flex', alignItems: 'center', gap: 6, minHeight: 44, padding: '0 4px',
    fontSize: 14, fontWeight: 500, color: ds.accent, background: 'none', border: 'none', cursor: 'pointer',
  },
  mobileDetailBody: {
    flex: 1, overflow: 'hidden', display: 'flex', flexDirection: 'column', minHeight: 0, minWidth: 0,
  },
  listGroupHeading: {
    padding: '10px 14px 4px', fontSize: 10, fontWeight: 600, textTransform: 'uppercase',
    letterSpacing: '0.08em', color: ds.textMuted,
  },
  scrollTable: {
    width: '100%', maxWidth: '100%', overflowX: 'auto', WebkitOverflowScrolling: 'touch',
  },
  dl: {
    display: 'grid', gridTemplateColumns: 'max-content 1fr', columnGap: 16, rowGap: 6, margin: 0,
  },
  dlPhone: {
    display: 'grid', gridTemplateColumns: '1fr', rowGap: 2, margin: 0,
  },
  dt: { fontSize: 12, fontWeight: 600, color: ds.textSecondary, margin: 0 },
  dtPhone: { fontSize: 11, fontWeight: 600, color: ds.textSecondary, textTransform: 'uppercase', letterSpacing: '0.04em', margin: 0 },
  dd: { fontSize: 13, color: ds.textPrimary, margin: 0, minWidth: 0, overflowWrap: 'anywhere' },
  ddPhone: { fontSize: 13, color: ds.textPrimary, margin: 0, minWidth: 0, overflowWrap: 'anywhere' },
}
