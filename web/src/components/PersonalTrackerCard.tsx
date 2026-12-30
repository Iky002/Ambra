import { useEffect, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ExternalLink, KeyRound, Link2, Loader2, RefreshCw, Unlink, X } from 'lucide-react'
import { ApiError } from '../api/client'
import type {
  TrackerDeviceCodeRequest,
  TrackerDeviceCodeResponse,
  TrackerDeviceTokenResponse,
} from '../api/types'
import { useI18n } from '../i18n/I18nContext'

export interface PersonalTrackerStatus {
  Enabled: boolean
  Configured: boolean
  ClientId: string
  ClientSecretConfigured?: boolean
  AccessTokenConfigured: boolean
  RefreshTokenConfigured: boolean
  ScrobblePlayback: boolean
  SyncWatched: boolean
}

export interface PersonalTrackerCardProps<TStatus extends PersonalTrackerStatus> {
  userId: string
  providerKey: 'simkl' | 'wetrakr'
  accentClass: string
  buttonClass: string
  focusClass: string
  supportsClientSecret?: boolean
  getStatus: () => Promise<TStatus>
  updateStatus: (payload: {
    ClientId?: string
    ClientSecret?: string
    AccessToken?: string
    ScrobblePlayback?: boolean
    SyncWatched?: boolean
  }) => Promise<TStatus>
  disconnect: () => Promise<void>
  startDeviceAuth: (req: TrackerDeviceCodeRequest) => Promise<TrackerDeviceCodeResponse>
  pollDeviceToken: () => Promise<TrackerDeviceTokenResponse>
  emptyStatus: (enabled: boolean) => TStatus
}

function safeExternalHttpsUrl(raw?: string): string | null {
  if (!raw) return null
  try {
    const parsed = new URL(raw)
    if (parsed.protocol === 'https:') {
      return parsed.toString()
    }
  } catch {
    return null
  }
  return null
}

export function PersonalTrackerCard<TStatus extends PersonalTrackerStatus>({
  userId,
  providerKey,
  accentClass,
  buttonClass,
  focusClass,
  supportsClientSecret = false,
  getStatus,
  updateStatus,
  disconnect,
  startDeviceAuth,
  pollDeviceToken,
  emptyStatus,
}: PersonalTrackerCardProps<TStatus>) {
  const { t } = useI18n()
  const queryClient = useQueryClient()
  const queryKey = ['user', userId, providerKey]
  const { data, isLoading, isError, refetch } = useQuery({
    queryKey,
    queryFn: getStatus,
    enabled: Boolean(userId),
    retry: false,
  })

  const [clientId, setClientId] = useState('')
  const [clientSecret, setClientSecret] = useState('')
  const [token, setToken] = useState('')
  const [scrobble, setScrobble] = useState(true)
  const [watched, setWatched] = useState(true)
  const [feedback, setFeedback] = useState('')
  const [deviceError, setDeviceError] = useState('')
  const [deviceAuth, setDeviceAuth] = useState<TrackerDeviceCodeResponse | null>(null)
  const [deviceDeadlineMs, setDeviceDeadlineMs] = useState(0)
  const [pollIntervalSec, setPollIntervalSec] = useState(5)
  const pollDeviceTokenRef = useRef(pollDeviceToken)
  pollDeviceTokenRef.current = pollDeviceToken

  useEffect(() => {
    setClientId(data?.ClientId || '')
    setClientSecret('')
    setToken('')
    setScrobble(data?.ScrobblePlayback ?? true)
    setWatched(data?.SyncWatched ?? true)
  }, [data, userId])

  useEffect(() => {
    setDeviceAuth(null)
    setDeviceDeadlineMs(0)
    setDeviceError('')
    setFeedback('')
  }, [userId])

  const applyStatus = (status: TStatus) => {
    setToken('')
    setClientSecret('')
    queryClient.setQueryData(queryKey, status)
  }

  const save = useMutation({
    mutationFn: () =>
      updateStatus({
        ClientId: clientId.trim(),
        ...(supportsClientSecret && clientSecret.trim() ? { ClientSecret: clientSecret.trim() } : {}),
        ...(token.trim() ? { AccessToken: token.trim() } : {}),
        ScrobblePlayback: scrobble,
        SyncWatched: watched,
      }),
    onSuccess: (status) => {
      setDeviceAuth(null)
      setDeviceDeadlineMs(0)
      setDeviceError('')
      applyStatus(status)
      setFeedback(t(`${providerKey}.saved`))
    },
  })

  const remove = useMutation({
    mutationFn: () => disconnect(),
    onSuccess: () => {
      setDeviceAuth(null)
      setDeviceDeadlineMs(0)
      setDeviceError('')
      applyStatus(emptyStatus(data?.Enabled ?? false))
      setFeedback(t(`${providerKey}.disconnected`))
    },
  })

  const startDevice = useMutation({
    mutationFn: () =>
      startDeviceAuth({
        ClientId: clientId.trim(),
        ...(supportsClientSecret && clientSecret.trim() ? { ClientSecret: clientSecret.trim() } : {}),
        ScrobblePlayback: scrobble,
        SyncWatched: watched,
      }),
    onSuccess: (resp) => {
      setFeedback('')
      setDeviceError('')
      setDeviceAuth(resp)
      const ttlSec = Math.max(30, Math.min(resp.ExpiresIn || 600, 3600))
      setDeviceDeadlineMs(Date.now() + ttlSec * 1000)
      setPollIntervalSec(Math.max(5, resp.Interval || 5))
    },
  })

  useEffect(() => {
    if (!deviceAuth || !data?.Enabled) return
    let cancelled = false
    let inFlight = false
    let consecutiveErrors = 0
    const timer = window.setInterval(async () => {
      if (inFlight || cancelled) return
      if (deviceDeadlineMs > 0 && Date.now() >= deviceDeadlineMs) {
        setDeviceAuth(null)
        setDeviceDeadlineMs(0)
        setDeviceError(t(`${providerKey}.deviceExpired`))
        return
      }
      inFlight = true
      try {
        const res = await pollDeviceTokenRef.current()
        if (cancelled) return
        consecutiveErrors = 0
        if (res.Status === 'authorized') {
          setDeviceAuth(null)
          setDeviceDeadlineMs(0)
          setDeviceError('')
          setFeedback(t(`${providerKey}.authorized`))
          await queryClient.invalidateQueries({ queryKey: ['user', userId, providerKey] })
        } else if (res.Status === 'pending') {
          setDeviceError('')
        } else if (res.Status === 'slow_down') {
          setDeviceError('')
          setPollIntervalSec((prev) => Math.min(prev + 5, 30))
        } else if (res.Status === 'expired') {
          setDeviceAuth(null)
          setDeviceDeadlineMs(0)
          setDeviceError(t(`${providerKey}.deviceExpired`))
        } else if (res.Status === 'denied') {
          setDeviceAuth(null)
          setDeviceDeadlineMs(0)
          setDeviceError(t(`${providerKey}.deviceDenied`))
        }
      } catch (err) {
        if (!cancelled) {
          consecutiveErrors += 1
          const isAuthFatal = err instanceof ApiError && (err.status === 401 || err.status === 403)
          setDeviceError(err instanceof Error ? err.message : t(`${providerKey}.deviceFailed`))
          if (isAuthFatal || consecutiveErrors >= 3) {
            setDeviceAuth(null)
            setDeviceDeadlineMs(0)
          }
        }
      } finally {
        inFlight = false
      }
    }, pollIntervalSec * 1000)

    return () => {
      cancelled = true
      window.clearInterval(timer)
    }
  }, [deviceAuth, deviceDeadlineMs, data?.Enabled, pollIntervalSec, providerKey, queryClient, t, userId])

  const pending = save.isPending || remove.isPending || startDevice.isPending
  const error = save.error || remove.error || startDevice.error
  const canSave =
    Boolean(data?.Enabled) &&
    !pending &&
    Boolean(clientId.trim()) &&
    (Boolean(token.trim()) ||
      Boolean(data?.AccessTokenConfigured && clientId.trim() === data.ClientId))
  const canStartDevice = Boolean(data?.Enabled) && !pending && Boolean(clientId.trim())
  const verifyHref = safeExternalHttpsUrl(
    deviceAuth?.VerificationUrlComplete || deviceAuth?.VerificationUrl,
  )

  return (
    <section className="rounded-2xl border border-white/10 bg-zinc-950/70 p-6 backdrop-blur-md">
      <div className="mb-3 flex flex-wrap items-center gap-2">
        <Link2 className={`h-4 w-4 ${accentClass}`} />
        <h2 className="text-base font-semibold text-white">{t(`${providerKey}.title`)}</h2>
        {data?.Configured && (
          <span className="text-xs text-emerald-400">{t(`${providerKey}.configured`)}</span>
        )}
        {data?.Configured && data?.RefreshTokenConfigured && (
          <span className="inline-flex items-center gap-1 rounded-full border border-emerald-500/20 bg-emerald-500/10 px-2 py-0.5 text-[11px] text-emerald-300">
            <RefreshCw className="h-3 w-3" />
            {t(`${providerKey}.autoRefresh`)}
          </span>
        )}
      </div>
      <p className="mb-4 text-xs leading-relaxed text-zinc-400">{t(`${providerKey}.description`)}</p>
      {isLoading ? (
        <Loader2 className="h-5 w-5 animate-spin text-zinc-400" />
      ) : isError ? (
        <button type="button" onClick={() => refetch()} className="text-sm text-amber-400">
          {t(`${providerKey}.retry`)}
        </button>
      ) : (
        <form
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault()
            if (canSave) {
              setFeedback('')
              setDeviceError('')
              save.reset()
              remove.reset()
              startDevice.reset()
              save.mutate()
            }
          }}
        >
          {!data?.Enabled && <p className="text-xs text-amber-300">{t(`${providerKey}.disabled`)}</p>}
          <fieldset disabled={!data?.Enabled || pending} className="space-y-3 disabled:opacity-50">
            <label className="block space-y-1.5 text-xs text-zinc-300">
              <span>Client ID</span>
              <input
                value={clientId}
                onChange={(e) => setClientId(e.target.value)}
                autoComplete="off"
                maxLength={256}
                className={`w-full rounded-xl border border-white/10 bg-white/[0.04] px-3.5 py-2.5 font-mono text-sm text-zinc-100 outline-none ${focusClass}`}
              />
            </label>
            {supportsClientSecret && (
              <label className="block space-y-1.5 text-xs text-zinc-300">
                <span>{t(`${providerKey}.clientSecretLabel`)}</span>
                <input
                  type="password"
                  autoComplete="new-password"
                  value={clientSecret}
                  maxLength={4096}
                  onChange={(e) => setClientSecret(e.target.value)}
                  placeholder={
                    data?.ClientSecretConfigured
                      ? t(`${providerKey}.keepClientSecret`)
                      : t(`${providerKey}.clientSecretPlaceholder`)
                  }
                  className={`w-full rounded-xl border border-white/10 bg-white/[0.04] px-3.5 py-2.5 font-mono text-sm text-zinc-100 outline-none ${focusClass}`}
                />
              </label>
            )}
            <label className="block space-y-1.5 text-xs text-zinc-300">
              <span>Access Token</span>
              <input
                type="password"
                autoComplete="new-password"
                value={token}
                maxLength={4096}
                onChange={(e) => setToken(e.target.value)}
                placeholder={
                  data?.AccessTokenConfigured
                    ? t(`${providerKey}.keepToken`)
                    : t(`${providerKey}.tokenPlaceholder`)
                }
                className={`w-full rounded-xl border border-white/10 bg-white/[0.04] px-3.5 py-2.5 font-mono text-sm text-zinc-100 outline-none ${focusClass}`}
              />
            </label>
            <p className="text-xs leading-relaxed text-zinc-500">
              {t(`${providerKey}.credentialsHelp`)}
            </p>
            <label className="flex items-center gap-2 text-sm text-zinc-300">
              <input
                type="checkbox"
                checked={scrobble}
                onChange={(e) => setScrobble(e.target.checked)}
              />
              {t(`${providerKey}.scrobble`)}
            </label>
            <label className="flex items-center gap-2 text-sm text-zinc-300">
              <input
                type="checkbox"
                checked={watched}
                onChange={(e) => setWatched(e.target.checked)}
              />
              {t(`${providerKey}.watched`)}
            </label>
          </fieldset>

          {deviceAuth && (
            <div className="space-y-3 rounded-xl border border-white/15 bg-white/[0.04] p-4">
              <div className="flex items-center justify-between gap-2">
                <div className="flex items-center gap-2 text-xs font-medium text-zinc-200">
                  <Loader2 className="h-3.5 w-3.5 animate-spin text-amber-400" />
                  <span>{t(`${providerKey}.deviceWaiting`)}</span>
                </div>
                <button
                  type="button"
                  onClick={() => setDeviceAuth(null)}
                  className="inline-flex items-center gap-1 rounded-lg px-2 py-1 text-xs text-zinc-400 hover:bg-white/10 hover:text-zinc-200"
                >
                  <X className="h-3.5 w-3.5" />
                  {t(`${providerKey}.deviceCancel`)}
                </button>
              </div>
              <div className="flex flex-wrap items-center gap-3">
                <code className="rounded-lg border border-white/15 bg-black/40 px-3 py-1.5 font-mono text-base font-bold tracking-widest text-white">
                  {deviceAuth.UserCode}
                </code>
                {verifyHref && (
                  <a
                    href={verifyHref}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="inline-flex items-center gap-1.5 rounded-lg border border-white/15 bg-white/5 px-3 py-1.5 text-xs font-medium text-zinc-100 hover:bg-white/10"
                  >
                    <ExternalLink className="h-3.5 w-3.5" />
                    {t(`${providerKey}.deviceOpenLink`)}
                  </a>
                )}
              </div>
              <p className="text-xs text-zinc-400">{t(`${providerKey}.deviceHint`)}</p>
            </div>
          )}

          <div className="flex flex-wrap gap-3">
            <button
              type="submit"
              disabled={!canSave}
              className={`inline-flex items-center gap-2 rounded-xl px-4 py-2 text-sm font-semibold text-white disabled:opacity-50 ${buttonClass}`}
            >
              {save.isPending && <Loader2 className="h-4 w-4 animate-spin" />}
              {t(`${providerKey}.save`)}
            </button>
            <button
              type="button"
              disabled={!canStartDevice}
              onClick={() => {
                setFeedback('')
                setDeviceError('')
                save.reset()
                remove.reset()
                startDevice.reset()
                startDevice.mutate()
              }}
              className="inline-flex items-center gap-2 rounded-xl border border-white/15 bg-white/[0.04] px-4 py-2 text-sm font-medium text-zinc-200 hover:bg-white/10 disabled:opacity-50"
            >
              {startDevice.isPending ? (
                <Loader2 className="h-4 w-4 animate-spin" />
              ) : (
                <KeyRound className="h-4 w-4" />
              )}
              {t(`${providerKey}.deviceAuth`)}
            </button>
            {data?.Configured && (
              <button
                type="button"
                disabled={pending}
                onClick={() => {
                  setFeedback('')
                  setDeviceError('')
                  save.reset()
                  remove.reset()
                  startDevice.reset()
                  remove.mutate()
                }}
                className="inline-flex items-center gap-2 rounded-xl border border-white/10 px-4 py-2 text-sm text-zinc-300 hover:bg-white/5 disabled:opacity-50"
              >
                <Unlink className="h-4 w-4" />
                {t(`${providerKey}.disconnect`)}
              </button>
            )}
          </div>
          {feedback && (
            <p role="status" className="text-xs text-emerald-300">
              {feedback}
            </p>
          )}
          {(error || deviceError) && (
            <p role="alert" className="text-xs text-red-300">
              {deviceError || error?.message}
            </p>
          )}
        </form>
      )}
    </section>
  )
}
