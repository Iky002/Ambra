import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  AlertCircle,
  Check,
  CheckCircle2,
  Copy,
  KeyRound,
  Loader2,
  Shield,
  ShieldCheck,
  ShieldOff,
} from 'lucide-react'
import { api } from '../api/client'
import type { TotpSetupResponse, TotpStatus } from '../api/types'
import { useI18n } from '../i18n/I18nContext'

export function TwoFactorSettings({ userId }: { userId: string }) {
  const { t } = useI18n()
  const queryClient = useQueryClient()

  const [setupData, setSetupData] = useState<TotpSetupResponse | null>(null)
  const [verifyCode, setVerifyCode] = useState('')
  const [recoveryCodes, setRecoveryCodes] = useState<string[] | null>(null)
  const [disablePw, setDisablePw] = useState('')
  const [showDisableConfirm, setShowDisableConfirm] = useState(false)
  const [copiedKey, setCopiedKey] = useState<'secret' | 'uri' | 'recovery' | null>(null)
  const copiedTimerRef = useRef<number | null>(null)

  useEffect(() => {
    return () => {
      if (copiedTimerRef.current !== null) {
        window.clearTimeout(copiedTimerRef.current)
        copiedTimerRef.current = null
      }
    }
  }, [])
  const [feedback, setFeedback] = useState<{ type: 'success' | 'error'; message: string } | null>(
    null,
  )

  const { data: status, isLoading } = useQuery<TotpStatus | null>({
    queryKey: ['user2FAStatus', userId],
    queryFn: async () => {
      try {
        return await api.get2FAStatus(userId)
      } catch {
        return null
      }
    },
    enabled: Boolean(userId),
    retry: false,
  })

  const setupMutation = useMutation({
    mutationFn: () => api.setup2FA(userId),
    onSuccess: (res) => {
      setSetupData(res)
      setVerifyCode('')
      setRecoveryCodes(null)
      setFeedback(null)
    },
    onError: (err) => {
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('profile.totpSetupFailed'),
      })
    },
  })

  const verifyMutation = useMutation({
    mutationFn: (code: string) => api.verify2FA(userId, code),
    onSuccess: async (res) => {
      setSetupData(null)
      setVerifyCode('')
      if (res?.RecoveryCodes && res.RecoveryCodes.length > 0) {
        setRecoveryCodes(res.RecoveryCodes)
      }
      await queryClient.invalidateQueries({ queryKey: ['user2FAStatus', userId] })
      setFeedback({ type: 'success', message: t('profile.totpEnabledSuccess') })
    },
    onError: (err) => {
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('profile.totpVerifyFailed'),
      })
    },
  })

  const disableMutation = useMutation({
    mutationFn: () => api.disable2FA(userId, disablePw || undefined),
    onSuccess: async () => {
      setShowDisableConfirm(false)
      setDisablePw('')
      setRecoveryCodes(null)
      setSetupData(null)
      await queryClient.invalidateQueries({ queryKey: ['user2FAStatus', userId] })
      setFeedback({ type: 'success', message: t('profile.totpDisabledSuccess') })
    },
    onError: (err) => {
      setFeedback({
        type: 'error',
        message: err instanceof Error ? err.message : t('profile.totpDisableFailed'),
      })
    },
  })

  const copyText = async (text: string, key: 'secret' | 'uri' | 'recovery') => {
    try {
      await navigator.clipboard.writeText(text)
      setCopiedKey(key)
      if (copiedTimerRef.current !== null) {
        window.clearTimeout(copiedTimerRef.current)
      }
      copiedTimerRef.current = window.setTimeout(() => {
        copiedTimerRef.current = null
        setCopiedKey((prev) => (prev === key ? null : prev))
      }, 2000)
    } catch {
      // ignore clipboard errors
    }
  }

  const handleVerifySubmit = (e: React.FormEvent) => {
    e.preventDefault()
    const trimmed = verifyCode.trim()
    if (!trimmed) {
      setFeedback({ type: 'error', message: t('profile.totpCodeRequired') })
      return
    }
    setFeedback(null)
    verifyMutation.mutate(trimmed)
  }

  const enabled = Boolean(status?.Enabled)

  return (
    <section
      data-testid="two-factor-section"
      className="rounded-2xl border border-white/10 bg-zinc-950/70 p-6 backdrop-blur-md"
    >
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          <Shield className="h-4 w-4 text-amber-400" />
          <h2 className="text-base font-semibold text-white">{t('profile.totpTitle')}</h2>
          <span
            data-testid="totp-status-badge"
            className={`inline-flex items-center gap-1 rounded-full px-2.5 py-0.5 text-[11px] font-medium ${
              enabled
                ? 'bg-emerald-500/15 text-emerald-300 ring-1 ring-emerald-500/30'
                : 'bg-white/10 text-zinc-400'
            }`}
          >
            {enabled ? (
              <>
                <ShieldCheck className="h-3 w-3" />
                <span>{t('profile.totpStatusEnabled')}</span>
              </>
            ) : (
              <span>{t('profile.totpStatusDisabled')}</span>
            )}
          </span>
        </div>

        {!isLoading && !enabled && !setupData && (
          <button
            type="button"
            data-testid="totp-start-setup-btn"
            disabled={setupMutation.isPending}
            onClick={() => setupMutation.mutate()}
            className="inline-flex items-center gap-1.5 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 transition-colors hover:bg-amber-400 disabled:opacity-60"
          >
            {setupMutation.isPending ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <KeyRound className="h-3.5 w-3.5" />
            )}
            <span>{t('profile.totpSetupBtn')}</span>
          </button>
        )}

        {!isLoading && enabled && !showDisableConfirm && (
          <button
            type="button"
            data-testid="totp-open-disable-btn"
            onClick={() => {
              setShowDisableConfirm(true)
              setFeedback(null)
            }}
            className="inline-flex items-center gap-1.5 rounded-xl border border-red-500/30 bg-red-500/10 px-3.5 py-2 text-xs font-medium text-red-300 transition-colors hover:bg-red-500/20"
          >
            <ShieldOff className="h-3.5 w-3.5" />
            <span>{t('profile.totpDisableBtn')}</span>
          </button>
        )}
      </div>

      <p className="mt-1.5 text-xs text-zinc-400">{t('profile.totpDesc')}</p>

      {feedback && (
        <div
          role="status"
          className={`mt-4 flex items-start gap-2 rounded-xl border px-3.5 py-2.5 text-xs ${
            feedback.type === 'success'
              ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-300'
              : 'border-red-500/30 bg-red-500/10 text-red-300'
          }`}
        >
          {feedback.type === 'success' ? (
            <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0" />
          ) : (
            <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
          )}
          <span>{feedback.message}</span>
        </div>
      )}

      {/* Setup Step */}
      {setupData && (
        <div
          data-testid="totp-setup-panel"
          className="mt-4 space-y-4 rounded-xl border border-amber-500/25 bg-amber-500/[0.04] p-4"
        >
          <div className="space-y-2">
            <p className="text-xs font-medium text-zinc-200">{t('profile.totpSecretLabel')}</p>
            <div className="flex items-center gap-2">
              <code
                data-testid="totp-secret-value"
                className="flex-1 truncate rounded-lg border border-white/10 bg-zinc-900/90 px-3 py-2 font-mono text-xs tracking-wider text-amber-300"
              >
                {setupData.Secret}
              </code>
              <button
                type="button"
                onClick={() => void copyText(setupData.Secret, 'secret')}
                className="inline-flex items-center gap-1 rounded-lg border border-white/10 bg-white/[0.05] px-2.5 py-2 text-xs text-zinc-200 hover:bg-white/10"
              >
                {copiedKey === 'secret' ? (
                  <Check className="h-3.5 w-3.5 text-emerald-400" />
                ) : (
                  <Copy className="h-3.5 w-3.5" />
                )}
              </button>
            </div>
          </div>

          <div className="space-y-2">
            <p className="text-xs font-medium text-zinc-200">{t('profile.totpOtpAuthLabel')}</p>
            <div className="flex items-center gap-2">
              <code
                data-testid="totp-otpauth-value"
                className="flex-1 truncate rounded-lg border border-white/10 bg-zinc-900/90 px-3 py-2 font-mono text-[11px] text-zinc-300"
              >
                {setupData.OtpAuthUri || setupData.OtpAuthUrl || ''}
              </code>
              <button
                type="button"
                onClick={() => void copyText(setupData.OtpAuthUri || setupData.OtpAuthUrl || '', 'uri')}
                className="inline-flex items-center gap-1 rounded-lg border border-white/10 bg-white/[0.05] px-2.5 py-2 text-xs text-zinc-200 hover:bg-white/10"
              >
                {copiedKey === 'uri' ? (
                  <Check className="h-3.5 w-3.5 text-emerald-400" />
                ) : (
                  <Copy className="h-3.5 w-3.5" />
                )}
              </button>
            </div>
          </div>

          <form onSubmit={handleVerifySubmit} className="flex flex-col gap-3 sm:flex-row sm:items-end">
            <label className="block flex-1 space-y-1.5">
              <span className="text-xs font-medium text-zinc-300">
                {t('profile.totpVerifyCodeLabel')}
              </span>
              <input
                type="text"
                inputMode="numeric"
                maxLength={8}
                data-testid="totp-verify-input"
                value={verifyCode}
                onChange={(e) => setVerifyCode(e.target.value)}
                placeholder="123456"
                className="h-10 w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 font-mono text-sm tracking-[0.25em] text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
              />
            </label>
            <div className="flex shrink-0 flex-wrap items-center gap-2">
              <button
                type="button"
                onClick={() => setSetupData(null)}
                className="inline-flex h-10 shrink-0 items-center justify-center whitespace-nowrap rounded-xl border border-white/10 px-3.5 text-xs font-medium text-zinc-300 hover:bg-white/5"
              >
                {t('common.cancel')}
              </button>
              <button
                type="submit"
                data-testid="totp-verify-submit-btn"
                disabled={verifyMutation.isPending}
                className="inline-flex h-10 shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-xl bg-amber-500 px-4 text-xs font-semibold text-zinc-950 hover:bg-amber-400 disabled:opacity-60"
              >
                {verifyMutation.isPending && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                <span>{t('profile.totpVerifyEnableBtn')}</span>
              </button>
            </div>
          </form>
        </div>
      )}

      {/* One-Time Recovery Codes */}
      {recoveryCodes && recoveryCodes.length > 0 && (
        <div
          data-testid="totp-recovery-codes"
          className="mt-4 space-y-3 rounded-xl border border-emerald-500/30 bg-emerald-500/[0.06] p-4"
        >
          <div className="flex items-center justify-between gap-2">
            <p className="text-xs font-semibold text-emerald-300">
              {t('profile.totpRecoveryTitle')}
            </p>
            <button
              type="button"
              onClick={() => void copyText(recoveryCodes.join('\n'), 'recovery')}
              className="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-lg border border-emerald-400/30 bg-emerald-500/15 px-2.5 py-1 text-[11px] font-medium text-emerald-200 hover:bg-emerald-500/25"
            >
              {copiedKey === 'recovery' ? (
                <Check className="h-3 w-3" />
              ) : (
                <Copy className="h-3 w-3" />
              )}
              <span>{t('profile.totpCopyRecoveryBtn')}</span>
            </button>
          </div>
          <p className="text-[11px] text-zinc-300">{t('profile.totpRecoveryDesc')}</p>
          <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
            {recoveryCodes.map((code) => (
              <code
                key={code}
                className="rounded-lg border border-white/10 bg-zinc-950/80 px-2.5 py-1.5 text-center font-mono text-xs text-zinc-100"
              >
                {code}
              </code>
            ))}
          </div>
        </div>
      )}

      {/* Disable Confirmation */}
      {enabled && showDisableConfirm && (
        <div
          data-testid="totp-disable-panel"
          className="mt-4 space-y-3 rounded-xl border border-red-500/25 bg-red-500/[0.05] p-4"
        >
          <p className="text-xs text-red-200">{t('profile.totpDisableConfirmDesc')}</p>
          <div className="flex flex-col gap-3 sm:flex-row sm:items-end">
            <label className="block flex-1 space-y-1.5">
              <span className="text-xs font-medium text-zinc-300">
                {t('profile.currentPassword')}
              </span>
              <input
                type="password"
                data-testid="totp-disable-pw-input"
                value={disablePw}
                onChange={(e) => setDisablePw(e.target.value)}
                placeholder={t('profile.totpDisablePwPlaceholder')}
                className="h-9 w-full rounded-xl border border-white/10 bg-zinc-900/90 px-3.5 text-sm text-zinc-100 placeholder-zinc-500 outline-none focus:border-red-400/60"
              />
            </label>
            <div className="flex shrink-0 flex-wrap items-center gap-2">
              <button
                type="button"
                onClick={() => {
                  setShowDisableConfirm(false)
                  setDisablePw('')
                }}
                className="inline-flex h-9 shrink-0 items-center justify-center whitespace-nowrap rounded-xl border border-white/10 px-3.5 text-xs font-medium text-zinc-300 hover:bg-white/5"
              >
                {t('common.cancel')}
              </button>
              <button
                type="button"
                data-testid="totp-confirm-disable-btn"
                disabled={disableMutation.isPending}
                onClick={() => disableMutation.mutate()}
                className="inline-flex h-9 shrink-0 items-center justify-center gap-1.5 whitespace-nowrap rounded-xl bg-red-500 px-4 text-xs font-semibold text-white hover:bg-red-400 disabled:opacity-60"
              >
                {disableMutation.isPending && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                <span>{t('profile.totpConfirmDisableBtn')}</span>
              </button>
            </div>
          </div>
        </div>
      )}
    </section>
  )
}
