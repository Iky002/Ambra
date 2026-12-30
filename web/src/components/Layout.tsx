import { useEffect, useRef, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  BookOpen,
  ChevronLeft,
  ChevronRight,
  Clapperboard,
  Film,
  Flame,
  FolderHeart,
  Heart,
  Home,
  Inbox,
  Keyboard,
  Library,
  LogOut,
  Menu,
  Music,
  Radio,
  Search,
  Settings,
  ShieldCheck,
  Sparkles,
  Tv,
  UserCheck,
  X,
} from 'lucide-react'
import { Link, NavLink, Outlet, useLocation, useNavigate } from 'react-router-dom'
import { api, getUserImageUrl } from '../api/client'
import type { BaseItemDto } from '../api/types'
import { useAudioPlayer } from '../context/AudioPlayerContext'
import { useAuth } from '../context/AuthContext'
import { isDemoMode } from '../demo/demoMode'
import { useI18n } from '../i18n/I18nContext'
import { AmbraLogo } from './AmbraLogo'
import { AudioPlayerBar } from './AudioPlayerBar'
import { LanguageSwitcher } from './LanguageSwitcher'
import { NotificationBell } from './NotificationBell'
import { ScanProgressBar } from './ScanProgressBar'
import { SearchModal } from './SearchModal'
import { ThemeSwitcher } from './ThemeSwitcher'

function libraryIcon(view: BaseItemDto) {
  const ct = (view.CollectionType || '').toLowerCase()
  if (ct === 'movies') return Film
  if (ct === 'tvshows') return Tv
  if (ct === 'music') return Music
  if (ct === 'books' || ct === 'audiobooks') return BookOpen
  return Clapperboard
}

function isEditableElement(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false
  const tag = target.tagName
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return true
  return target.isContentEditable
}

export function Layout() {
  const { auth, user, isAdmin, logout, switchDemoRole } = useAuth()
  const { currentTrack } = useAudioPlayer()
  const { t } = useI18n()
  const queryClient = useQueryClient()
  const navigate = useNavigate()
  const location = useLocation()
  const outletKey = location.pathname.startsWith('/admin') ? '/admin' : location.pathname
  const [collapsed, setCollapsed] = useState(false)
  const [mobileOpen, setMobileOpen] = useState(false)
  const [searchOpen, setSearchOpen] = useState(false)
  const [shortcutsOpen, setShortcutsOpen] = useState(false)
  const [switchingRole, setSwitchingRole] = useState(false)
  const [avatarFailed, setAvatarFailed] = useState(false)
  const pendingGAtRef = useRef<number>(0)
  const demoActive = isDemoMode()

  useEffect(() => {
    setAvatarFailed(false)
  }, [user?.PrimaryImageTag, auth?.userId])

  const handleToggleDemoRole = async () => {
    setSwitchingRole(true)
    try {
      await switchDemoRole(isAdmin ? 'guest' : 'admin')
      await queryClient.invalidateQueries()
    } finally {
      setSwitchingRole(false)
    }
  }

  const { data: viewsData } = useQuery({
    queryKey: ['userViews', auth?.userId],
    queryFn: () => api.getUserViews(auth!.userId),
    enabled: Boolean(auth?.userId),
    staleTime: 60_000,
  })

  const canAccessLiveTv = Boolean(
    user?.Policy?.IsAdministrator || user?.Policy?.EnableLiveTvAccess,
  )

  const { data: liveTvInfo } = useQuery({
    queryKey: ['liveTvInfo', auth?.userId, canAccessLiveTv],
    queryFn: () => api.getLiveTvInfo().catch(() => null),
    enabled: Boolean(auth?.userId) && canAccessLiveTv,
    staleTime: 60_000,
    retry: false,
  })

  const views = viewsData?.Items || []

  // 全局浏览快捷键: Cmd/Ctrl+K, /, ?, g then h
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault()
        setSearchOpen((prev) => !prev)
        return
      }
      if (e.key === 'Escape' && shortcutsOpen) {
        setShortcutsOpen(false)
        return
      }
      if (e.metaKey || e.ctrlKey || e.altKey) return
      if (isEditableElement(e.target)) return

      const now = Date.now()
      if (e.key === '/') {
        e.preventDefault()
        pendingGAtRef.current = 0
        setSearchOpen(true)
        return
      }
      if (e.key === '?') {
        e.preventDefault()
        pendingGAtRef.current = 0
        setShortcutsOpen((prev) => !prev)
        return
      }
      const lower = e.key.toLowerCase()
      if (lower === 'g') {
        pendingGAtRef.current = now
        return
      }
      if (lower === 'h' && pendingGAtRef.current > 0 && now - pendingGAtRef.current <= 1000) {
        e.preventDefault()
        pendingGAtRef.current = 0
        navigate('/')
        return
      }
      pendingGAtRef.current = 0
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [navigate, shortcutsOpen])

  // 路由切换关闭移动端抽屉
  useEffect(() => {
    setMobileOpen(false)
  }, [location.pathname])

  const navLinkClass = ({ isActive }: { isActive: boolean }) =>
    `group flex items-center rounded-xl py-2.5 text-sm font-medium transition-all ${
      collapsed ? 'justify-center px-2' : 'gap-3 px-3'
    } ${
      isActive
        ? 'bg-gradient-to-r from-amber-500/20 to-orange-500/10 text-amber-400 ring-1 ring-amber-500/30'
        : 'text-zinc-400 hover:bg-white/6 hover:text-zinc-100'
    }`

  const sidebarContent = (
    <div className="flex h-full flex-col">
      {/* 品牌 Logo */}
      <div
        className={`flex items-center transition-all ${
          collapsed
            ? 'flex-col justify-center gap-2 px-2 py-3.5'
            : 'h-16 justify-between px-4'
        }`}
      >
        <Link to="/" className="flex shrink-0 items-center">
          <AmbraLogo
            size={collapsed ? 32 : 36}
            showWordmark={!collapsed}
            subtitle={collapsed ? undefined : 'Cinema Server'}
          />
        </Link>

        <button
          type="button"
          onClick={() => setCollapsed((c) => !c)}
          className={`hidden items-center justify-center rounded-lg text-zinc-400 hover:bg-white/8 hover:text-zinc-100 lg:flex ${
            collapsed ? 'h-7 w-7 bg-white/[0.04]' : 'p-1.5'
          }`}
          title={collapsed ? t('nav.expandSidebar') : t('nav.collapseSidebar')}
          aria-label={collapsed ? t('nav.expandSidebar') : t('nav.collapseSidebar')}
        >
          {collapsed ? <ChevronRight className="h-4 w-4" /> : <ChevronLeft className="h-4 w-4" />}
        </button>

        <button
          type="button"
          onClick={() => setMobileOpen(false)}
          aria-label={t('nav.closeSidebarMenu')}
          className="rounded-lg p-1.5 text-zinc-400 hover:bg-white/8 hover:text-zinc-100 lg:hidden"
        >
          <X className="h-5 w-5" />
        </button>
      </div>

      {/* 导航菜单 */}
      <nav className="flex-1 space-y-6 overflow-y-auto px-3 py-4">
        <div className="space-y-1">
          <NavLink to="/" end className={navLinkClass} title={t('nav.home')}>
            <Home className="h-4 w-4 shrink-0" />
            {!collapsed && <span>{t('nav.home')}</span>}
          </NavLink>
          <NavLink to="/trending" className={navLinkClass} title={t('nav.trending')}>
            <Flame className="h-4 w-4 shrink-0" />
            {!collapsed && <span>{t('nav.trending')}</span>}
          </NavLink>
          <NavLink to="/requests" className={navLinkClass} title={t('nav.requests')}>
            <Inbox className="h-4 w-4 shrink-0" />
            {!collapsed && <span>{t('nav.requests')}</span>}
          </NavLink>
          <NavLink to="/collections" className={navLinkClass} title={t('nav.collections')}>
            <Library className="h-4 w-4 shrink-0" />
            {!collapsed && <span>{t('nav.collections')}</span>}
          </NavLink>
          <NavLink to="/favorites" className={navLinkClass} title={t('nav.favorites')}>
            <Heart className="h-4 w-4 shrink-0" />
            {!collapsed && <span>{t('nav.favorites')}</span>}
          </NavLink>
          {liveTvInfo?.IsEnabled && canAccessLiveTv && (
            <NavLink to="/livetv" className={navLinkClass} title={t('nav.livetv')}>
              <Radio className="h-4 w-4 shrink-0" />
              {!collapsed && <span>{t('nav.livetv')}</span>}
            </NavLink>
          )}
          <NavLink to="/search" className={navLinkClass} title={t('search.title')}>
            <Search className="h-4 w-4 shrink-0" />
            {!collapsed && <span>{t('nav.search')}</span>}
          </NavLink>
        </div>

        {/* 媒体库 */}
        {views.length > 0 && (
          <div className="space-y-1">
            {!collapsed && (
              <p className="px-3 pb-1 text-[11px] font-semibold tracking-wider text-zinc-500 uppercase">
                {t('nav.libraries')}
              </p>
            )}
            {views.map((view) => {
              const Icon = libraryIcon(view)
              return (
                <NavLink
                  key={view.Id}
                  to={`/library/${view.Id}`}
                  className={navLinkClass}
                  title={view.Name}
                >
                  <Icon className="h-4 w-4 shrink-0" />
                  {!collapsed && <span className="truncate">{view.Name}</span>}
                </NavLink>
              )
            })}
          </div>
        )}

        {/* 系统管理（仅管理员可见） */}
        {isAdmin && (
          <div className="space-y-1">
            {!collapsed && (
              <p className="px-3 pb-1 text-[11px] font-semibold tracking-wider text-zinc-500 uppercase">
                {t('nav.console')}
              </p>
            )}
            <NavLink to="/admin" className={navLinkClass} title={t('nav.admin')}>
              <Settings className="h-4 w-4 shrink-0" />
              {!collapsed && <span>{t('nav.admin')}</span>}
            </NavLink>
          </div>
        )}
      </nav>

      {/* 用户信息与退出 */}
      <div className="border-t border-white/8 p-3">
        <div
          className={`flex rounded-xl bg-white/[0.03] ${
            collapsed
              ? 'flex-col items-center gap-2 px-1.5 py-2'
              : 'items-center justify-between gap-2 px-2.5 py-2'
          }`}
        >
          <Link
            to="/profile"
            title={t('nav.profile')}
            className={`flex min-w-0 items-center gap-2.5 rounded-lg transition-colors hover:text-amber-300 ${
              collapsed ? 'justify-center' : 'flex-1'
            }`}
          >
            <div className="flex h-8 w-8 shrink-0 items-center justify-center overflow-hidden rounded-full bg-gradient-to-br from-amber-500/30 to-orange-500/20 text-xs font-bold text-amber-300 ring-1 ring-amber-400/30">
              {auth?.userId && user?.PrimaryImageTag && !avatarFailed ? (
                <img
                  src={getUserImageUrl(auth.userId, user.PrimaryImageTag)}
                  alt={auth.userName}
                  onError={() => setAvatarFailed(true)}
                  className="h-full w-full object-cover"
                />
              ) : (
                (auth?.userName || 'U').slice(0, 1).toUpperCase()
              )}
            </div>
            {!collapsed && (
              <div className="min-w-0">
                <p className="truncate text-sm font-medium text-zinc-100">{auth?.userName}</p>
                <p className="text-[11px] text-zinc-500">
                  {isAdmin ? t('nav.roleAdmin') : t('nav.roleMember')}
                </p>
              </div>
            )}
          </Link>
          <button
            type="button"
            onClick={() => {
              logout()
              navigate('/login')
            }}
            title={t('nav.logout')}
            aria-label={t('nav.logout')}
            className="rounded-lg p-1.5 text-zinc-400 transition-colors hover:bg-red-500/15 hover:text-red-400"
          >
            <LogOut className="h-4 w-4" />
          </button>
        </div>
      </div>
    </div>
  )

  return (
    <div className="flex min-h-screen bg-[var(--ambra-bg-canvas)] text-zinc-100">
      {/* 桌面端固定侧边栏 */}
      <aside
        className={`hidden shrink-0 border-r border-white/8 bg-[var(--ambra-bg-sidebar)]/95 transition-all duration-300 lg:block ${
          collapsed ? 'w-[74px]' : 'w-60'
        }`}
      >
        <div className="sticky top-0 h-screen">{sidebarContent}</div>
      </aside>

      {/* 移动端抽屉侧边栏 */}
      {mobileOpen && (
        <div className="fixed inset-0 z-40 flex lg:hidden">
          <div className="fixed inset-0 bg-black/70 backdrop-blur-sm" onClick={() => setMobileOpen(false)} />
          <aside className="relative z-10 w-64 border-r border-white/10 bg-[var(--ambra-bg-sidebar)]">
            {sidebarContent}
          </aside>
        </div>
      )}

      {/* 主内容区 */}
      <div className="flex min-w-0 flex-1 flex-col overflow-x-clip">
        {/* Serverless Demo 顶部克制提示条（仅 Demo 模式渲染） */}
        {demoActive && (
          <div className="flex flex-wrap items-center justify-between gap-2 border-b border-amber-500/20 bg-gradient-to-r from-amber-500/12 via-orange-500/8 to-amber-500/12 px-4 py-1.5 text-xs text-amber-200/95 lg:px-8">
            <div className="flex min-w-0 items-center gap-2">
              <Sparkles className="h-3.5 w-3.5 shrink-0 text-amber-400" />
              <span className="truncate">
                <strong className="font-semibold text-amber-300">{t('nav.demoTitle')}</strong>
                <span className="hidden sm:inline">{t('nav.demoDesc')}</span>
              </span>
            </div>
            <button
              type="button"
              disabled={switchingRole}
              onClick={() => void handleToggleDemoRole()}
              className="inline-flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-lg border border-amber-400/35 bg-amber-500/15 px-2.5 py-1 text-[11px] font-medium text-amber-200 transition-colors hover:bg-amber-500/25 disabled:opacity-50"
            >
              {isAdmin ? (
                <>
                  <ShieldCheck className="h-3.5 w-3.5 shrink-0 text-amber-300" />
                  <span>{t('nav.demoSwitchGuest')}</span>
                </>
              ) : (
                <>
                  <UserCheck className="h-3.5 w-3.5 shrink-0 text-sky-300" />
                  <span>{t('nav.demoSwitchAdmin')}</span>
                </>
              )}
            </button>
          </div>
        )}

        {/* 管理员实时媒体库扫描与刮削进度顶栏 */}
        {isAdmin && <ScanProgressBar variant="banner" />}

        {/* 顶部毛玻璃导航条 */}
        <header className="sticky top-0 z-30 flex h-16 items-center justify-between gap-2 border-b border-white/6 bg-[var(--ambra-bg-header)] px-3 backdrop-blur-xl sm:gap-4 sm:px-4 lg:px-8">
          <div className="flex min-w-0 flex-1 items-center gap-2 sm:gap-3">
            <button
              type="button"
              onClick={() => setMobileOpen(true)}
              aria-label={t('nav.openNavMenu')}
              className="shrink-0 rounded-xl p-2 text-zinc-400 hover:bg-white/8 hover:text-zinc-100 lg:hidden"
            >
              <Menu className="h-5 w-5" />
            </button>

            <button
              type="button"
              onClick={() => setSearchOpen(true)}
              className="flex h-9 min-w-0 flex-1 items-center justify-between gap-2 rounded-xl border border-white/10 bg-white/[0.04] px-3 text-sm text-zinc-400 transition-all hover:border-amber-400/40 hover:bg-white/[0.07] hover:text-zinc-200 sm:w-80 sm:flex-initial sm:gap-3 sm:px-3.5 md:w-96"
            >
              <span className="flex min-w-0 items-center gap-2 truncate sm:gap-2.5">
                <Search className="h-4 w-4 shrink-0 text-zinc-400" />
                <span className="truncate">{t('nav.searchPlaceholder')}</span>
              </span>
              <kbd className="hidden shrink-0 rounded-md border border-white/10 bg-black/40 px-1.5 py-0.5 text-[11px] font-medium text-zinc-400 sm:inline-block">
                ⌘K
              </kbd>
            </button>
          </div>

          <div className="flex shrink-0 items-center gap-1.5 sm:gap-2">
            <ThemeSwitcher compact />
            <LanguageSwitcher compact />
            <NotificationBell />
            <Link
              to="/favorites"
              className="hidden h-9 shrink-0 items-center gap-1.5 whitespace-nowrap rounded-xl px-3 text-xs font-medium text-zinc-400 transition-colors hover:bg-white/8 hover:text-zinc-100 sm:inline-flex"
            >
              <FolderHeart className="h-4 w-4 shrink-0 text-amber-400/80" />
              <span>{t('nav.favoritesShort')}</span>
            </Link>
          </div>
        </header>

        <main className={`flex-1 ${currentTrack ? 'pb-40 lg:pb-32' : 'pb-16'}`}>
          <div key={outletKey} className="animate-page-enter">
            <Outlet />
          </div>
        </main>
      </div>

      <AudioPlayerBar />
      <SearchModal open={searchOpen} onClose={() => setSearchOpen(false)} />

      {shortcutsOpen && (
        <div
          data-testid="keyboard-shortcuts-modal"
          role="dialog"
          aria-modal="true"
          aria-label={t('shortcuts.title')}
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4 backdrop-blur-sm"
          onClick={() => setShortcutsOpen(false)}
        >
          <div
            className="w-full max-w-md rounded-2xl border border-white/10 bg-zinc-950 p-5 text-zinc-100 shadow-2xl"
            onClick={(e) => e.stopPropagation()}
          >
            <div className="mb-4 flex items-center justify-between border-b border-white/10 pb-3">
              <div className="flex items-center gap-2">
                <Keyboard className="h-4 w-4 text-amber-400" />
                <h2 className="text-sm font-semibold">{t('shortcuts.title')}</h2>
              </div>
              <button
                type="button"
                onClick={() => setShortcutsOpen(false)}
                aria-label={t('common.close')}
                className="rounded-lg p-1 text-zinc-400 hover:bg-white/10 hover:text-white"
              >
                <X className="h-4 w-4" />
              </button>
            </div>
            <div className="space-y-2.5 text-xs">
              <div className="flex items-center justify-between rounded-lg bg-white/[0.03] px-3 py-2">
                <span className="text-zinc-300">{t('shortcuts.focusSearch')}</span>
                <div className="flex items-center gap-1">
                  <kbd className="rounded bg-white/10 px-1.5 py-0.5 font-mono text-zinc-200">/</kbd>
                  <span className="text-zinc-500">/</span>
                  <kbd className="rounded bg-white/10 px-1.5 py-0.5 font-mono text-zinc-200">⌘K</kbd>
                </div>
              </div>
              <div className="flex items-center justify-between rounded-lg bg-white/[0.03] px-3 py-2">
                <span className="text-zinc-300">{t('shortcuts.goHome')}</span>
                <div className="flex items-center gap-1">
                  <kbd className="rounded bg-white/10 px-1.5 py-0.5 font-mono text-zinc-200">g</kbd>
                  <span className="text-zinc-500">→</span>
                  <kbd className="rounded bg-white/10 px-1.5 py-0.5 font-mono text-zinc-200">h</kbd>
                </div>
              </div>
              <div className="flex items-center justify-between rounded-lg bg-white/[0.03] px-3 py-2">
                <span className="text-zinc-300">{t('shortcuts.showHelp')}</span>
                <kbd className="rounded bg-white/10 px-1.5 py-0.5 font-mono text-zinc-200">?</kbd>
              </div>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
