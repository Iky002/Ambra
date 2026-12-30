import { Check, Palette, Sun, Moon } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { useTheme } from '../context/ThemeContext'
import { useI18n } from '../i18n/I18nContext'
import type { ThemeId } from '../theme/themes'

interface ThemeSwitcherProps {
  compact?: boolean
  align?: 'left' | 'right'
}

export function ThemeSwitcher({ compact = false, align = 'right' }: ThemeSwitcherProps) {
  const { themeId, theme, themes, setTheme } = useTheme()
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  const containerRef = useRef<HTMLDivElement>(null)
  const buttonRef = useRef<HTMLButtonElement>(null)
  const optionRefs = useRef<Array<HTMLButtonElement | null>>([])

  useEffect(() => {
    if (!open) return
    const activeIdx = Math.max(
      0,
      themes.findIndex((item) => item.id === themeId),
    )
    optionRefs.current[activeIdx]?.focus()

    const onPointerDown = (e: MouseEvent) => {
      if (containerRef.current && !containerRef.current.contains(e.target as Node)) {
        setOpen(false)
      }
    }
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault()
        setOpen(false)
        buttonRef.current?.focus()
      }
    }
    document.addEventListener('mousedown', onPointerDown)
    window.addEventListener('keydown', onKeyDown)
    return () => {
      document.removeEventListener('mousedown', onPointerDown)
      window.removeEventListener('keydown', onKeyDown)
    }
  }, [open, themeId, themes])

  const handleSelect = (id: ThemeId) => {
    setOpen(false)
    buttonRef.current?.focus()
    void setTheme(id)
  }

  const handleOptionKeyDown = (e: React.KeyboardEvent<HTMLButtonElement>, idx: number) => {
    const count = themes.length
    if (e.key === 'ArrowDown') {
      e.preventDefault()
      optionRefs.current[(idx + 1) % count]?.focus()
    } else if (e.key === 'ArrowUp') {
      e.preventDefault()
      optionRefs.current[(idx - 1 + count) % count]?.focus()
    } else if (e.key === 'Home') {
      e.preventDefault()
      optionRefs.current[0]?.focus()
    } else if (e.key === 'End') {
      e.preventDefault()
      optionRefs.current[count - 1]?.focus()
    }
  }

  return (
    <div ref={containerRef} className="relative shrink-0">
      <button
        ref={buttonRef}
        type="button"
        data-testid="theme-switcher-button"
        onClick={() => setOpen((prev) => !prev)}
        title={t('theme.switchLabel')}
        aria-label={t('theme.switchLabel')}
        aria-expanded={open}
        aria-haspopup="listbox"
        className="inline-flex h-9 shrink-0 items-center gap-1.5 whitespace-nowrap rounded-xl border border-white/10 bg-white/[0.04] px-2.5 text-xs font-medium text-zinc-300 transition-colors hover:border-amber-400/40 hover:bg-white/[0.08] hover:text-zinc-100"
      >
        <Palette className="h-3.5 w-3.5 shrink-0 text-amber-400/85" />
        {!compact && <span className="max-w-[96px] truncate">{t(theme.nameKey)}</span>}
        <span
          className="h-2.5 w-2.5 shrink-0 rounded-full ring-1 ring-white/25"
          style={{ backgroundColor: theme.preview.accent }}
          aria-hidden="true"
        />
      </button>

      {open && (
        <div
          data-testid="theme-switcher-menu"
          className={`fixed top-16 z-50 mt-1 w-60 max-w-[calc(100vw-1.5rem)] overflow-hidden rounded-2xl border border-white/12 bg-[var(--ambra-bg-panel)]/98 py-1.5 shadow-2xl shadow-black/50 backdrop-blur-xl sm:absolute sm:top-full sm:mt-2 ${
            align === 'left' ? 'left-3 sm:left-0' : 'right-3 sm:right-0'
          }`}
        >
          <div className="border-b border-white/8 px-3.5 py-1.5">
            <p className="text-[11px] font-semibold tracking-wide text-zinc-400">
              {t('theme.switchLabel')}
            </p>
          </div>
          <div
            role="listbox"
            aria-label={t('theme.switchLabel')}
            className="max-h-80 overflow-y-auto py-1"
          >
            {themes.map((item, idx) => {
              const active = item.id === themeId
              return (
                <button
                  key={item.id}
                  ref={(el) => {
                    optionRefs.current[idx] = el
                  }}
                  type="button"
                  role="option"
                  data-testid={`theme-option-${item.id}`}
                  aria-selected={active}
                  onClick={() => handleSelect(item.id)}
                  onKeyDown={(e) => handleOptionKeyDown(e, idx)}
                  className={`flex w-full items-center justify-between gap-2.5 px-3.5 py-2 text-left text-xs outline-none transition-colors focus-visible:bg-white/[0.08] ${
                    active
                      ? 'bg-amber-500/15 font-semibold text-amber-300'
                      : 'text-zinc-300 hover:bg-white/[0.06] hover:text-zinc-100'
                  }`}
                >
                  <div className="flex min-w-0 items-center gap-2.5">
                    <span
                      className="flex h-5 w-7 shrink-0 items-center justify-center gap-0.5 rounded-md border border-black/15 p-0.5 shadow-inner"
                      style={{ backgroundColor: item.preview.canvas }}
                      aria-hidden="true"
                    >
                      <span
                        className="h-2.5 w-1.5 rounded-xs"
                        style={{ backgroundColor: item.preview.surface }}
                      />
                      <span
                        className="h-2.5 w-2.5 rounded-full"
                        style={{ backgroundColor: item.preview.accent }}
                      />
                    </span>
                    <span className="truncate">{t(item.nameKey)}</span>
                  </div>
                  <span className="flex shrink-0 items-center gap-1.5 text-zinc-500">
                    {item.mode === 'light' ? (
                      <Sun className="h-3 w-3" aria-hidden="true" />
                    ) : (
                      <Moon className="h-3 w-3" aria-hidden="true" />
                    )}
                    {active && <Check className="h-3.5 w-3.5 text-amber-400" />}
                  </span>
                </button>
              )
            })}
          </div>
        </div>
      )}
    </div>
  )
}
