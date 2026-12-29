import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { AlertCircle, ArrowRight, CheckCircle2, Loader2, Lock, User, UserPlus } from 'lucide-react'
import { Link, useNavigate, useParams } from 'react-router-dom'
import { api } from '../api/client'
import { AmbraLogo } from '../components/AmbraLogo'
import { LanguageSwitcher } from '../components/LanguageSwitcher'
import { useI18n } from '../i18n/I18nContext'

export function InviteRegisterPage() {
  const { code = '' } = useParams<{ code: string }>()
  const navigate = useNavigate()
  const { t, formatDateTime } = useI18n()

  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [confirmPassword, setConfirmPassword] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [error, setError] = useState('')

  const {
    data: preview,
    isLoading,
    isError,
    error: previewError,
  } = useQuery({
    queryKey: ['invitePreview', code],
    queryFn: () => api.previewInvite(code),
    enabled: Boolean(code),
    retry: false,
  })

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    const trimmedUser = username.trim()
    if (!trimmedUser) {
      setError(t('invite.usernameRequired'))
      return
    }
    if (!password) {
      setError(t('invite.passwordRequired'))
      return
    }
    if (password.length < 6) {
      setError(t('invite.passwordTooShort'))
      return
    }
    if (password !== confirmPassword) {
      setError(t('invite.passwordMismatch'))
      return
    }
    setError('')
    setSubmitting(true)
    try {
      await api.registerWithInvite(code, trimmedUser, password)
      navigate('/login', { replace: true })
    } catch (err) {
      setError(err instanceof Error ? err.message : t('invite.registerFailed'))
    } finally {
      setSubmitting(false)
    }
  }

  const isInvalid = !code || isError || (preview && preview.Valid === false)

  return (
    <div className="relative flex min-h-screen items-center justify-center overflow-hidden bg-[var(--ambra-bg-deep)] px-4 py-10">
      <div className="absolute right-4 top-4 z-20 sm:right-6 sm:top-6">
        <LanguageSwitcher />
      </div>

      <div className="pointer-events-none absolute -left-32 -top-32 h-96 w-96 rounded-full bg-amber-500/15 blur-[130px]" />
      <div className="pointer-events-none absolute -bottom-32 -right-32 h-96 w-96 rounded-full bg-orange-600/15 blur-[130px]" />

      <div className="relative z-10 w-full max-w-md">
        <div className="mb-8 text-center">
          <div className="mb-4 flex justify-center">
            <AmbraLogo size={56} />
          </div>
          <h1 className="text-2xl font-bold tracking-tight text-zinc-50">
            {preview?.ServerName || 'Ambra Media Server'}
          </h1>
          <p className="mt-1.5 flex items-center justify-center gap-1.5 text-xs text-zinc-400">
            <UserPlus className="h-3.5 w-3.5 text-amber-400" />
            <span>{t('invite.title')}</span>
          </p>
        </div>

        <div className="rounded-2xl border border-white/10 bg-zinc-950/80 p-6 shadow-2xl backdrop-blur-xl sm:p-7">
          {isLoading ? (
            <div className="flex flex-col items-center justify-center gap-3 py-10 text-xs text-zinc-400">
              <Loader2 className="h-6 w-6 animate-spin text-amber-400" />
              <span>{t('invite.validating')}</span>
            </div>
          ) : isInvalid ? (
            <div data-testid="invite-invalid-state" className="space-y-4 py-4 text-center">
              <div className="mx-auto flex h-12 w-12 items-center justify-center rounded-2xl bg-red-500/15 text-red-400 ring-1 ring-red-500/30">
                <AlertCircle className="h-6 w-6" />
              </div>
              <div className="space-y-1">
                <h2 className="text-sm font-semibold text-zinc-100">{t('invite.invalidTitle')}</h2>
                <p className="text-xs text-zinc-400">
                  {previewError instanceof Error ? previewError.message : t('invite.invalidDesc')}
                </p>
              </div>
              <Link
                to="/login"
                className="inline-flex items-center justify-center rounded-xl bg-amber-500 px-5 py-2.5 text-xs font-semibold text-zinc-950 transition-colors hover:bg-amber-400"
              >
                {t('invite.backToLogin')}
              </Link>
            </div>
          ) : (
            <form onSubmit={handleSubmit} className="space-y-4" data-testid="invite-register-form">
              <div className="flex items-start gap-2 rounded-xl border border-emerald-500/25 bg-emerald-500/[0.06] px-3.5 py-2.5 text-xs text-emerald-300">
                <CheckCircle2 className="mt-0.5 h-4 w-4 shrink-0" />
                <div className="space-y-0.5">
                  <p className="font-medium">{t('invite.validBanner')}</p>
                  {preview?.ExpiresAt && (
                    <p className="text-[11px] text-emerald-200/80">
                      {t('admin.users.inviteExpiresAt', {
                        time: formatDateTime(
                          typeof preview.ExpiresAt === 'number'
                            ? new Date(preview.ExpiresAt * 1000).toISOString()
                            : preview.ExpiresAt,
                        ),
                      })}
                    </p>
                  )}
                </div>
              </div>

              <div>
                <label
                  htmlFor="invite-username"
                  className="mb-1.5 block text-xs font-medium text-zinc-400"
                >
                  {t('auth.username')}
                </label>
                <div className="relative">
                  <User className="pointer-events-none absolute left-3.5 top-1/2 h-4 w-4 -translate-y-1/2 text-zinc-500" />
                  <input
                    id="invite-username"
                    data-testid="invite-username-input"
                    type="text"
                    autoComplete="username"
                    value={username}
                    onChange={(e) => setUsername(e.target.value)}
                    placeholder={t('loginUi.usernamePlaceholder')}
                    className="w-full rounded-xl border border-white/10 bg-white/[0.04] py-2.5 pl-10 pr-4 text-sm text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                  />
                </div>
              </div>

              <div>
                <label
                  htmlFor="invite-password"
                  className="mb-1.5 block text-xs font-medium text-zinc-400"
                >
                  {t('auth.password')}
                </label>
                <div className="relative">
                  <Lock className="pointer-events-none absolute left-3.5 top-1/2 h-4 w-4 -translate-y-1/2 text-zinc-500" />
                  <input
                    id="invite-password"
                    data-testid="invite-password-input"
                    type="password"
                    autoComplete="new-password"
                    value={password}
                    onChange={(e) => setPassword(e.target.value)}
                    placeholder={t('loginUi.passwordPlaceholder')}
                    className="w-full rounded-xl border border-white/10 bg-white/[0.04] py-2.5 pl-10 pr-4 text-sm text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                  />
                </div>
              </div>

              <div>
                <label
                  htmlFor="invite-confirm-password"
                  className="mb-1.5 block text-xs font-medium text-zinc-400"
                >
                  {t('invite.confirmPassword')}
                </label>
                <div className="relative">
                  <Lock className="pointer-events-none absolute left-3.5 top-1/2 h-4 w-4 -translate-y-1/2 text-zinc-500" />
                  <input
                    id="invite-confirm-password"
                    data-testid="invite-confirm-password-input"
                    type="password"
                    autoComplete="new-password"
                    value={confirmPassword}
                    onChange={(e) => setConfirmPassword(e.target.value)}
                    placeholder={t('invite.confirmPasswordPlaceholder')}
                    className="w-full rounded-xl border border-white/10 bg-white/[0.04] py-2.5 pl-10 pr-4 text-sm text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                  />
                </div>
              </div>

              {error && (
                <div className="flex items-start gap-2 rounded-xl border border-red-500/30 bg-red-500/10 px-3.5 py-2.5 text-xs text-red-300">
                  <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
                  <span>{error}</span>
                </div>
              )}

              <button
                type="submit"
                data-testid="invite-submit-btn"
                disabled={submitting}
                className="flex w-full items-center justify-center gap-2 rounded-xl bg-gradient-to-r from-amber-500 to-orange-500 py-2.5 text-sm font-semibold text-zinc-950 shadow-lg shadow-amber-500/25 transition-all hover:from-amber-400 hover:to-orange-400 disabled:opacity-60"
              >
                {submitting ? (
                  <Loader2 className="h-4 w-4 animate-spin" />
                ) : (
                  <>
                    <span>{t('invite.registerBtn')}</span>
                    <ArrowRight className="h-4 w-4" />
                  </>
                )}
              </button>

              <div className="pt-1 text-center">
                <Link
                  to="/login"
                  className="text-xs font-medium text-zinc-400 transition-colors hover:text-amber-300"
                >
                  {t('invite.backToLogin')}
                </Link>
              </div>
            </form>
          )}
        </div>
      </div>
    </div>
  )
}
