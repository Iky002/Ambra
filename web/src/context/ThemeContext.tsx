import React, { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react'
import { api, getStoredAuth } from '../api/client'
import { useOptionalAuth } from './AuthContext'
import {
  applyThemeToDocument,
  clearLastStoredTheme,
  DEFAULT_THEME_ID,
  getThemeDefinition,
  getThemeStorageKey,
  loadStoredTheme,
  normalizeThemeId,
  saveStoredTheme,
  SUPPORTED_THEMES,
  THEME_LAST_STORAGE_KEY,
  type ThemeDefinition,
  type ThemeId,
} from '../theme/themes'

export interface SetThemeResult {
  ok: boolean
  error?: string
}

interface ThemeContextValue {
  themeId: ThemeId
  theme: ThemeDefinition
  themes: readonly ThemeDefinition[]
  syncing: boolean
  setTheme: (nextId: ThemeId) => Promise<SetThemeResult>
}

const ThemeContext = createContext<ThemeContextValue | null>(null)

function resolveInitialTheme(): ThemeId {
  const storedAuth = getStoredAuth()
  if (storedAuth?.userId) {
    return loadStoredTheme(storedAuth.userId) ?? DEFAULT_THEME_ID
  }
  return loadStoredTheme(null) ?? DEFAULT_THEME_ID
}

export function ThemeProvider({ children }: { children: React.ReactNode }) {
  const authCtx = useOptionalAuth()
  const authUserId = authCtx?.auth?.userId || ''
  const authAccessToken = authCtx?.auth?.accessToken || ''
  const serverUserId = authCtx?.user?.Id || ''
  const serverUITheme = authCtx?.user?.Configuration?.UITheme
  const refreshUser = authCtx?.refreshUser

  const [themeId, setThemeId] = useState<ThemeId>(() => {
    const initial = resolveInitialTheme()
    applyThemeToDocument(initial)
    return initial
  })
  const [syncing, setSyncing] = useState(false)

  const syncSeqRef = useRef(0)
  const activeUserIdRef = useRef<string>(authUserId)
  activeUserIdRef.current = authUserId
  const inFlightUserIdRef = useRef<string | null>(null)
  const pendingTaskRef = useRef<{
    userId: string
    themeId: ThemeId
    seq: number
    resolvers: Array<(res: SetThemeResult) => void>
  } | null>(null)
  const drainingRef = useRef(false)
  const prevAuthUserIdRef = useRef<string>(authUserId)

  // Always keep DOM data-theme & meta theme-color in sync with state
  useEffect(() => {
    applyThemeToDocument(themeId)
  }, [themeId])

  // Immediately isolate theme when active user changes or logs out (prevent cross-user leakage)
  useEffect(() => {
    if (prevAuthUserIdRef.current === authUserId) return
    prevAuthUserIdRef.current = authUserId
    syncSeqRef.current += 1
    if (pendingTaskRef.current) {
      for (const resolve of pendingTaskRef.current.resolvers) {
        resolve({ ok: true })
      }
      pendingTaskRef.current = null
    }
    if (!authUserId) {
      clearLastStoredTheme()
      setThemeId(DEFAULT_THEME_ID)
      return
    }
    const cached = loadStoredTheme(authUserId) ?? DEFAULT_THEME_ID
    setThemeId(cached)
  }, [authUserId])

  // Authoritative sync from server User.Configuration.UITheme once user profile is loaded
  useEffect(() => {
    if (!authUserId || !serverUserId || serverUserId !== authUserId) return
    if (
      inFlightUserIdRef.current === authUserId ||
      (pendingTaskRef.current !== null && pendingTaskRef.current.userId === authUserId)
    ) {
      return
    }
    const resolved = normalizeThemeId(serverUITheme) ?? DEFAULT_THEME_ID
    saveStoredTheme(resolved, authUserId)
    setThemeId(resolved)
  }, [authUserId, serverUserId, serverUITheme])

  // Cross-tab synchronization via storage events
  useEffect(() => {
    const onStorage = (e: StorageEvent) => {
      if (!e.key) return
      const expectedKey = authUserId ? getThemeStorageKey(authUserId) : THEME_LAST_STORAGE_KEY
      if (e.key !== expectedKey) return
      const next = normalizeThemeId(e.newValue) ?? DEFAULT_THEME_ID
      setThemeId(next)
    }
    window.addEventListener('storage', onStorage)
    return () => window.removeEventListener('storage', onStorage)
  }, [authUserId])

  const drainQueue = useCallback(async () => {
    if (drainingRef.current) return
    drainingRef.current = true
    setSyncing(true)
    try {
      while (pendingTaskRef.current) {
        const task = pendingTaskRef.current
        pendingTaskRef.current = null
        if (activeUserIdRef.current && task.userId !== activeUserIdRef.current) {
          for (const resolve of task.resolvers) {
            resolve({ ok: true })
          }
          continue
        }
        inFlightUserIdRef.current = task.userId
        try {
          await api.updateUserConfigurationPartial(task.userId, { UITheme: task.themeId })
          if (
            !pendingTaskRef.current &&
            task.seq === syncSeqRef.current &&
            task.userId === activeUserIdRef.current
          ) {
            await refreshUser?.()
          }
          for (const resolve of task.resolvers) {
            resolve({ ok: true })
          }
        } catch (err) {
          const msg = err instanceof Error ? err.message : 'failed to sync theme'
          for (const resolve of task.resolvers) {
            resolve({ ok: false, error: msg })
          }
        } finally {
          if (inFlightUserIdRef.current === task.userId) {
            inFlightUserIdRef.current = null
          }
        }
      }
    } finally {
      drainingRef.current = false
      setSyncing(false)
    }
  }, [refreshUser])

  const setTheme = useCallback(
    (rawNext: ThemeId): Promise<SetThemeResult> => {
      const nextId = normalizeThemeId(rawNext) ?? DEFAULT_THEME_ID
      const activeSession =
        authUserId && authAccessToken
          ? { userId: authUserId, accessToken: authAccessToken }
          : getStoredAuth()
      const targetUserId = activeSession?.userId || ''

      setThemeId(nextId)
      applyThemeToDocument(nextId)
      saveStoredTheme(nextId, targetUserId || null)

      if (!targetUserId || !activeSession?.accessToken) {
        return Promise.resolve({ ok: true })
      }

      const seq = ++syncSeqRef.current
      return new Promise<SetThemeResult>((resolve) => {
        if (pendingTaskRef.current && pendingTaskRef.current.userId === targetUserId) {
          pendingTaskRef.current.themeId = nextId
          pendingTaskRef.current.seq = seq
          pendingTaskRef.current.resolvers.push(resolve)
        } else {
          if (pendingTaskRef.current) {
            for (const prevResolve of pendingTaskRef.current.resolvers) {
              prevResolve({ ok: true })
            }
          }
          pendingTaskRef.current = {
            userId: targetUserId,
            themeId: nextId,
            seq,
            resolvers: [resolve],
          }
        }
        void drainQueue()
      })
    },
    [authUserId, authAccessToken, drainQueue],
  )

  const theme = useMemo(() => getThemeDefinition(themeId), [themeId])

  const value = useMemo<ThemeContextValue>(
    () => ({
      themeId,
      theme,
      themes: SUPPORTED_THEMES,
      syncing,
      setTheme,
    }),
    [themeId, theme, syncing, setTheme],
  )

  return <ThemeContext.Provider value={value}>{children}</ThemeContext.Provider>
}

export function useTheme(): ThemeContextValue {
  const ctx = useContext(ThemeContext)
  if (ctx) return ctx
  // Safe fallback for isolated unit tests rendering Layout/ProfilePage without ThemeProvider
  const fallbackId = resolveInitialTheme()
  return {
    themeId: fallbackId,
    theme: getThemeDefinition(fallbackId),
    themes: SUPPORTED_THEMES,
    syncing: false,
    setTheme: async (nextId: ThemeId) => {
      const normalized = normalizeThemeId(nextId) ?? DEFAULT_THEME_ID
      applyThemeToDocument(normalized)
      const session = getStoredAuth()
      saveStoredTheme(normalized, session?.userId || null)
      if (session?.userId && session.accessToken) {
        try {
          await api.updateUserConfigurationPartial(session.userId, { UITheme: normalized })
          return { ok: true }
        } catch (err) {
          return { ok: false, error: err instanceof Error ? err.message : 'failed to sync theme' }
        }
      }
      return { ok: true }
    },
  }
}
