export type ThemeId =
  | 'amber-obsidian'
  | 'midnight-ocean'
  | 'aurora-violet'
  | 'emerald-forest'
  | 'crimson-cinema'
  | 'oled-pure'
  | 'daylight-ivory'

export type ThemeMode = 'dark' | 'light'

export interface ThemePreviewPalette {
  canvas: string
  sidebar: string
  surface: string
  accent: string
  accentSecondary: string
  text: string
}

export interface ThemeDefinition {
  id: ThemeId
  mode: ThemeMode
  themeColor: string
  nameKey: string
  descKey: string
  preview: ThemePreviewPalette
}

export const DEFAULT_THEME_ID: ThemeId = 'amber-obsidian'
export const THEME_STORAGE_PREFIX = 'ambra_theme'
export const THEME_LAST_STORAGE_KEY = 'ambra_theme:last'

export const SUPPORTED_THEMES: readonly ThemeDefinition[] = [
  {
    id: 'amber-obsidian',
    mode: 'dark',
    themeColor: '#09090d',
    nameKey: 'theme.amberObsidian.name',
    descKey: 'theme.amberObsidian.desc',
    preview: {
      canvas: '#09090d',
      sidebar: '#0c0c12',
      surface: '#181822',
      accent: '#f59e0b',
      accentSecondary: '#fb923c',
      text: '#f4f4f5',
    },
  },
  {
    id: 'midnight-ocean',
    mode: 'dark',
    themeColor: '#060c18',
    nameKey: 'theme.midnightOcean.name',
    descKey: 'theme.midnightOcean.desc',
    preview: {
      canvas: '#060c18',
      sidebar: '#0a1324',
      surface: '#132340',
      accent: '#0ea5e9',
      accentSecondary: '#60a5fa',
      text: '#f1f5f9',
    },
  },
  {
    id: 'aurora-violet',
    mode: 'dark',
    themeColor: '#090714',
    nameKey: 'theme.auroraViolet.name',
    descKey: 'theme.auroraViolet.desc',
    preview: {
      canvas: '#090714',
      sidebar: '#0f0c1f',
      surface: '#1c1638',
      accent: '#a855f7',
      accentSecondary: '#e879f9',
      text: '#f5f3ff',
    },
  },
  {
    id: 'emerald-forest',
    mode: 'dark',
    themeColor: '#060e0b',
    nameKey: 'theme.emeraldForest.name',
    descKey: 'theme.emeraldForest.desc',
    preview: {
      canvas: '#060e0b',
      sidebar: '#0a1712',
      surface: '#142c22',
      accent: '#10b981',
      accentSecondary: '#2dd4bf',
      text: '#ecfdf5',
    },
  },
  {
    id: 'crimson-cinema',
    mode: 'dark',
    themeColor: '#0c0709',
    nameKey: 'theme.crimsonCinema.name',
    descKey: 'theme.crimsonCinema.desc',
    preview: {
      canvas: '#0c0709',
      sidebar: '#140c10',
      surface: '#25161d',
      accent: '#f43f5e',
      accentSecondary: '#fb7185',
      text: '#fff1f2',
    },
  },
  {
    id: 'oled-pure',
    mode: 'dark',
    themeColor: '#000000',
    nameKey: 'theme.oledPure.name',
    descKey: 'theme.oledPure.desc',
    preview: {
      canvas: '#000000',
      sidebar: '#050507',
      surface: '#121216',
      accent: '#fbbf24',
      accentSecondary: '#f59e0b',
      text: '#fafafa',
    },
  },
  {
    id: 'daylight-ivory',
    mode: 'light',
    themeColor: '#f6f7f9',
    nameKey: 'theme.daylightIvory.name',
    descKey: 'theme.daylightIvory.desc',
    preview: {
      canvas: '#f6f7f9',
      sidebar: '#ffffff',
      surface: '#e5e7eb',
      accent: '#d97706',
      accentSecondary: '#b45309',
      text: '#111827',
    },
  },
] as const

const THEME_MAP: Record<ThemeId, ThemeDefinition> = SUPPORTED_THEMES.reduce(
  (acc, item) => {
    acc[item.id] = item
    return acc
  },
  {} as Record<ThemeId, ThemeDefinition>,
)

export function normalizeThemeId(raw?: string | null): ThemeId | null {
  if (!raw) return null
  const normalized = raw.trim().toLowerCase()
  if (normalized in THEME_MAP) {
    return normalized as ThemeId
  }
  return null
}

export function getThemeDefinition(id?: string | null): ThemeDefinition {
  const normalized = normalizeThemeId(id) ?? DEFAULT_THEME_ID
  return THEME_MAP[normalized]
}

export function getThemeStorageKey(userId?: string | null): string {
  const uid = (userId || '').trim()
  return uid ? `${THEME_STORAGE_PREFIX}:${uid}` : THEME_LAST_STORAGE_KEY
}

export function loadStoredTheme(userId?: string | null): ThemeId | null {
  try {
    if (typeof localStorage === 'undefined') return null
    const uid = (userId || '').trim()
    if (uid) {
      return normalizeThemeId(localStorage.getItem(getThemeStorageKey(uid)))
    }
    return normalizeThemeId(localStorage.getItem(THEME_LAST_STORAGE_KEY))
  } catch {
    return null
  }
}

export function saveStoredTheme(themeId: ThemeId, userId?: string | null): void {
  try {
    if (typeof localStorage === 'undefined') return
    const uid = (userId || '').trim()
    if (uid) {
      localStorage.setItem(getThemeStorageKey(uid), themeId)
    } else {
      localStorage.setItem(THEME_LAST_STORAGE_KEY, themeId)
    }
  } catch {
    // 忽略浏览器隐私模式或配额异常
  }
}

export function clearLastStoredTheme(): void {
  try {
    if (typeof localStorage === 'undefined') return
    localStorage.removeItem(THEME_LAST_STORAGE_KEY)
  } catch {
    // 忽略浏览器隐私模式或配额异常
  }
}

export function applyThemeToDocument(themeId: ThemeId): void {
  if (typeof document === 'undefined') return
  const def = getThemeDefinition(themeId)
  const root = document.documentElement
  root.dataset.theme = def.id
  root.dataset.themeMode = def.mode
  if (def.mode === 'light') {
    root.classList.remove('dark')
    root.classList.add('light')
  } else {
    root.classList.remove('light')
    root.classList.add('dark')
  }
  const meta = document.querySelector('meta[name="theme-color"]')
  if (meta) {
    meta.setAttribute('content', def.themeColor)
  }
}
