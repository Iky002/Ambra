import React, { useEffect, useId, useRef } from 'react'
import { createPortal } from 'react-dom'
import { AlertCircle, CheckCircle2, X } from 'lucide-react'
import { getActiveLocale, translateForLocale, type TranslationVars } from '../../i18n/I18nContext'

export function adminLabel(
  t: (key: string, vars?: TranslationVars) => string,
  locale: string,
  key: string,
  zhFallback: string,
  enFallback: string,
  vars?: TranslationVars,
): string {
  const translated = t(key, vars)
  if (translated && translated !== key) {
    return translated
  }
  const tpl = locale.toLowerCase().startsWith('zh') ? zhFallback : enFallback
  if (!vars) {
    return tpl
  }
  return tpl.replace(/\{\{\s*([a-zA-Z0-9_]+)\s*\}\}/g, (m, k: string) =>
    vars[k] !== undefined ? String(vars[k]) : m,
  )
}

function isZeroDate(d: Date): boolean {
  return d.getUTCFullYear() <= 1970
}

export function formatDateTime(iso?: string): string {
  if (!iso) return '-'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  if (isZeroDate(d)) return '-'
  return d.toLocaleString(getActiveLocale(), {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  })
}

export function formatRelativeTime(iso?: string): string {
  const locale = getActiveLocale()
  if (!iso) return translateForLocale(locale, 'admin.timeNever')
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  if (isZeroDate(d)) return translateForLocale(locale, 'admin.timeNotSynced')
  const diffSec = Math.floor((Date.now() - d.getTime()) / 1000)
  if (diffSec < 0) return formatDateTime(iso)
  if (diffSec < 60) return translateForLocale(locale, 'admin.timeJustNow')
  if (diffSec < 3600) {
    return translateForLocale(locale, 'admin.timeMinutesAgo', { count: Math.floor(diffSec / 60) })
  }
  if (diffSec < 86400) {
    return translateForLocale(locale, 'admin.timeHoursAgo', { count: Math.floor(diffSec / 3600) })
  }
  if (diffSec < 86400 * 30) {
    return translateForLocale(locale, 'admin.timeDaysAgo', { count: Math.floor(diffSec / 86400) })
  }
  return formatDateTime(iso)
}

export function formatBytes(bytes?: number): string {
  if (bytes === undefined || bytes === null || Number.isNaN(bytes)) return '-'
  if (bytes < 1024) return `${bytes} B`
  const units = ['KB', 'MB', 'GB', 'TB']
  let val = bytes / 1024
  let idx = 0
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024
    idx++
  }
  return `${val.toFixed(val >= 100 ? 0 : 1)} ${units[idx]}`
}

export function formatTicks(ticks?: number): string {
  if (!ticks || ticks <= 0) return '00:00'
  const totalSec = Math.floor(ticks / 10_000_000)
  const h = Math.floor(totalSec / 3600)
  const m = Math.floor((totalSec % 3600) / 60)
  const s = totalSec % 60
  if (h > 0) {
    return `${h}:${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`
  }
  return `${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`
}

export interface FeedbackBannerProps {
  message?: string
  type?: 'success' | 'error'
  onClose?: () => void
}

export function FeedbackBanner({ message, type = 'success', onClose }: FeedbackBannerProps) {
  if (!message) return null
  const isErr = type === 'error'
  return (
    <div
      className={`flex items-center justify-between gap-3 rounded-xl border px-4 py-3 text-sm ${
        isErr
          ? 'border-red-500/30 bg-red-500/10 text-red-300'
          : 'border-emerald-500/30 bg-emerald-500/10 text-emerald-300'
      }`}
    >
      <div className="flex items-center gap-2">
        {isErr ? (
          <AlertCircle className="h-4 w-4 shrink-0" />
        ) : (
          <CheckCircle2 className="h-4 w-4 shrink-0" />
        )}
        <span>{message}</span>
      </div>
      {onClose && (
        <button
          type="button"
          onClick={onClose}
          className="rounded-lg p-1 opacity-70 transition-opacity hover:opacity-100"
        >
          <X className="h-4 w-4" />
        </button>
      )}
    </div>
  )
}

interface AdminModalProps {
  open: boolean
  title: string
  subtitle?: string
  maxWidthClass?: string
  onClose: () => void
  children: React.ReactNode
}

const openModalStack: symbol[] = []

export function AdminModal({
  open,
  title,
  subtitle,
  maxWidthClass = 'max-w-lg',
  onClose,
  children,
}: AdminModalProps) {
  const titleId = useId()
  const onCloseRef = useRef(onClose)
  onCloseRef.current = onClose

  useEffect(() => {
    if (!open) return
    const modalId = Symbol('AdminModal')
    openModalStack.push(modalId)
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && openModalStack[openModalStack.length - 1] === modalId) {
        onCloseRef.current()
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => {
      window.removeEventListener('keydown', onKeyDown)
      const idx = openModalStack.lastIndexOf(modalId)
      if (idx >= 0) openModalStack.splice(idx, 1)
    }
  }, [open])

  if (!open) return null

  const modal = (
    <div className="fixed inset-0 z-50 flex items-center justify-center p-4">
      <div className="fixed inset-0 bg-black/75 backdrop-blur-sm" onClick={onClose} />
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        className={`animate-modal-enter relative z-10 flex max-h-[90vh] w-full flex-col overflow-hidden rounded-2xl border border-white/12 bg-[var(--ambra-bg-panel)] shadow-2xl ${maxWidthClass}`}
      >
        <div className="flex items-start justify-between gap-4 border-b border-white/8 px-6 py-4">
          <div className="min-w-0">
            <h3 id={titleId} className="text-base font-semibold text-zinc-100">
              {title}
            </h3>
            {subtitle && <p className="mt-0.5 text-xs text-zinc-400">{subtitle}</p>}
          </div>
          <button
            type="button"
            aria-label={translateForLocale(getActiveLocale(), 'admin.closeModal')}
            onClick={onClose}
            className="rounded-lg p-1.5 text-zinc-400 transition-colors hover:bg-white/8 hover:text-zinc-100"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
        <div className="overflow-y-auto px-6 py-5">{children}</div>
      </div>
    </div>
  )

  return typeof document !== 'undefined' ? createPortal(modal, document.body) : modal
}

interface ToggleSwitchProps {
  checked: boolean
  onChange: (checked: boolean) => void
  label: string
  description?: string
  disabled?: boolean
}

export function ToggleSwitch({
  checked,
  onChange,
  label,
  description,
  disabled = false,
}: ToggleSwitchProps) {
  return (
    <label
      className={`flex items-start justify-between gap-4 rounded-xl border border-white/8 bg-white/[0.02] px-4 py-3 transition-colors ${
        disabled ? 'cursor-not-allowed opacity-50' : 'cursor-pointer hover:bg-white/[0.04]'
      }`}
    >
      <div className="min-w-0">
        <p className="text-sm font-medium text-zinc-100">{label}</p>
        {description && <p className="mt-0.5 text-xs text-zinc-400">{description}</p>}
      </div>
      <button
        type="button"
        role="switch"
        aria-checked={checked}
        disabled={disabled}
        onClick={() => !disabled && onChange(!checked)}
        className={`relative mt-0.5 inline-flex h-6 w-11 shrink-0 items-center rounded-full transition-colors ${
          checked ? 'bg-amber-500' : 'bg-zinc-700'
        }`}
      >
        <span
          className={`inline-block h-4 w-4 transform rounded-full bg-white shadow transition-transform ${
            checked ? 'translate-x-6' : 'translate-x-1'
          }`}
        />
      </button>
    </label>
  )
}
