import { useRef, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  AlertTriangle,
  Loader2,
  Puzzle,
  RefreshCw,
  RotateCcw,
  SlidersHorizontal,
  Trash2,
} from 'lucide-react'
import { api, embyFetch } from '../../api/client'
import type { PluginInfo } from '../../api/types'
import { QueryErrorState } from '../../components/QueryErrorState'
import { useI18n } from '../../i18n/I18nContext'
import { AdminModal, adminLabel, FeedbackBanner, ToggleSwitch } from './adminUtils'

export const MASKED_PLUGIN_SECRET = '********'

function resolveSecretForSubmit(input: string, configured: boolean, cleared: boolean): string {
  const trimmed = input.trim()
  if (trimmed !== '') return trimmed
  if (cleared) return ''
  if (configured) return MASKED_PLUGIN_SECRET
  return ''
}

const KIND_KEY_MAP: Record<string, string> = {
  metadata: 'admin.plugins.kindMetadata',
  image: 'admin.plugins.kindImage',
  subtitle: 'admin.plugins.kindSubtitle',
  stream: 'admin.plugins.kindStream',
  notifier: 'admin.plugins.kindNotifier',
}

const TMDB_LANGUAGES = [
  { value: 'zh-CN', label: '简体中文 (zh-CN)' },
  { value: 'zh-TW', label: '繁體中文 (zh-TW)' },
  { value: 'en-US', label: 'English (en-US)' },
  { value: 'ja-JP', label: '日本語 (ja-JP)' },
  { value: 'ko-KR', label: '한국어 (ko-KR)' },
  { value: 'es-ES', label: 'Español (es-ES)' },
  { value: 'de-DE', label: 'Deutsch (de-DE)' },
  { value: 'fr-FR', label: 'Français (fr-FR)' },
  { value: 'pt-BR', label: 'Português (pt-BR)' },
  { value: 'th-TH', label: 'ไทย (th-TH)' },
]

const TVDB_LANGUAGES = TMDB_LANGUAGES

export const DEFAULT_OPENSUBTITLES_BASE_URL = 'https://api.opensubtitles.com/api/v1'
export const DEFAULT_ASSRT_BASE_URL = 'https://api.assrt.net/v1'
export const DEFAULT_ZIMUKU_BASE_URL = 'https://srtku.com'
export const DEFAULT_SUBHD_BASE_URL = 'https://subhd.tv'
export const DEFAULT_DOUBAN_BASE_URL = 'https://frodo.douban.com/api/v2'
export const DEFAULT_BANGUMI_BASE_URL = 'https://api.bgm.tv/v0'
export const DEFAULT_FANART_BASE_URL = 'https://webservice.fanart.tv/v3'
const DEFAULT_TMDB_BASE_URL = 'https://api.themoviedb.org/3'
const DEFAULT_TVDB_BASE_URL = 'https://api4.thetvdb.com/v4'

function parseUrlOriginParts(raw: string): { host: string; protocol: string } {
  const trimmed = raw.trim()
  if (!trimmed) return { host: '', protocol: '' }
  try {
    const parsed = new URL(trimmed)
    return {
      host: parsed.host.toLowerCase(),
      protocol: parsed.protocol.toLowerCase(),
    }
  } catch {
    return {
      host: trimmed.toLowerCase(),
      protocol: '',
    }
  }
}

export function hasOriginOrSchemeDowngradeChanged(prevUrl: string, nextUrl: string): boolean {
  const prev = parseUrlOriginParts(prevUrl)
  const next = parseUrlOriginParts(nextUrl)
  if (prev.host !== next.host) return true
  if (prev.protocol === 'https:' && next.protocol === 'http:') return true
  return false
}

const SUBTITLE_PROVIDER_CONFIG_KEYS = [
  'api_key',
  'ApiKey',
  'opensubtitles_api_key',
  'username',
  'Username',
  'password',
  'Password',
  'token',
  'Token',
  'cookie',
  'Cookie',
  'base_url',
  'BaseURL',
  'BaseUrl',
] as const

function pickNonEmptyString(cfg: Record<string, unknown>, keys: readonly string[]): string {
  for (const k of keys) {
    const val = cfg[k]
    if (typeof val === 'string' && val.length > 0) {
      return val
    }
  }
  return ''
}

export function isOpenSubtitlesPlugin(p: PluginInfo | null): boolean {
  if (!p) return false
  return (
    p.Id === 'ambra.builtin.opensubtitles' ||
    `${p.Id} ${p.Name}`.toLowerCase().includes('opensubtitles')
  )
}

export function isAssrtPlugin(p: PluginInfo | null): boolean {
  if (!p) return false
  return p.Id === 'ambra.builtin.assrt' || `${p.Id} ${p.Name}`.toLowerCase().includes('assrt')
}

export function isZimukuPlugin(p: PluginInfo | null): boolean {
  if (!p) return false
  return p.Id === 'ambra.builtin.zimuku' || `${p.Id} ${p.Name}`.toLowerCase().includes('zimuku')
}

export function isSubhdPlugin(p: PluginInfo | null): boolean {
  if (!p) return false
  return p.Id === 'ambra.builtin.subhd' || `${p.Id} ${p.Name}`.toLowerCase().includes('subhd')
}

export function isDoubanPlugin(p: PluginInfo | null): boolean {
  if (!p) return false
  return p.Id === 'ambra.builtin.douban' || `${p.Id} ${p.Name}`.toLowerCase().includes('douban')
}

export function isBangumiPlugin(p: PluginInfo | null): boolean {
  if (!p) return false
  return p.Id === 'ambra.builtin.bangumi' || `${p.Id} ${p.Name}`.toLowerCase().includes('bangumi')
}

export function isFanartPlugin(p: PluginInfo | null): boolean {
  if (!p) return false
  return p.Id === 'ambra.builtin.fanart' || `${p.Id} ${p.Name}`.toLowerCase().includes('fanart')
}

interface SecretInputFieldProps {
  id: string
  label: string
  value: string
  configured: boolean
  cleared: boolean
  emptyPlaceholder: string
  configuredPlaceholder: string
  clearedPlaceholder: string
  clearLabel: string
  undoClearLabel: string
  onChange: (value: string) => void
  onClear: () => void
  onUndoClear: () => void
}

function SecretInputField({
  id,
  label,
  value,
  configured,
  cleared,
  emptyPlaceholder,
  configuredPlaceholder,
  clearedPlaceholder,
  clearLabel,
  undoClearLabel,
  onChange,
  onClear,
  onUndoClear,
}: SecretInputFieldProps) {
  return (
    <div>
      <div className="mb-1.5 flex items-center justify-between gap-2">
        <label htmlFor={id} className="block text-xs font-medium text-zinc-400">
          {label}
        </label>
        {configured && !cleared && !value.trim() && (
          <button
            type="button"
            data-testid={`${id}-clear`}
            onClick={onClear}
            className="inline-flex items-center gap-1 rounded-md border border-red-500/30 bg-red-500/10 px-2 py-0.5 text-[11px] font-medium text-red-300 transition-colors hover:bg-red-500/20"
          >
            <Trash2 className="h-3 w-3" />
            <span>{clearLabel}</span>
          </button>
        )}
        {cleared && (
          <button
            type="button"
            data-testid={`${id}-undo-clear`}
            onClick={onUndoClear}
            className="inline-flex items-center gap-1 rounded-md border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-300 transition-colors hover:bg-amber-500/20"
          >
            <RotateCcw className="h-3 w-3" />
            <span>{undoClearLabel}</span>
          </button>
        )}
      </div>
      <input
        id={id}
        type="password"
        autoComplete="new-password"
        value={value}
        onChange={(e) => onChange(e.target.value)}
        placeholder={
          cleared
            ? clearedPlaceholder
            : configured
              ? configuredPlaceholder
              : emptyPlaceholder
        }
        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
      />
    </div>
  )
}

export function PluginsTab() {
  const queryClient = useQueryClient()
  const { t, locale } = useI18n()
  const [feedback, setFeedback] = useState<{ type: 'success' | 'error'; message: string } | null>(
    null,
  )

  const [editingPlugin, setEditingPlugin] = useState<PluginInfo | null>(null)
  const [configLoading, setConfigLoading] = useState(false)
  const [configLoadError, setConfigLoadError] = useState<string | null>(null)
  const [savingConfig, setSavingConfig] = useState(false)
  const [modalError, setModalError] = useState<string | null>(null)
  const loadSeqRef = useRef(0)

  const [uninstallTarget, setUninstallTarget] = useState<PluginInfo | null>(null)
  const [uninstalling, setUninstalling] = useState(false)
  const [uninstallError, setUninstallError] = useState<string | null>(null)

  const [enabled, setEnabled] = useState(true)
  const [priority, setPriority] = useState(10)
  const [tmdbApiKey, setTmdbApiKey] = useState('')
  const [tmdbApiKeyConfigured, setTmdbApiKeyConfigured] = useState(false)
  const [tmdbApiKeyCleared, setTmdbApiKeyCleared] = useState(false)
  const [tmdbLanguage, setTmdbLanguage] = useState('zh-CN')
  const [tvdbApiKey, setTvdbApiKey] = useState('')
  const [tvdbApiKeyConfigured, setTvdbApiKeyConfigured] = useState(false)
  const [tvdbApiKeyCleared, setTvdbApiKeyCleared] = useState(false)
  const [tvdbPin, setTvdbPin] = useState('')
  const [tvdbPinConfigured, setTvdbPinConfigured] = useState(false)
  const [tvdbPinCleared, setTvdbPinCleared] = useState(false)
  const [tvdbLanguage, setTvdbLanguage] = useState('zh-CN')
  const [osApiKey, setOsApiKey] = useState('')
  const [osApiKeyConfigured, setOsApiKeyConfigured] = useState(false)
  const [osApiKeyCleared, setOsApiKeyCleared] = useState(false)
  const [osUsername, setOsUsername] = useState('')
  const [osPassword, setOsPassword] = useState('')
  const [osPasswordConfigured, setOsPasswordConfigured] = useState(false)
  const [osPasswordCleared, setOsPasswordCleared] = useState(false)
  const [osBaseUrl, setOsBaseUrl] = useState(DEFAULT_OPENSUBTITLES_BASE_URL)
  const [assrtToken, setAssrtToken] = useState('')
  const [assrtTokenConfigured, setAssrtTokenConfigured] = useState(false)
  const [assrtTokenCleared, setAssrtTokenCleared] = useState(false)
  const [assrtBaseUrl, setAssrtBaseUrl] = useState(DEFAULT_ASSRT_BASE_URL)
  const [zimukuBaseUrl, setZimukuBaseUrl] = useState(DEFAULT_ZIMUKU_BASE_URL)
  const [zimukuCookie, setZimukuCookie] = useState('')
  const [zimukuCookieConfigured, setZimukuCookieConfigured] = useState(false)
  const [zimukuCookieCleared, setZimukuCookieCleared] = useState(false)
  const [subhdBaseUrl, setSubhdBaseUrl] = useState(DEFAULT_SUBHD_BASE_URL)
  const [subhdToken, setSubhdToken] = useState('')
  const [subhdTokenConfigured, setSubhdTokenConfigured] = useState(false)
  const [subhdTokenCleared, setSubhdTokenCleared] = useState(false)
  const [subhdCookie, setSubhdCookie] = useState('')
  const [subhdCookieConfigured, setSubhdCookieConfigured] = useState(false)
  const [subhdCookieCleared, setSubhdCookieCleared] = useState(false)
  const [doubanBaseUrl, setDoubanBaseUrl] = useState(DEFAULT_DOUBAN_BASE_URL)
  const [doubanApiKey, setDoubanApiKey] = useState('')
  const [doubanApiKeyConfigured, setDoubanApiKeyConfigured] = useState(false)
  const [doubanApiKeyCleared, setDoubanApiKeyCleared] = useState(false)
  const [doubanCookie, setDoubanCookie] = useState('')
  const [doubanCookieConfigured, setDoubanCookieConfigured] = useState(false)
  const [doubanCookieCleared, setDoubanCookieCleared] = useState(false)
  const [bangumiBaseUrl, setBangumiBaseUrl] = useState(DEFAULT_BANGUMI_BASE_URL)
  const [bangumiAccessToken, setBangumiAccessToken] = useState('')
  const [bangumiAccessTokenConfigured, setBangumiAccessTokenConfigured] = useState(false)
  const [bangumiAccessTokenCleared, setBangumiAccessTokenCleared] = useState(false)
  const [fanartBaseUrl, setFanartBaseUrl] = useState(DEFAULT_FANART_BASE_URL)
  const [fanartApiKey, setFanartApiKey] = useState('')
  const [fanartApiKeyConfigured, setFanartApiKeyConfigured] = useState(false)
  const [fanartApiKeyCleared, setFanartApiKeyCleared] = useState(false)
  const [fanartClientKey, setFanartClientKey] = useState('')
  const [fanartClientKeyConfigured, setFanartClientKeyConfigured] = useState(false)
  const [fanartClientKeyCleared, setFanartClientKeyCleared] = useState(false)
  const [initialBaseUrl, setInitialBaseUrl] = useState('')
  const [enable302, setEnable302] = useState(true)
  const [strmLoopbackHosts, setStrmLoopbackHosts] = useState('')
  const [extraJson, setExtraJson] = useState('{}')

  const {
    data: plugins = [],
    isLoading,
    isFetching,
    isError,
    error,
    refetch,
  } = useQuery({
    queryKey: ['admin', 'plugins'],
    queryFn: () => api.getPlugins(),
  })

  const isTmdbPlugin = (p: PluginInfo | null) =>
    Boolean(p && `${p.Id} ${p.Name}`.toLowerCase().includes('tmdb'))

  const isTvdbPlugin = (p: PluginInfo | null) =>
    Boolean(p && `${p.Id} ${p.Name}`.toLowerCase().includes('tvdb'))

  const isTraktPlugin = (p: PluginInfo | null) =>
    Boolean(p && `${p.Id} ${p.Name}`.toLowerCase().includes('trakt'))

  const isStrmPlugin = (p: PluginInfo | null) =>
    Boolean(p && `${p.Id} ${p.Name}`.toLowerCase().includes('strm'))

  const resolveDefaultBaseUrl = (p: PluginInfo | null): string => {
    if (isOpenSubtitlesPlugin(p)) return DEFAULT_OPENSUBTITLES_BASE_URL
    if (isAssrtPlugin(p)) return DEFAULT_ASSRT_BASE_URL
    if (isZimukuPlugin(p)) return DEFAULT_ZIMUKU_BASE_URL
    if (isSubhdPlugin(p)) return DEFAULT_SUBHD_BASE_URL
    if (isDoubanPlugin(p)) return DEFAULT_DOUBAN_BASE_URL
    if (isBangumiPlugin(p)) return DEFAULT_BANGUMI_BASE_URL
    if (isFanartPlugin(p)) return DEFAULT_FANART_BASE_URL
    if (isTmdbPlugin(p)) return DEFAULT_TMDB_BASE_URL
    if (isTvdbPlugin(p)) return DEFAULT_TVDB_BASE_URL
    return ''
  }

  const closeConfigModal = () => {
    loadSeqRef.current += 1
    setEditingPlugin(null)
    setConfigLoading(false)
    setConfigLoadError(null)
    setModalError(null)
  }

  const openConfigModal = async (plugin: PluginInfo) => {
    const seq = ++loadSeqRef.current
    setEditingPlugin(plugin)
    setConfigLoadError(null)
    setModalError(null)
    setEnabled(plugin.Enabled !== false)
    setPriority(plugin.Priority ?? 10)
    setTmdbApiKey('')
    setTmdbApiKeyConfigured(false)
    setTmdbApiKeyCleared(false)
    setTmdbLanguage('zh-CN')
    setTvdbApiKey('')
    setTvdbApiKeyConfigured(false)
    setTvdbApiKeyCleared(false)
    setTvdbPin('')
    setTvdbPinConfigured(false)
    setTvdbPinCleared(false)
    setTvdbLanguage('zh-CN')
    setOsApiKey('')
    setOsApiKeyConfigured(false)
    setOsApiKeyCleared(false)
    setOsUsername('')
    setOsPassword('')
    setOsPasswordConfigured(false)
    setOsPasswordCleared(false)
    setOsBaseUrl(DEFAULT_OPENSUBTITLES_BASE_URL)
    setAssrtToken('')
    setAssrtTokenConfigured(false)
    setAssrtTokenCleared(false)
    setAssrtBaseUrl(DEFAULT_ASSRT_BASE_URL)
    setZimukuBaseUrl(DEFAULT_ZIMUKU_BASE_URL)
    setZimukuCookie('')
    setZimukuCookieConfigured(false)
    setZimukuCookieCleared(false)
    setSubhdBaseUrl(DEFAULT_SUBHD_BASE_URL)
    setSubhdToken('')
    setSubhdTokenConfigured(false)
    setSubhdTokenCleared(false)
    setSubhdCookie('')
    setSubhdCookieConfigured(false)
    setSubhdCookieCleared(false)
    setDoubanBaseUrl(DEFAULT_DOUBAN_BASE_URL)
    setDoubanApiKey('')
    setDoubanApiKeyConfigured(false)
    setDoubanApiKeyCleared(false)
    setDoubanCookie('')
    setDoubanCookieConfigured(false)
    setDoubanCookieCleared(false)
    setBangumiBaseUrl(DEFAULT_BANGUMI_BASE_URL)
    setBangumiAccessToken('')
    setBangumiAccessTokenConfigured(false)
    setBangumiAccessTokenCleared(false)
    setFanartBaseUrl(DEFAULT_FANART_BASE_URL)
    setFanartApiKey('')
    setFanartApiKeyConfigured(false)
    setFanartApiKeyCleared(false)
    setFanartClientKey('')
    setFanartClientKeyConfigured(false)
    setFanartClientKeyCleared(false)
    setInitialBaseUrl(resolveDefaultBaseUrl(plugin))
    setEnable302(true)
    setStrmLoopbackHosts('')
    setExtraJson('{}')
    setConfigLoading(true)

    try {
      const cfg = await api.getPluginConfiguration(plugin.Id)
      if (seq !== loadSeqRef.current) return
      if (cfg && typeof cfg === 'object') {
        if (typeof cfg.enabled === 'boolean') setEnabled(cfg.enabled)
        else if (typeof cfg.Enabled === 'boolean') setEnabled(cfg.Enabled)

        if (typeof cfg.priority === 'number') setPriority(cfg.priority)
        else if (typeof cfg.Priority === 'number') setPriority(cfg.Priority)

        const rest: Record<string, unknown> = { ...cfg }
        delete rest.Enabled
        delete rest.enabled
        delete rest.Priority
        delete rest.priority
        delete rest.Id
        delete rest.id
        delete rest.Name
        delete rest.name

        if (isTmdbPlugin(plugin)) {
          const apiKeyVal =
            (cfg.api_key as string) ||
            (cfg.ApiKey as string) ||
            (cfg.tmdb_api_key as string) ||
            (cfg.TMDBApiKey as string) ||
            ''
          if (apiKeyVal === MASKED_PLUGIN_SECRET) {
            setTmdbApiKey('')
            setTmdbApiKeyConfigured(true)
          } else if (apiKeyVal) {
            setTmdbApiKey(apiKeyVal)
          }

          const langVal =
            (cfg.language as string) ||
            (cfg.Language as string) ||
            (cfg.TMDBLanguage as string) ||
            ''
          if (langVal) setTmdbLanguage(langVal)

          const baseVal = pickNonEmptyString(cfg, ['base_url', 'BaseURL', 'BaseUrl']).trim()
          setInitialBaseUrl(baseVal || DEFAULT_TMDB_BASE_URL)

          delete rest.ApiKey
          delete rest.api_key
          delete rest.TMDBApiKey
          delete rest.tmdb_api_key
          delete rest.Language
          delete rest.language
          delete rest.TMDBLanguage
        }

        if (isTvdbPlugin(plugin)) {
          const tvdbKeyVal =
            (cfg.api_key as string) ||
            (cfg.ApiKey as string) ||
            (cfg.tvdb_api_key as string) ||
            (cfg.TVDBApiKey as string) ||
            ''
          if (tvdbKeyVal === MASKED_PLUGIN_SECRET) {
            setTvdbApiKey('')
            setTvdbApiKeyConfigured(true)
          } else if (tvdbKeyVal) {
            setTvdbApiKey(tvdbKeyVal)
          }

          const tvdbPinVal =
            (cfg.pin as string) ||
            (cfg.Pin as string) ||
            (cfg.tvdb_pin as string) ||
            (cfg.TVDBPin as string) ||
            ''
          if (tvdbPinVal === MASKED_PLUGIN_SECRET) {
            setTvdbPin('')
            setTvdbPinConfigured(true)
          } else if (tvdbPinVal) {
            setTvdbPin(tvdbPinVal)
          }

          const tvdbLangVal =
            (cfg.language as string) ||
            (cfg.Language as string) ||
            (cfg.tvdb_language as string) ||
            (cfg.TVDBLanguage as string) ||
            ''
          if (tvdbLangVal) setTvdbLanguage(tvdbLangVal)

          const baseVal = pickNonEmptyString(cfg, ['base_url', 'BaseURL', 'BaseUrl']).trim()
          setInitialBaseUrl(baseVal || DEFAULT_TVDB_BASE_URL)

          delete rest.ApiKey
          delete rest.api_key
          delete rest.Language
          delete rest.language
          delete rest.pin
          delete rest.Pin
          delete rest.tvdb_pin
          delete rest.TVDBPin
          delete rest.tvdb_api_key
          delete rest.TVDBApiKey
          delete rest.tvdb_language
          delete rest.TVDBLanguage
        }

        if (isOpenSubtitlesPlugin(plugin)) {
          const keyVal = pickNonEmptyString(cfg, ['api_key', 'ApiKey', 'opensubtitles_api_key'])
          if (keyVal === MASKED_PLUGIN_SECRET) {
            setOsApiKey('')
            setOsApiKeyConfigured(true)
          } else if (keyVal) {
            setOsApiKey(keyVal)
          }

          const userVal = pickNonEmptyString(cfg, ['username', 'Username'])
          if (userVal) setOsUsername(userVal)

          const passVal = pickNonEmptyString(cfg, ['password', 'Password'])
          if (passVal === MASKED_PLUGIN_SECRET) {
            setOsPassword('')
            setOsPasswordConfigured(true)
          } else if (passVal) {
            setOsPassword(passVal)
          }

          const baseVal = pickNonEmptyString(cfg, ['base_url', 'BaseURL', 'BaseUrl']).trim()
          const resolvedBase = baseVal || DEFAULT_OPENSUBTITLES_BASE_URL
          setOsBaseUrl(resolvedBase)
          setInitialBaseUrl(resolvedBase)

          for (const k of SUBTITLE_PROVIDER_CONFIG_KEYS) delete rest[k]
        }

        if (isAssrtPlugin(plugin)) {
          const tokenVal = pickNonEmptyString(cfg, ['token', 'Token', 'api_key', 'ApiKey'])
          if (tokenVal === MASKED_PLUGIN_SECRET) {
            setAssrtToken('')
            setAssrtTokenConfigured(true)
          } else if (tokenVal) {
            setAssrtToken(tokenVal)
          }

          const baseVal = pickNonEmptyString(cfg, ['base_url', 'BaseURL', 'BaseUrl']).trim()
          const resolvedBase = baseVal || DEFAULT_ASSRT_BASE_URL
          setAssrtBaseUrl(resolvedBase)
          setInitialBaseUrl(resolvedBase)

          for (const k of SUBTITLE_PROVIDER_CONFIG_KEYS) delete rest[k]
        }

        if (isZimukuPlugin(plugin)) {
          const baseVal = pickNonEmptyString(cfg, ['base_url', 'BaseURL', 'BaseUrl']).trim()
          const resolvedBase = baseVal || DEFAULT_ZIMUKU_BASE_URL
          setZimukuBaseUrl(resolvedBase)
          setInitialBaseUrl(resolvedBase)

          const cookieVal = pickNonEmptyString(cfg, ['cookie', 'Cookie'])
          if (cookieVal === MASKED_PLUGIN_SECRET) {
            setZimukuCookie('')
            setZimukuCookieConfigured(true)
          } else if (cookieVal) {
            setZimukuCookie(cookieVal)
          }

          for (const k of SUBTITLE_PROVIDER_CONFIG_KEYS) delete rest[k]
        }

        if (isSubhdPlugin(plugin)) {
          const baseVal = pickNonEmptyString(cfg, ['base_url', 'BaseURL', 'BaseUrl']).trim()
          const resolvedBase = baseVal || DEFAULT_SUBHD_BASE_URL
          setSubhdBaseUrl(resolvedBase)
          setInitialBaseUrl(resolvedBase)

          const tokenVal = pickNonEmptyString(cfg, ['token', 'Token', 'api_key', 'ApiKey'])
          if (tokenVal === MASKED_PLUGIN_SECRET) {
            setSubhdToken('')
            setSubhdTokenConfigured(true)
          } else if (tokenVal) {
            setSubhdToken(tokenVal)
          }

          const cookieVal = pickNonEmptyString(cfg, ['cookie', 'Cookie'])
          if (cookieVal === MASKED_PLUGIN_SECRET) {
            setSubhdCookie('')
            setSubhdCookieConfigured(true)
          } else if (cookieVal) {
            setSubhdCookie(cookieVal)
          }

          for (const k of SUBTITLE_PROVIDER_CONFIG_KEYS) delete rest[k]
        }

        if (isDoubanPlugin(plugin)) {
          const baseVal = pickNonEmptyString(cfg, ['base_url', 'BaseURL', 'BaseUrl']).trim()
          const resolvedBase = baseVal || DEFAULT_DOUBAN_BASE_URL
          setDoubanBaseUrl(resolvedBase)
          setInitialBaseUrl(resolvedBase)

          const keyVal = pickNonEmptyString(cfg, ['api_key', 'ApiKey', 'douban_api_key'])
          if (keyVal === MASKED_PLUGIN_SECRET) {
            setDoubanApiKey('')
            setDoubanApiKeyConfigured(true)
          } else if (keyVal) {
            setDoubanApiKey(keyVal)
          }

          const cookieVal = pickNonEmptyString(cfg, ['cookie', 'Cookie'])
          if (cookieVal === MASKED_PLUGIN_SECRET) {
            setDoubanCookie('')
            setDoubanCookieConfigured(true)
          } else if (cookieVal) {
            setDoubanCookie(cookieVal)
          }

          delete rest.base_url
          delete rest.BaseURL
          delete rest.BaseUrl
          delete rest.api_key
          delete rest.ApiKey
          delete rest.douban_api_key
          delete rest.cookie
          delete rest.Cookie
        }

        if (isBangumiPlugin(plugin)) {
          const baseVal = pickNonEmptyString(cfg, ['base_url', 'BaseURL', 'BaseUrl']).trim()
          const resolvedBase = baseVal || DEFAULT_BANGUMI_BASE_URL
          setBangumiBaseUrl(resolvedBase)
          setInitialBaseUrl(resolvedBase)

          const tokenVal = pickNonEmptyString(cfg, [
            'access_token',
            'AccessToken',
            'token',
            'Token',
            'api_key',
            'ApiKey',
          ])
          if (tokenVal === MASKED_PLUGIN_SECRET) {
            setBangumiAccessToken('')
            setBangumiAccessTokenConfigured(true)
          } else if (tokenVal) {
            setBangumiAccessToken(tokenVal)
          }

          delete rest.base_url
          delete rest.BaseURL
          delete rest.BaseUrl
          delete rest.access_token
          delete rest.AccessToken
          delete rest.token
          delete rest.Token
          delete rest.api_key
          delete rest.ApiKey
        }

        if (isFanartPlugin(plugin)) {
          const baseVal = pickNonEmptyString(cfg, ['base_url', 'BaseURL', 'BaseUrl']).trim()
          const resolvedBase = baseVal || DEFAULT_FANART_BASE_URL
          setFanartBaseUrl(resolvedBase)
          setInitialBaseUrl(resolvedBase)

          const apiKeyVal = pickNonEmptyString(cfg, ['api_key', 'ApiKey', 'fanart_api_key'])
          if (apiKeyVal === MASKED_PLUGIN_SECRET) {
            setFanartApiKey('')
            setFanartApiKeyConfigured(true)
          } else if (apiKeyVal) {
            setFanartApiKey(apiKeyVal)
          }

          const clientKeyVal = pickNonEmptyString(cfg, [
            'client_key',
            'ClientKey',
            'fanart_client_key',
          ])
          if (clientKeyVal === MASKED_PLUGIN_SECRET) {
            setFanartClientKey('')
            setFanartClientKeyConfigured(true)
          } else if (clientKeyVal) {
            setFanartClientKey(clientKeyVal)
          }

          delete rest.base_url
          delete rest.BaseURL
          delete rest.BaseUrl
          delete rest.api_key
          delete rest.ApiKey
          delete rest.fanart_api_key
          delete rest.client_key
          delete rest.ClientKey
          delete rest.fanart_client_key
        }

        if (isStrmPlugin(plugin)) {
          if (typeof cfg.enable_302 === 'boolean') setEnable302(cfg.enable_302)
          else if (typeof cfg.Enable302 === 'boolean') setEnable302(cfg.Enable302)

          const rawHosts = cfg.allowed_loopback_hosts ?? cfg.AllowedLoopbackHosts
          if (Array.isArray(rawHosts)) {
            setStrmLoopbackHosts(
              rawHosts
                .map((h) => (typeof h === 'string' ? h.trim() : ''))
                .filter(Boolean)
                .join('\n'),
            )
          } else if (typeof rawHosts === 'string') {
            setStrmLoopbackHosts(rawHosts.trim())
          } else {
            setStrmLoopbackHosts('')
          }

          delete rest.Enable302
          delete rest.enable_302
          delete rest.allowed_loopback_hosts
          delete rest.AllowedLoopbackHosts
        }

        if (isTraktPlugin(plugin)) {
          delete rest.client_id
          delete rest.ClientId
          delete rest.ClientID
          delete rest.access_token
          delete rest.AccessToken
          delete rest.scrobble_playback
          delete rest.ScrobblePlayback
          delete rest.sync_watched
          delete rest.SyncWatched
        }
        if (
          !isTmdbPlugin(plugin) &&
          !isTvdbPlugin(plugin) &&
          !isOpenSubtitlesPlugin(plugin) &&
          !isAssrtPlugin(plugin) &&
          !isZimukuPlugin(plugin) &&
          !isSubhdPlugin(plugin) &&
          !isDoubanPlugin(plugin) &&
          !isBangumiPlugin(plugin) &&
          !isFanartPlugin(plugin)
        ) {
          const baseVal = pickNonEmptyString(cfg, ['base_url', 'BaseURL', 'BaseUrl']).trim()
          if (baseVal) setInitialBaseUrl(baseVal)
        }
        setExtraJson(Object.keys(rest).length > 0 ? JSON.stringify(rest, null, 2) : '{}')
      }
    } catch (err) {
      if (seq !== loadSeqRef.current) return
      setConfigLoadError(
        err instanceof Error && err.message
          ? err.message
          : adminLabel(
              t,
              locale,
              'admin.plugins.configLoadFailed',
              '无法加载插件配置',
              'Failed to load plugin configuration',
            ),
      )
    } finally {
      if (seq === loadSeqRef.current) {
        setConfigLoading(false)
      }
    }
  }

  const currentEffectiveBaseUrl = (() => {
    if (!editingPlugin) return ''
    if (isOpenSubtitlesPlugin(editingPlugin)) {
      return osBaseUrl.trim() || DEFAULT_OPENSUBTITLES_BASE_URL
    }
    if (isAssrtPlugin(editingPlugin)) {
      return assrtBaseUrl.trim() || DEFAULT_ASSRT_BASE_URL
    }
    if (isZimukuPlugin(editingPlugin)) {
      return zimukuBaseUrl.trim() || DEFAULT_ZIMUKU_BASE_URL
    }
    if (isSubhdPlugin(editingPlugin)) {
      return subhdBaseUrl.trim() || DEFAULT_SUBHD_BASE_URL
    }
    if (isDoubanPlugin(editingPlugin)) {
      return doubanBaseUrl.trim() || DEFAULT_DOUBAN_BASE_URL
    }
    if (isBangumiPlugin(editingPlugin)) {
      return bangumiBaseUrl.trim() || DEFAULT_BANGUMI_BASE_URL
    }
    if (isFanartPlugin(editingPlugin)) {
      return fanartBaseUrl.trim() || DEFAULT_FANART_BASE_URL
    }
    if (extraJson.trim()) {
      try {
        const parsed = JSON.parse(extraJson)
        if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
          for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
            if (
              k.trim().toLowerCase().replace(/_/g, '') === 'baseurl' &&
              typeof v === 'string'
            ) {
              return v.trim() || resolveDefaultBaseUrl(editingPlugin)
            }
          }
        }
      } catch {
        // ignore transient JSON syntax errors while typing
      }
    }
    return initialBaseUrl
  })()

  const baseUrlOriginChanged = Boolean(
    editingPlugin &&
      (initialBaseUrl || currentEffectiveBaseUrl) &&
      hasOriginOrSchemeDowngradeChanged(initialBaseUrl, currentEffectiveBaseUrl),
  )

  const activeConfiguredPlaceholder = baseUrlOriginChanged
    ? t('admin.plugins.secretWillClearOnHostChangePlaceholder')
    : t('admin.plugins.secretConfiguredPlaceholder')

  const handleSaveConfig = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!editingPlugin || configLoading || configLoadError) return

    let parsedExtra: Record<string, unknown> = {}
    if (extraJson.trim()) {
      try {
        const parsed = JSON.parse(extraJson)
        if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
          parsedExtra = parsed as Record<string, unknown>
        } else {
          setModalError(t('admin.plugins.jsonMustBeObject'))
          return
        }
      } catch {
        setModalError(t('admin.plugins.jsonSyntaxError'))
        return
      }
    }

    const numericPriority = Number.isFinite(Number(priority)) ? Math.round(Number(priority)) : 0
    const payload: Record<string, unknown> = {
      ...parsedExtra,
      enabled,
      Enabled: enabled,
      priority: numericPriority,
      Priority: numericPriority,
    }

    if (isTmdbPlugin(editingPlugin)) {
      const nextTmdbKey = resolveSecretForSubmit(
        tmdbApiKey,
        tmdbApiKeyConfigured,
        tmdbApiKeyCleared || baseUrlOriginChanged,
      )
      payload.ApiKey = nextTmdbKey
      payload.api_key = nextTmdbKey
      payload.Language = tmdbLanguage
      payload.language = tmdbLanguage
    }

    if (isTvdbPlugin(editingPlugin)) {
      const nextTvdbKey = resolveSecretForSubmit(
        tvdbApiKey,
        tvdbApiKeyConfigured,
        tvdbApiKeyCleared || baseUrlOriginChanged,
      )
      const nextTvdbPin = resolveSecretForSubmit(
        tvdbPin,
        tvdbPinConfigured,
        tvdbPinCleared || baseUrlOriginChanged,
      )
      payload.ApiKey = nextTvdbKey
      payload.api_key = nextTvdbKey
      payload.Pin = nextTvdbPin
      payload.pin = nextTvdbPin
      payload.Language = tvdbLanguage
      payload.language = tvdbLanguage
    }

    if (isOpenSubtitlesPlugin(editingPlugin)) {
      payload.api_key = resolveSecretForSubmit(
        osApiKey,
        osApiKeyConfigured,
        osApiKeyCleared || baseUrlOriginChanged,
      )
      payload.username = osUsername.trim()
      payload.password = resolveSecretForSubmit(
        osPassword,
        osPasswordConfigured,
        osPasswordCleared || baseUrlOriginChanged,
      )
      payload.base_url = osBaseUrl.trim() || DEFAULT_OPENSUBTITLES_BASE_URL
    }

    if (isAssrtPlugin(editingPlugin)) {
      payload.token = resolveSecretForSubmit(
        assrtToken,
        assrtTokenConfigured,
        assrtTokenCleared || baseUrlOriginChanged,
      )
      payload.base_url = assrtBaseUrl.trim() || DEFAULT_ASSRT_BASE_URL
    }

    if (isZimukuPlugin(editingPlugin)) {
      payload.base_url = zimukuBaseUrl.trim() || DEFAULT_ZIMUKU_BASE_URL
      payload.cookie = resolveSecretForSubmit(
        zimukuCookie,
        zimukuCookieConfigured,
        zimukuCookieCleared || baseUrlOriginChanged,
      )
    }

    if (isSubhdPlugin(editingPlugin)) {
      payload.base_url = subhdBaseUrl.trim() || DEFAULT_SUBHD_BASE_URL
      payload.token = resolveSecretForSubmit(
        subhdToken,
        subhdTokenConfigured,
        subhdTokenCleared || baseUrlOriginChanged,
      )
      payload.cookie = resolveSecretForSubmit(
        subhdCookie,
        subhdCookieConfigured,
        subhdCookieCleared || baseUrlOriginChanged,
      )
    }

    if (isDoubanPlugin(editingPlugin)) {
      payload.base_url = doubanBaseUrl.trim() || DEFAULT_DOUBAN_BASE_URL
      payload.api_key = resolveSecretForSubmit(
        doubanApiKey,
        doubanApiKeyConfigured,
        doubanApiKeyCleared || baseUrlOriginChanged,
      )
      payload.cookie = resolveSecretForSubmit(
        doubanCookie,
        doubanCookieConfigured,
        doubanCookieCleared || baseUrlOriginChanged,
      )
    }

    if (isBangumiPlugin(editingPlugin)) {
      payload.base_url = bangumiBaseUrl.trim() || DEFAULT_BANGUMI_BASE_URL
      payload.access_token = resolveSecretForSubmit(
        bangumiAccessToken,
        bangumiAccessTokenConfigured,
        bangumiAccessTokenCleared || baseUrlOriginChanged,
      )
    }

    if (isFanartPlugin(editingPlugin)) {
      payload.api_key = resolveSecretForSubmit(
        fanartApiKey,
        fanartApiKeyConfigured,
        fanartApiKeyCleared || baseUrlOriginChanged,
      )
      payload.client_key = resolveSecretForSubmit(
        fanartClientKey,
        fanartClientKeyConfigured,
        fanartClientKeyCleared || baseUrlOriginChanged,
      )
      payload.base_url = fanartBaseUrl.trim() || DEFAULT_FANART_BASE_URL
    }

    if (isTraktPlugin(editingPlugin)) {
      for (const key of Object.keys(payload)) {
        if (!['Enabled', 'enabled', 'Priority', 'priority'].includes(key)) delete payload[key]
      }
    }

    if (isStrmPlugin(editingPlugin)) {
      payload.Enable302 = enable302
      payload.enable_302 = enable302
      payload.allowed_loopback_hosts = strmLoopbackHosts
        .split(/[\n,]+/)
        .map((h) => h.trim())
        .filter(Boolean)
      delete payload.AllowedLoopbackHosts
    }

    setSavingConfig(true)
    setModalError(null)
    setFeedback(null)
    try {
      await api.updatePluginConfiguration(editingPlugin.Id, payload)
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ['admin', 'plugins'] }),
        queryClient.invalidateQueries({ queryKey: ['admin', 'serverConfig'] }),
      ])
      setFeedback({
        type: 'success',
        message: t('admin.plugins.savedSuccess', { name: editingPlugin.Name }),
      })
      closeConfigModal()
    } catch (err) {
      setModalError(err instanceof Error ? err.message : t('admin.plugins.saveFailed'))
    } finally {
      setSavingConfig(false)
    }
  }

  const handleConfirmUninstall = async () => {
    if (!uninstallTarget) return
    setUninstalling(true)
    setUninstallError(null)
    setFeedback(null)
    try {
      await embyFetch<void>(`/emby/Plugins/${encodeURIComponent(uninstallTarget.Id)}`, {
        method: 'DELETE',
      })
      await queryClient.invalidateQueries({ queryKey: ['admin', 'plugins'] })
      setFeedback({
        type: 'success',
        message: t('admin.plugins.uninstalledSuccess', { name: uninstallTarget.Name }),
      })
      setUninstallTarget(null)
    } catch (err) {
      setUninstallError(err instanceof Error ? err.message : t('admin.plugins.uninstallFailed'))
    } finally {
      setUninstalling(false)
    }
  }

  return (
    <div className="space-y-6">
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h2 className="flex items-center gap-2 text-base font-semibold text-zinc-100">
            <Puzzle className="h-4 w-4 text-amber-400" />
            <span>{t('admin.pluginsTitle')}</span>
          </h2>
          <p className="mt-1 text-xs text-zinc-400">{t('admin.plugins.subtitle')}</p>
        </div>

        <button
          type="button"
          onClick={() => void refetch()}
          className="inline-flex items-center gap-1.5 rounded-lg border border-white/10 bg-white/[0.04] px-3 py-1.5 text-xs font-medium text-zinc-300 transition-colors hover:border-amber-400/40 hover:text-amber-300"
        >
          <RefreshCw className={`h-3.5 w-3.5 ${isFetching ? 'animate-spin' : ''}`} />
          <span>{t('admin.plugins.refreshList')}</span>
        </button>
      </div>

      <FeedbackBanner
        message={feedback?.message}
        type={feedback?.type}
        onClose={() => setFeedback(null)}
      />

      {isLoading ? (
        <div className="flex h-40 items-center justify-center rounded-2xl border border-white/8 bg-white/[0.02]">
          <Loader2 className="h-6 w-6 animate-spin text-amber-400" />
        </div>
      ) : isError ? (
        <QueryErrorState
          compact
          title={t('admin.plugins.loadError')}
          error={error}
          onRetry={() => void refetch()}
        />
      ) : plugins.length === 0 ? (
        <div className="rounded-2xl border border-white/8 bg-white/[0.02] py-12 text-center text-xs text-zinc-500">
          {t('admin.plugins.empty')}
        </div>
      ) : (
        <div className="grid gap-4 md:grid-cols-2">
          {plugins.map((plugin) => {
            const isEnabled = plugin.Enabled !== false
            const isExternal = plugin.BuiltIn === false
            return (
              <div
                key={plugin.Id}
                className="flex flex-col justify-between rounded-2xl border border-white/8 bg-white/[0.03] p-4 transition-colors hover:border-white/15"
              >
                <div>
                  <div className="flex items-start justify-between gap-2">
                    <div className="min-w-0">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <h3 className="truncate text-sm font-semibold text-zinc-100">
                          {plugin.Name}
                        </h3>
                        {plugin.Version && (
                          <span className="rounded bg-white/8 px-1.5 py-0.5 font-mono text-[10px] text-zinc-300">
                            v{plugin.Version}
                          </span>
                        )}
                        <span
                          className={`rounded px-1.5 py-0.5 text-[10px] font-semibold ${
                            plugin.BuiltIn !== false
                              ? 'bg-sky-500/15 text-sky-300 ring-1 ring-sky-500/30'
                              : 'bg-purple-500/15 text-purple-300 ring-1 ring-purple-500/30'
                          }`}
                        >
                          {plugin.BuiltIn !== false
                            ? t('admin.plugins.builtIn')
                            : t('admin.plugins.external')}
                        </span>
                      </div>
                      <p className="mt-0.5 font-mono text-[11px] text-zinc-500">{plugin.Id}</p>
                    </div>

                    <span
                      className={`shrink-0 rounded-full px-2 py-0.5 text-[10px] font-semibold ${
                        isEnabled
                          ? 'bg-emerald-500/15 text-emerald-300 ring-1 ring-emerald-500/30'
                          : 'bg-zinc-800 text-zinc-400 ring-1 ring-white/10'
                      }`}
                    >
                      {isEnabled
                        ? t('admin.plugins.statusEnabled')
                        : t('admin.plugins.statusDisabled')}
                    </span>
                  </div>

                  {plugin.Description && (
                    <p className="mt-2.5 text-xs leading-relaxed text-zinc-400">
                      {plugin.Description}
                    </p>
                  )}

                  <div className="mt-3 flex flex-wrap items-center gap-1.5">
                    {(plugin.Kinds || []).map((k) => {
                      const kKey = KIND_KEY_MAP[k.toLowerCase()]
                      return (
                        <span
                          key={k}
                          className="rounded-md bg-amber-500/12 px-2 py-0.5 text-[11px] font-medium text-amber-300"
                        >
                          {kKey ? t(kKey) : k}
                        </span>
                      )
                    })}
                    <span className="rounded-md bg-white/[0.05] px-2 py-0.5 text-[11px] text-zinc-400">
                      {t('admin.plugins.priorityBadge', { priority: plugin.Priority ?? 0 })}
                    </span>
                  </div>
                </div>

                <div className="mt-4 flex flex-wrap items-center justify-between gap-2 border-t border-white/6 pt-3">
                  <span className="text-[11px] text-zinc-500">
                    {plugin.Author
                      ? t('admin.plugins.authorLabel', { author: plugin.Author })
                      : 'Ambra Plugin'}
                  </span>
                  <div className="flex items-center gap-2">
                    {isExternal && (
                      <button
                        type="button"
                        onClick={() => {
                          setUninstallError(null)
                          setUninstallTarget(plugin)
                        }}
                        className="inline-flex items-center gap-1.5 rounded-lg border border-red-500/25 bg-red-500/10 px-3 py-1.5 text-xs font-medium text-red-300 transition-colors hover:bg-red-500/20"
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                        <span>{t('admin.plugins.uninstallBtn')}</span>
                      </button>
                    )}
                    <button
                      type="button"
                      onClick={() => void openConfigModal(plugin)}
                      className="inline-flex items-center gap-1.5 rounded-lg border border-white/10 bg-white/[0.05] px-3 py-1.5 text-xs font-medium text-zinc-200 transition-colors hover:border-amber-400/40 hover:text-amber-300"
                    >
                      <SlidersHorizontal className="h-3.5 w-3.5" />
                      <span>{t('admin.plugins.editConfig')}</span>
                    </button>
                  </div>
                </div>
              </div>
            )
          })}
        </div>
      )}

      {/* 插件配置弹窗 */}
      <AdminModal
        open={Boolean(editingPlugin)}
        title={t('admin.plugins.configModalTitle', { name: editingPlugin?.Name || '' })}
        subtitle={`ID: ${editingPlugin?.Id || ''}`}
        maxWidthClass="max-w-lg"
        onClose={closeConfigModal}
      >
        {configLoading ? (
          <div className="flex h-36 items-center justify-center">
            <Loader2 className="h-6 w-6 animate-spin text-amber-400" />
          </div>
        ) : (
          <form onSubmit={handleSaveConfig} className="space-y-4">
            {configLoadError && (
              <div
                role="alert"
                data-testid="plugin-config-load-error"
                className="flex flex-col gap-3 rounded-xl border border-red-500/35 bg-red-500/10 p-4 text-xs text-red-200 sm:flex-row sm:items-center sm:justify-between"
              >
                <div className="flex items-start gap-2.5">
                  <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-red-400" />
                  <div className="space-y-1">
                    <p className="font-semibold text-red-100">
                      {adminLabel(
                        t,
                        locale,
                        'admin.plugins.configLoadErrorTitle',
                        '插件配置加载失败，已禁止保存以防覆盖已有密钥',
                        'Failed to load plugin configuration; saving is disabled to protect existing secrets',
                      )}
                    </p>
                    <p className="text-red-200/85">{configLoadError}</p>
                  </div>
                </div>
                <button
                  type="button"
                  onClick={() => editingPlugin && void openConfigModal(editingPlugin)}
                  className="inline-flex shrink-0 items-center gap-1.5 self-end rounded-lg border border-red-400/35 bg-red-500/20 px-3 py-1.5 text-xs font-semibold text-red-100 transition-colors hover:bg-red-500/30 sm:self-center"
                >
                  <RefreshCw className="h-3.5 w-3.5" />
                  <span>{t('common.retry')}</span>
                </button>
              </div>
            )}
            <FeedbackBanner
              message={modalError ?? undefined}
              type="error"
              onClose={() => setModalError(null)}
            />
            {!configLoadError && (
              <>
                {baseUrlOriginChanged && (
                  <div
                    role="alert"
                    data-testid="plugin-baseurl-origin-warning"
                    className="flex items-start gap-2.5 rounded-xl border border-amber-500/35 bg-amber-500/10 p-3.5 text-xs text-amber-200"
                  >
                    <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-400" />
                    <p className="leading-relaxed">{t('admin.plugins.baseUrlSecretClearWarning')}</p>
                  </div>
                )}

                <ToggleSwitch
                  checked={enabled}
                  onChange={setEnabled}
                  label={t('admin.plugins.enablePluginLabel')}
                  description={t('admin.plugins.enablePluginDesc')}
                />

                <div>
                  <label
                    htmlFor="plugin-priority-input"
                    className="mb-1.5 block text-xs font-medium text-zinc-400"
                  >
                    {t('admin.plugins.priorityInputLabel')}
                  </label>
                  <input
                    id="plugin-priority-input"
                    type="number"
                    value={priority}
                    onChange={(e) => setPriority(Number(e.target.value))}
                    className="w-full rounded-xl border border-white/10 bg-white/[0.04] px-3.5 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
                  />
                </div>

                {isTmdbPlugin(editingPlugin) && (
                  <div className="space-y-3 rounded-xl border border-amber-500/20 bg-amber-500/[0.04] p-4">
                    <p className="text-xs font-semibold text-amber-300">
                      {t('admin.plugins.tmdbSectionTitle')}
                    </p>
                    <div>
                      <div className="mb-1.5 flex items-center justify-between gap-2">
                        <label
                          htmlFor="tmdb-api-key"
                          className="block text-xs font-medium text-zinc-400"
                        >
                          {t('admin.settings.tmdbKeyLabel')}
                        </label>
                        {tmdbApiKeyConfigured && !tmdbApiKeyCleared && !tmdbApiKey.trim() && (
                          <button
                            type="button"
                            onClick={() => {
                              setTmdbApiKey('')
                              setTmdbApiKeyCleared(true)
                            }}
                            className="inline-flex items-center gap-1 rounded-md border border-red-500/30 bg-red-500/10 px-2 py-0.5 text-[11px] font-medium text-red-300 transition-colors hover:bg-red-500/20"
                          >
                            <Trash2 className="h-3 w-3" />
                            <span>{t('admin.plugins.clearSecret')}</span>
                          </button>
                        )}
                        {tmdbApiKeyCleared && (
                          <button
                            type="button"
                            onClick={() => setTmdbApiKeyCleared(false)}
                            className="inline-flex items-center gap-1 rounded-md border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-300 transition-colors hover:bg-amber-500/20"
                          >
                            <RotateCcw className="h-3 w-3" />
                            <span>{t('admin.plugins.undoClearSecret')}</span>
                          </button>
                        )}
                      </div>
                      <input
                        id="tmdb-api-key"
                        type="password"
                        autoComplete="off"
                        value={tmdbApiKey}
                        onChange={(e) => {
                          setTmdbApiKey(e.target.value)
                          if (e.target.value.trim()) setTmdbApiKeyCleared(false)
                        }}
                        placeholder={
                          tmdbApiKeyCleared
                            ? t('admin.settings.tmdbKeyClearedPlaceholder')
                            : tmdbApiKeyConfigured
                              ? activeConfiguredPlaceholder
                              : t('admin.plugins.tmdbEmptyPlaceholder')
                        }
                        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                    </div>
                    <div>
                      <label className="mb-1.5 block text-xs font-medium text-zinc-400">
                        {t('admin.plugins.preferredMetaLang')}
                      </label>
                      <select
                        value={tmdbLanguage}
                        onChange={(e) => setTmdbLanguage(e.target.value)}
                        className="w-full rounded-xl border border-white/10 bg-[#181822] px-3.5 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
                      >
                        {TMDB_LANGUAGES.map((lang) => (
                          <option key={lang.value} value={lang.value}>
                            {lang.label}
                          </option>
                        ))}
                      </select>
                    </div>
                  </div>
                )}

                {isTvdbPlugin(editingPlugin) && (
                  <div className="space-y-3 rounded-xl border border-sky-500/20 bg-sky-500/[0.04] p-4">
                    <p className="text-xs font-semibold text-sky-300">
                      {t('admin.plugins.tvdbSectionTitle')}
                    </p>
                    <p className="text-xs leading-relaxed text-zinc-400">
                      {t('admin.plugins.tvdbSectionDesc')}
                    </p>
                    <div>
                      <div className="mb-1.5 flex items-center justify-between gap-2">
                        <label
                          htmlFor="tvdb-api-key"
                          className="block text-xs font-medium text-zinc-400"
                        >
                          API Key
                        </label>
                        {tvdbApiKeyConfigured && !tvdbApiKeyCleared && !tvdbApiKey.trim() && (
                          <button
                            type="button"
                            onClick={() => {
                              setTvdbApiKey('')
                              setTvdbApiKeyCleared(true)
                            }}
                            className="inline-flex items-center gap-1 rounded-md border border-red-500/30 bg-red-500/10 px-2 py-0.5 text-[11px] font-medium text-red-300 transition-colors hover:bg-red-500/20"
                          >
                            <Trash2 className="h-3 w-3" />
                            <span>{t('admin.plugins.clearSecret')}</span>
                          </button>
                        )}
                        {tvdbApiKeyCleared && (
                          <button
                            type="button"
                            onClick={() => setTvdbApiKeyCleared(false)}
                            className="inline-flex items-center gap-1 rounded-md border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-300 transition-colors hover:bg-amber-500/20"
                          >
                            <RotateCcw className="h-3 w-3" />
                            <span>{t('admin.plugins.undoClearSecret')}</span>
                          </button>
                        )}
                      </div>
                      <input
                        id="tvdb-api-key"
                        type="password"
                        autoComplete="off"
                        value={tvdbApiKey}
                        onChange={(e) => {
                          setTvdbApiKey(e.target.value)
                          if (e.target.value.trim()) setTvdbApiKeyCleared(false)
                        }}
                        placeholder={
                          tvdbApiKeyCleared
                            ? t('admin.plugins.apiKeyClearedPlaceholder')
                            : tvdbApiKeyConfigured
                              ? activeConfiguredPlaceholder
                              : t('admin.plugins.tvdbKeyEmptyPlaceholder')
                        }
                        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                    </div>
                    <div>
                      <div className="mb-1.5 flex items-center justify-between gap-2">
                        <label
                          htmlFor="tvdb-pin"
                          className="block text-xs font-medium text-zinc-400"
                        >
                          {t('admin.plugins.tvdbPinLabel')}
                        </label>
                        {tvdbPinConfigured && !tvdbPinCleared && !tvdbPin.trim() && (
                          <button
                            type="button"
                            onClick={() => {
                              setTvdbPin('')
                              setTvdbPinCleared(true)
                            }}
                            className="inline-flex items-center gap-1 rounded-md border border-red-500/30 bg-red-500/10 px-2 py-0.5 text-[11px] font-medium text-red-300 transition-colors hover:bg-red-500/20"
                          >
                            <Trash2 className="h-3 w-3" />
                            <span>{t('admin.plugins.clearSecret')}</span>
                          </button>
                        )}
                        {tvdbPinCleared && (
                          <button
                            type="button"
                            onClick={() => setTvdbPinCleared(false)}
                            className="inline-flex items-center gap-1 rounded-md border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 text-[11px] font-medium text-amber-300 transition-colors hover:bg-amber-500/20"
                          >
                            <RotateCcw className="h-3 w-3" />
                            <span>{t('admin.plugins.undoClearSecret')}</span>
                          </button>
                        )}
                      </div>
                      <input
                        id="tvdb-pin"
                        type="password"
                        autoComplete="new-password"
                        value={tvdbPin}
                        onChange={(e) => {
                          setTvdbPin(e.target.value)
                          if (e.target.value.trim()) setTvdbPinCleared(false)
                        }}
                        placeholder={
                          tvdbPinCleared
                            ? t('admin.plugins.apiKeyClearedPlaceholder')
                            : tvdbPinConfigured
                              ? activeConfiguredPlaceholder
                              : t('admin.plugins.tvdbPinEmptyPlaceholder')
                        }
                        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                    </div>
                    <div>
                      <label
                        htmlFor="tvdb-language"
                        className="mb-1.5 block text-xs font-medium text-zinc-400"
                      >
                        {t('admin.plugins.scrapeLangLabel')}
                      </label>
                      <select
                        id="tvdb-language"
                        value={tvdbLanguage}
                        onChange={(e) => setTvdbLanguage(e.target.value)}
                        className="w-full rounded-xl border border-white/10 bg-[#181822] px-3.5 py-2 text-sm text-zinc-100 outline-none focus:border-amber-400/60"
                      >
                        {TVDB_LANGUAGES.map((lang) => (
                          <option key={lang.value} value={lang.value}>
                            {lang.label}
                          </option>
                        ))}
                      </select>
                    </div>
                  </div>
                )}

                {isOpenSubtitlesPlugin(editingPlugin) && (
                  <div className="space-y-3 rounded-xl border border-cyan-500/20 bg-cyan-500/[0.04] p-4">
                    <p className="text-xs font-semibold text-cyan-300">
                      {t('admin.plugins.opensubtitlesSectionTitle')}
                    </p>
                    <p className="text-xs leading-relaxed text-zinc-400">
                      {t('admin.plugins.opensubtitlesHint')}
                    </p>
                    <SecretInputField
                      id="opensubtitles-api-key"
                      label={t('admin.plugins.opensubtitlesApiKeyLabel')}
                      value={osApiKey}
                      configured={osApiKeyConfigured}
                      cleared={osApiKeyCleared}
                      emptyPlaceholder={t('admin.plugins.opensubtitlesApiKeyPlaceholder')}
                      configuredPlaceholder={activeConfiguredPlaceholder}
                      clearedPlaceholder={t('admin.plugins.apiKeyClearedPlaceholder')}
                      clearLabel={t('admin.plugins.clearSecret')}
                      undoClearLabel={t('admin.plugins.undoClearSecret')}
                      onChange={(val) => {
                        setOsApiKey(val)
                        if (val.trim()) setOsApiKeyCleared(false)
                      }}
                      onClear={() => {
                        setOsApiKey('')
                        setOsApiKeyCleared(true)
                      }}
                      onUndoClear={() => setOsApiKeyCleared(false)}
                    />
                    <div>
                      <label
                        htmlFor="opensubtitles-username"
                        className="mb-1.5 block text-xs font-medium text-zinc-400"
                      >
                        {t('admin.plugins.opensubtitlesUsernameLabel')}
                      </label>
                      <input
                        id="opensubtitles-username"
                        type="text"
                        autoComplete="off"
                        value={osUsername}
                        onChange={(e) => setOsUsername(e.target.value)}
                        placeholder={t('admin.plugins.opensubtitlesUsernamePlaceholder')}
                        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                    </div>
                    <SecretInputField
                      id="opensubtitles-password"
                      label={t('admin.plugins.opensubtitlesPasswordLabel')}
                      value={osPassword}
                      configured={osPasswordConfigured}
                      cleared={osPasswordCleared}
                      emptyPlaceholder={t('admin.plugins.opensubtitlesPasswordPlaceholder')}
                      configuredPlaceholder={activeConfiguredPlaceholder}
                      clearedPlaceholder={t('admin.plugins.apiKeyClearedPlaceholder')}
                      clearLabel={t('admin.plugins.clearSecret')}
                      undoClearLabel={t('admin.plugins.undoClearSecret')}
                      onChange={(val) => {
                        setOsPassword(val)
                        if (val.trim()) setOsPasswordCleared(false)
                      }}
                      onClear={() => {
                        setOsPassword('')
                        setOsPasswordCleared(true)
                      }}
                      onUndoClear={() => setOsPasswordCleared(false)}
                    />
                    <div>
                      <label
                        htmlFor="opensubtitles-base-url"
                        className="mb-1.5 block text-xs font-medium text-zinc-400"
                      >
                        {t('admin.plugins.apiBaseUrlLabel')}
                      </label>
                      <input
                        id="opensubtitles-base-url"
                        type="url"
                        autoComplete="off"
                        value={osBaseUrl}
                        onChange={(e) => setOsBaseUrl(e.target.value)}
                        placeholder={DEFAULT_OPENSUBTITLES_BASE_URL}
                        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                    </div>
                  </div>
                )}

                {isAssrtPlugin(editingPlugin) && (
                  <div className="space-y-3 rounded-xl border border-amber-500/20 bg-amber-500/[0.04] p-4">
                    <p className="text-xs font-semibold text-amber-300">
                      {t('admin.plugins.assrtSectionTitle')}
                    </p>
                    <p className="text-xs leading-relaxed text-zinc-400">
                      {t('admin.plugins.assrtHint')}
                    </p>
                    <SecretInputField
                      id="assrt-token"
                      label={t('admin.plugins.assrtTokenLabel')}
                      value={assrtToken}
                      configured={assrtTokenConfigured}
                      cleared={assrtTokenCleared}
                      emptyPlaceholder={t('admin.plugins.assrtTokenPlaceholder')}
                      configuredPlaceholder={activeConfiguredPlaceholder}
                      clearedPlaceholder={t('admin.plugins.apiKeyClearedPlaceholder')}
                      clearLabel={t('admin.plugins.clearSecret')}
                      undoClearLabel={t('admin.plugins.undoClearSecret')}
                      onChange={(val) => {
                        setAssrtToken(val)
                        if (val.trim()) setAssrtTokenCleared(false)
                      }}
                      onClear={() => {
                        setAssrtToken('')
                        setAssrtTokenCleared(true)
                      }}
                      onUndoClear={() => setAssrtTokenCleared(false)}
                    />
                    <div>
                      <label
                        htmlFor="assrt-base-url"
                        className="mb-1.5 block text-xs font-medium text-zinc-400"
                      >
                        {t('admin.plugins.apiBaseUrlLabel')}
                      </label>
                      <input
                        id="assrt-base-url"
                        type="url"
                        autoComplete="off"
                        value={assrtBaseUrl}
                        onChange={(e) => setAssrtBaseUrl(e.target.value)}
                        placeholder={DEFAULT_ASSRT_BASE_URL}
                        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                    </div>
                  </div>
                )}

                {isZimukuPlugin(editingPlugin) && (
                  <div className="space-y-3 rounded-xl border border-emerald-500/20 bg-emerald-500/[0.04] p-4">
                    <p className="text-xs font-semibold text-emerald-300">
                      {t('admin.plugins.zimukuSectionTitle')}
                    </p>
                    <p className="text-xs leading-relaxed text-zinc-400">
                      {t('admin.plugins.zimukuHint')}
                    </p>
                    <div>
                      <label
                        htmlFor="zimuku-base-url"
                        className="mb-1.5 block text-xs font-medium text-zinc-400"
                      >
                        {t('admin.plugins.mirrorBaseUrlLabel')}
                      </label>
                      <input
                        id="zimuku-base-url"
                        type="url"
                        autoComplete="off"
                        value={zimukuBaseUrl}
                        onChange={(e) => setZimukuBaseUrl(e.target.value)}
                        placeholder={DEFAULT_ZIMUKU_BASE_URL}
                        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                    </div>
                    <SecretInputField
                      id="zimuku-cookie"
                      label={t('admin.plugins.cookieOptionalLabel')}
                      value={zimukuCookie}
                      configured={zimukuCookieConfigured}
                      cleared={zimukuCookieCleared}
                      emptyPlaceholder={t('admin.plugins.cookieOptionalPlaceholder')}
                      configuredPlaceholder={activeConfiguredPlaceholder}
                      clearedPlaceholder={t('admin.plugins.apiKeyClearedPlaceholder')}
                      clearLabel={t('admin.plugins.clearSecret')}
                      undoClearLabel={t('admin.plugins.undoClearSecret')}
                      onChange={(val) => {
                        setZimukuCookie(val)
                        if (val.trim()) setZimukuCookieCleared(false)
                      }}
                      onClear={() => {
                        setZimukuCookie('')
                        setZimukuCookieCleared(true)
                      }}
                      onUndoClear={() => setZimukuCookieCleared(false)}
                    />
                  </div>
                )}

                {isSubhdPlugin(editingPlugin) && (
                  <div className="space-y-3 rounded-xl border border-indigo-500/20 bg-indigo-500/[0.04] p-4">
                    <p className="text-xs font-semibold text-indigo-300">
                      {t('admin.plugins.subhdSectionTitle')}
                    </p>
                    <p className="text-xs leading-relaxed text-zinc-400">
                      {t('admin.plugins.subhdHint')}
                    </p>
                    <div>
                      <label
                        htmlFor="subhd-base-url"
                        className="mb-1.5 block text-xs font-medium text-zinc-400"
                      >
                        {t('admin.plugins.mirrorBaseUrlLabel')}
                      </label>
                      <input
                        id="subhd-base-url"
                        type="url"
                        autoComplete="off"
                        value={subhdBaseUrl}
                        onChange={(e) => setSubhdBaseUrl(e.target.value)}
                        placeholder={DEFAULT_SUBHD_BASE_URL}
                        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                    </div>
                    <SecretInputField
                      id="subhd-token"
                      label={t('admin.plugins.apiTokenOptionalLabel')}
                      value={subhdToken}
                      configured={subhdTokenConfigured}
                      cleared={subhdTokenCleared}
                      emptyPlaceholder={t('admin.plugins.subhdTokenPlaceholder')}
                      configuredPlaceholder={activeConfiguredPlaceholder}
                      clearedPlaceholder={t('admin.plugins.apiKeyClearedPlaceholder')}
                      clearLabel={t('admin.plugins.clearSecret')}
                      undoClearLabel={t('admin.plugins.undoClearSecret')}
                      onChange={(val) => {
                        setSubhdToken(val)
                        if (val.trim()) setSubhdTokenCleared(false)
                      }}
                      onClear={() => {
                        setSubhdToken('')
                        setSubhdTokenCleared(true)
                      }}
                      onUndoClear={() => setSubhdTokenCleared(false)}
                    />
                    <SecretInputField
                      id="subhd-cookie"
                      label={t('admin.plugins.cookieOptionalLabel')}
                      value={subhdCookie}
                      configured={subhdCookieConfigured}
                      cleared={subhdCookieCleared}
                      emptyPlaceholder={t('admin.plugins.cookieOptionalPlaceholder')}
                      configuredPlaceholder={activeConfiguredPlaceholder}
                      clearedPlaceholder={t('admin.plugins.apiKeyClearedPlaceholder')}
                      clearLabel={t('admin.plugins.clearSecret')}
                      undoClearLabel={t('admin.plugins.undoClearSecret')}
                      onChange={(val) => {
                        setSubhdCookie(val)
                        if (val.trim()) setSubhdCookieCleared(false)
                      }}
                      onClear={() => {
                        setSubhdCookie('')
                        setSubhdCookieCleared(true)
                      }}
                      onUndoClear={() => setSubhdCookieCleared(false)}
                    />
                  </div>
                )}

                {isDoubanPlugin(editingPlugin) && (
                  <div className="space-y-3 rounded-xl border border-emerald-500/20 bg-emerald-500/[0.04] p-4">
                    <p className="text-xs font-semibold text-emerald-300">
                      {t('admin.plugins.doubanSectionTitle')}
                    </p>
                    <p className="text-xs leading-relaxed text-zinc-400">
                      {t('admin.plugins.doubanHint')}
                    </p>
                    <div>
                      <label
                        htmlFor="douban-base-url"
                        className="mb-1.5 block text-xs font-medium text-zinc-400"
                      >
                        {t('admin.plugins.apiBaseUrlLabel')}
                      </label>
                      <input
                        id="douban-base-url"
                        type="url"
                        autoComplete="off"
                        value={doubanBaseUrl}
                        onChange={(e) => setDoubanBaseUrl(e.target.value)}
                        placeholder={DEFAULT_DOUBAN_BASE_URL}
                        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                    </div>
                    <SecretInputField
                      id="douban-api-key"
                      label={t('admin.plugins.doubanApiKeyLabel')}
                      value={doubanApiKey}
                      configured={doubanApiKeyConfigured}
                      cleared={doubanApiKeyCleared}
                      emptyPlaceholder={t('admin.plugins.doubanApiKeyPlaceholder')}
                      configuredPlaceholder={activeConfiguredPlaceholder}
                      clearedPlaceholder={t('admin.plugins.apiKeyClearedPlaceholder')}
                      clearLabel={t('admin.plugins.clearSecret')}
                      undoClearLabel={t('admin.plugins.undoClearSecret')}
                      onChange={(val) => {
                        setDoubanApiKey(val)
                        if (val.trim()) setDoubanApiKeyCleared(false)
                      }}
                      onClear={() => {
                        setDoubanApiKey('')
                        setDoubanApiKeyCleared(true)
                      }}
                      onUndoClear={() => setDoubanApiKeyCleared(false)}
                    />
                    <SecretInputField
                      id="douban-cookie"
                      label={t('admin.plugins.cookieOptionalLabel')}
                      value={doubanCookie}
                      configured={doubanCookieConfigured}
                      cleared={doubanCookieCleared}
                      emptyPlaceholder={t('admin.plugins.cookieOptionalPlaceholder')}
                      configuredPlaceholder={activeConfiguredPlaceholder}
                      clearedPlaceholder={t('admin.plugins.apiKeyClearedPlaceholder')}
                      clearLabel={t('admin.plugins.clearSecret')}
                      undoClearLabel={t('admin.plugins.undoClearSecret')}
                      onChange={(val) => {
                        setDoubanCookie(val)
                        if (val.trim()) setDoubanCookieCleared(false)
                      }}
                      onClear={() => {
                        setDoubanCookie('')
                        setDoubanCookieCleared(true)
                      }}
                      onUndoClear={() => setDoubanCookieCleared(false)}
                    />
                  </div>
                )}

                {isBangumiPlugin(editingPlugin) && (
                  <div className="space-y-3 rounded-xl border border-pink-500/20 bg-pink-500/[0.04] p-4">
                    <p className="text-xs font-semibold text-pink-300">
                      {t('admin.plugins.bangumiSectionTitle')}
                    </p>
                    <p className="text-xs leading-relaxed text-zinc-400">
                      {t('admin.plugins.bangumiHint')}
                    </p>
                    <div>
                      <label
                        htmlFor="bangumi-base-url"
                        className="mb-1.5 block text-xs font-medium text-zinc-400"
                      >
                        {t('admin.plugins.apiBaseUrlLabel')}
                      </label>
                      <input
                        id="bangumi-base-url"
                        type="url"
                        autoComplete="off"
                        value={bangumiBaseUrl}
                        onChange={(e) => setBangumiBaseUrl(e.target.value)}
                        placeholder={DEFAULT_BANGUMI_BASE_URL}
                        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                    </div>
                    <SecretInputField
                      id="bangumi-access-token"
                      label={t('admin.plugins.bangumiAccessTokenLabel')}
                      value={bangumiAccessToken}
                      configured={bangumiAccessTokenConfigured}
                      cleared={bangumiAccessTokenCleared}
                      emptyPlaceholder={t('admin.plugins.bangumiAccessTokenPlaceholder')}
                      configuredPlaceholder={activeConfiguredPlaceholder}
                      clearedPlaceholder={t('admin.plugins.apiKeyClearedPlaceholder')}
                      clearLabel={t('admin.plugins.clearSecret')}
                      undoClearLabel={t('admin.plugins.undoClearSecret')}
                      onChange={(val) => {
                        setBangumiAccessToken(val)
                        if (val.trim()) setBangumiAccessTokenCleared(false)
                      }}
                      onClear={() => {
                        setBangumiAccessToken('')
                        setBangumiAccessTokenCleared(true)
                      }}
                      onUndoClear={() => setBangumiAccessTokenCleared(false)}
                    />
                  </div>
                )}

                {isFanartPlugin(editingPlugin) && (
                  <div className="space-y-3 rounded-xl border border-violet-500/20 bg-violet-500/[0.04] p-4">
                    <p className="text-xs font-semibold text-violet-300">
                      {t('admin.plugins.fanartSectionTitle')}
                    </p>
                    <p className="text-xs leading-relaxed text-zinc-400">
                      {t('admin.plugins.fanartHint')}
                    </p>
                    <SecretInputField
                      id="fanart-api-key"
                      label={t('admin.plugins.fanartApiKeyLabel')}
                      value={fanartApiKey}
                      configured={fanartApiKeyConfigured}
                      cleared={fanartApiKeyCleared}
                      emptyPlaceholder={t('admin.plugins.fanartApiKeyPlaceholder')}
                      configuredPlaceholder={activeConfiguredPlaceholder}
                      clearedPlaceholder={t('admin.plugins.apiKeyClearedPlaceholder')}
                      clearLabel={t('admin.plugins.clearSecret')}
                      undoClearLabel={t('admin.plugins.undoClearSecret')}
                      onChange={(val) => {
                        setFanartApiKey(val)
                        if (val.trim()) setFanartApiKeyCleared(false)
                      }}
                      onClear={() => {
                        setFanartApiKey('')
                        setFanartApiKeyCleared(true)
                      }}
                      onUndoClear={() => setFanartApiKeyCleared(false)}
                    />
                    <SecretInputField
                      id="fanart-client-key"
                      label={t('admin.plugins.fanartClientKeyLabel')}
                      value={fanartClientKey}
                      configured={fanartClientKeyConfigured}
                      cleared={fanartClientKeyCleared}
                      emptyPlaceholder={t('admin.plugins.fanartClientKeyPlaceholder')}
                      configuredPlaceholder={activeConfiguredPlaceholder}
                      clearedPlaceholder={t('admin.plugins.apiKeyClearedPlaceholder')}
                      clearLabel={t('admin.plugins.clearSecret')}
                      undoClearLabel={t('admin.plugins.undoClearSecret')}
                      onChange={(val) => {
                        setFanartClientKey(val)
                        if (val.trim()) setFanartClientKeyCleared(false)
                      }}
                      onClear={() => {
                        setFanartClientKey('')
                        setFanartClientKeyCleared(true)
                      }}
                      onUndoClear={() => setFanartClientKeyCleared(false)}
                    />
                    <div>
                      <label
                        htmlFor="fanart-base-url"
                        className="mb-1.5 block text-xs font-medium text-zinc-400"
                      >
                        {t('admin.plugins.apiBaseUrlLabel')}
                      </label>
                      <input
                        id="fanart-base-url"
                        type="url"
                        autoComplete="off"
                        value={fanartBaseUrl}
                        onChange={(e) => setFanartBaseUrl(e.target.value)}
                        placeholder={DEFAULT_FANART_BASE_URL}
                        className="w-full rounded-xl border border-white/10 bg-black/40 px-3.5 py-2 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                    </div>
                  </div>
                )}

                {isTraktPlugin(editingPlugin) && (
                  <div className="rounded-xl border border-rose-500/20 bg-rose-500/[0.04] p-4 text-xs leading-relaxed text-zinc-400">
                    {t('trakt.adminDescription')}
                  </div>
                )}

                {isStrmPlugin(editingPlugin) && (
                  <div className="space-y-3">
                    <ToggleSwitch
                      checked={enable302}
                      onChange={setEnable302}
                      label={t('admin.settings.strm302Label')}
                      description={t('admin.plugins.strmDesc')}
                    />
                    <div>
                      <label
                        htmlFor="strm-allowed-loopback-hosts"
                        className="mb-1.5 block text-xs font-medium text-zinc-300"
                      >
                        {t('admin.plugins.strmLoopbackHostsLabel')}
                      </label>
                      <textarea
                        id="strm-allowed-loopback-hosts"
                        rows={3}
                        value={strmLoopbackHosts}
                        onChange={(e) => setStrmLoopbackHosts(e.target.value)}
                        placeholder={t('admin.plugins.strmLoopbackHostsPlaceholder')}
                        spellCheck={false}
                        className="w-full rounded-xl border border-white/10 bg-black/40 p-3 font-mono text-xs text-zinc-100 placeholder-zinc-500 outline-none focus:border-amber-400/60"
                      />
                      <p className="mt-1 text-[11px] leading-relaxed text-zinc-500">
                        {t('admin.plugins.strmLoopbackHostsHint')}
                      </p>
                    </div>
                  </div>
                )}

                {!isTraktPlugin(editingPlugin) && (
                  <div>
                    <label className="mb-1.5 block text-xs font-medium text-zinc-400">
                      {t('admin.plugins.extraJsonLabel')}
                    </label>
                    <textarea
                      rows={4}
                      value={extraJson}
                      onChange={(e) => setExtraJson(e.target.value)}
                      spellCheck={false}
                      className="w-full rounded-xl border border-white/10 bg-black/40 p-3 font-mono text-xs text-zinc-200 outline-none focus:border-amber-400/60"
                    />
                  </div>
                )}
              </>
            )}

            <div className="flex justify-end gap-2 pt-2">
              <button
                type="button"
                onClick={closeConfigModal}
                className="rounded-xl border border-white/10 px-4 py-2 text-xs font-medium text-zinc-300 hover:bg-white/5"
              >
                {t('common.cancel')}
              </button>
              <button
                type="submit"
                disabled={configLoading || Boolean(configLoadError) || savingConfig}
                className="inline-flex items-center gap-2 rounded-xl bg-amber-500 px-4 py-2 text-xs font-semibold text-zinc-950 hover:bg-amber-400 disabled:cursor-not-allowed disabled:opacity-60"
              >
                {savingConfig && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                <span>{t('admin.plugins.saveConfigBtn')}</span>
              </button>
            </div>
          </form>
        )}
      </AdminModal>

      {/* 外部插件卸载二次确认弹窗 */}
      <AdminModal
        open={Boolean(uninstallTarget)}
        title={t('admin.plugins.uninstallModalTitle')}
        subtitle={t('admin.plugins.uninstallModalSubtitle')}
        maxWidthClass="max-w-md"
        onClose={() => {
          if (!uninstalling) {
            setUninstallTarget(null)
            setUninstallError(null)
          }
        }}
      >
        <div className="space-y-4">
          <FeedbackBanner
            message={uninstallError ?? undefined}
            type="error"
            onClose={() => setUninstallError(null)}
          />
          <p className="text-sm text-zinc-300">
            {t('admin.plugins.uninstallConfirm', { name: uninstallTarget?.Name || '' })}
          </p>
          <div className="mt-6 flex justify-end gap-2">
            <button
              type="button"
              disabled={uninstalling}
              onClick={() => {
                setUninstallTarget(null)
                setUninstallError(null)
              }}
              className="rounded-xl border border-white/10 px-4 py-2 text-xs font-medium text-zinc-300 hover:bg-white/5 disabled:opacity-50"
            >
              {t('common.cancel')}
            </button>
            <button
              type="button"
              disabled={uninstalling}
              onClick={() => void handleConfirmUninstall()}
              className="inline-flex items-center gap-2 rounded-xl bg-red-500 px-4 py-2 text-xs font-semibold text-white hover:bg-red-400 disabled:opacity-60"
            >
              {uninstalling && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
              <span>{t('admin.plugins.confirmUninstall')}</span>
            </button>
          </div>
        </div>
      </AdminModal>
    </div>
  )
}
