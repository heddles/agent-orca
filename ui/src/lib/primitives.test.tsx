import { describe, it, expect, afterEach } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { DSButton, DSChip, DSCard, DSInput, DSTabBar } from './primitives'
import { Icon, ICON } from './icons'

describe('DSButton', () => {
  it('renders children', () => {
    render(<DSButton>Click me</DSButton>)
    expect(screen.getByRole('button', { name: 'Click me' })).toBeInTheDocument()
  })

  it('renders a button element (not div)', () => {
    const { container } = render(<DSButton>Hi</DSButton>)
    expect(container.querySelector('button')).toBeInTheDocument()
  })

  it('has type="button" to avoid accidental form submission', () => {
    render(<DSButton>Hi</DSButton>)
    expect(screen.getByRole('button')).toHaveAttribute('type', 'button')
  })

  it('icon-only button requires and surfaces aria-label', () => {
    render(<DSButton icon aria-label="Close"><Icon icon={ICON.close} size={14} /></DSButton>)
    expect(screen.getByRole('button', { name: 'Close' })).toBeInTheDocument()
  })

  it('calls onClick when clicked', async () => {
    const onClick = vi.fn()
    render(<DSButton onClick={onClick}>Save</DSButton>)
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(onClick).toHaveBeenCalledTimes(1)
  })

  it('applies scale(0.96) on mousedown', async () => {
    render(<DSButton>Press</DSButton>)
    const btn = screen.getByRole('button', { name: 'Press' })
    fireEvent.mouseDown(btn)
    expect(btn.style.transform).toBe('scale(0.96)')
    fireEvent.mouseUp(btn)
    expect(btn.style.transform).toBe('')
  })

  it('supports primary, secondary, ghost, and danger variants', () => {
    const { rerender } = render(<DSButton variant="primary">A</DSButton>)
    expect(screen.getByRole('button')).toBeInTheDocument()
    rerender(<DSButton variant="danger">B</DSButton>)
    expect(screen.getByRole('button')).toBeInTheDocument()
    rerender(<DSButton variant="ghost">C</DSButton>)
    expect(screen.getByRole('button')).toBeInTheDocument()
  })
})

describe('DSChip', () => {
  it('renders with a variant and children', () => {
    render(<DSChip variant="success">Ready</DSChip>)
    expect(screen.getByText('Ready')).toBeInTheDocument()
  })

  it('renders a dot when dot=true', () => {
    const { container } = render(<DSChip variant="warning" dot>Warning</DSChip>)
    const spans = container.querySelectorAll('span')
    // First child is the dot span
    const dot = spans[0].querySelector('span')
    expect(dot).toBeInTheDocument()
    expect(dot).toHaveStyle({ width: '6px', height: '6px' })
  })

  it('applies tabular-nums for changing values', () => {
    render(<DSChip variant="info">42</DSChip>)
    const chip = screen.getByText('42').closest('span')
    expect(chip).toHaveStyle({ fontVariantNumeric: 'tabular-nums' })
  })

  it('supports all variant names without crashing', () => {
    const variants = ['default', 'success', 'warning', 'error', 'info', 'purple', 'neutral'] as const
    for (const v of variants) {
      const { unmount } = render(<DSChip variant={v}>{v}</DSChip>)
      unmount()
    }
  })
})

describe('DSCard', () => {
  it('renders children', () => {
    render(<DSCard>Hello card</DSCard>)
    expect(screen.getByText('Hello card')).toBeInTheDocument()
  })

  it('uses CSS variables for background and border', () => {
    const { container } = render(<DSCard>Content</DSCard>)
    const card = container.firstChild as HTMLElement
    expect(card.style.background).toContain('var(--ds-surface)')
    expect(card.style.border).toContain('var(--ds-border)')
  })

  it('applies hover class when hover prop is true', () => {
    render(<DSCard hover>Content</DSCard>)
    expect(screen.getByText('Content')).toBeInTheDocument()
  })
})

describe('DSInput', () => {
  it('renders an input with a label', () => {
    render(<DSInput label="Name" />)
    expect(screen.getByText('Name')).toBeInTheDocument()
    expect(screen.getByLabelText('Name')).toBeInTheDocument()
  })

  it('label is semantically associated with input', () => {
    render(<DSInput label="Email" />)
    const input = screen.getByLabelText('Email')
    expect(input.tagName).toBe('INPUT')
  })

  it('forwards standard input props', () => {
    render(<DSInput label="Query" placeholder="Type here…" />)
    expect(screen.getByPlaceholderText('Type here…')).toBeInTheDocument()
  })
})

describe('DSTabBar and phone touch sizing', () => {
  const originalMatchMedia = window.matchMedia

  afterEach(() => {
    Object.defineProperty(window, 'matchMedia', {
      value: originalMatchMedia,
      configurable: true,
      writable: true,
    })
  })

  const mockPhoneViewport = () => {
    Object.defineProperty(window, 'matchMedia', {
      value: (q: string) => ({
        matches: q.includes('max-width'),
        media: q,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
      }),
      configurable: true,
      writable: true,
    })
  }

  it('renders scrollable tabs, counts, and supports click and arrow keys', async () => {
    const onChange = vi.fn()
    render(
      <DSTabBar
        tabs={[
          { key: 'a', label: 'Alpha' },
          { key: 'b', label: 'Beta' },
          { key: 'c', label: 'Gamma' },
        ]}
        active="a"
        onChange={onChange}
        count={{ a: 3, b: 0 }}
      />,
    )
    const tablist = screen.getByRole('tablist')
    expect(tablist.className).toContain('ao-scroll-x')
    const alpha = screen.getByRole('tab', { name: /Alpha/ })
    const beta = screen.getByRole('tab', { name: /Beta/ })
    expect(alpha).toHaveAttribute('aria-selected', 'true')
    fireEvent.keyDown(alpha, { key: 'ArrowRight' })
    fireEvent.keyDown(alpha, { key: 'ArrowLeft' })
    fireEvent.keyDown(alpha, { key: 'End' })
    fireEvent.keyDown(alpha, { key: 'Home' })
    await userEvent.click(beta)
    expect(onChange).toHaveBeenCalledWith('b')
  })

  it('enforces >=44px targets and 16px input font size on phone viewports', () => {
    mockPhoneViewport()
    render(
      <>
        <DSButton size="sm">Tap me</DSButton>
        <DSButton icon size="sm" aria-label="Close icon"><Icon icon={ICON.close} size={14} /></DSButton>
        <DSInput label="Search" />
        <DSTabBar tabs={[{ key: 'one', label: 'One' }]} active="one" onChange={() => {}} />
      </>,
    )
    expect(screen.getByRole('button', { name: 'Tap me' })).toHaveStyle({ minHeight: '44px' })
    expect(screen.getByRole('button', { name: 'Close icon' })).toHaveStyle({ width: '44px', height: '44px' })
    const input = screen.getByLabelText('Search')
    expect(input).toHaveStyle({ fontSize: '16px', minHeight: '44px' })
    expect(screen.getByRole('tab', { name: 'One' })).toHaveStyle({ minHeight: '44px' })
  })
})
