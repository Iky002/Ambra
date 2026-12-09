import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { Bookmark, Heart, Loader2 } from 'lucide-react'
import { api } from '../api/client'
import { MediaCard } from '../components/MediaCard'
import { QueryErrorState } from '../components/QueryErrorState'
import { useAuth } from '../context/AuthContext'
import { useI18n } from '../i18n/I18nContext'

const FAVORITES_PAGE_SIZE = 48

type FavoritesTab = 'favorites' | 'watchlist'

export function FavoritesPage() {
  const { auth } = useAuth()
  const { t } = useI18n()
  const userId = auth!.userId
  const [activeTab, setActiveTab] = useState<FavoritesTab>('favorites')
  const [limit, setLimit] = useState(FAVORITES_PAGE_SIZE)

  const favQuery = useQuery({
    queryKey: ['favorites', userId, limit],
    queryFn: () =>
      api.getItems(userId, {
        filters: 'IsFavorite',
        includeItemTypes: 'Movie,Series,Episode,MusicAlbum,MusicArtist,Audio,AudioBook,Book,Photo',
        sortBy: 'SortName',
        sortOrder: 'Ascending',
        startIndex: 0,
        limit,
      }),
    enabled: activeTab === 'favorites',
    placeholderData: (prev) => prev,
  })

  const watchlistQuery = useQuery({
    queryKey: ['watchlist', userId, limit],
    queryFn: () => api.getWatchlist(0, limit),
    enabled: activeTab === 'watchlist',
    placeholderData: (prev) => prev,
  })

  const activeQuery = activeTab === 'favorites' ? favQuery : watchlistQuery
  const items = activeQuery.data?.Items || []
  const total = activeQuery.data?.TotalRecordCount ?? items.length
  const hasMore = items.length < total

  return (
    <div className="space-y-6 px-4 pt-6 lg:px-8">
      <div className="flex flex-wrap items-center justify-between gap-4 border-b border-white/8 pb-5">
        <div className="flex items-center gap-3">
          <div
            className={`flex h-10 w-10 items-center justify-center rounded-xl ${
              activeTab === 'favorites'
                ? 'bg-rose-500/15 text-rose-400'
                : 'bg-amber-500/15 text-amber-400'
            }`}
          >
            {activeTab === 'favorites' ? (
              <Heart className="h-5 w-5 fill-current" />
            ) : (
              <Bookmark className="h-5 w-5 fill-current" />
            )}
          </div>
          <div>
            <h1 className="text-2xl font-bold text-white">
              {activeTab === 'favorites' ? t('favorites.title') : t('watchlist.title')}
            </h1>
            <p className="text-xs text-zinc-400">
              {t('favorites.subtitleCount', { count: total })}
            </p>
          </div>
        </div>

        <div className="inline-flex rounded-xl border border-white/10 bg-white/[0.03] p-1">
          <button
            type="button"
            onClick={() => setActiveTab('favorites')}
            className={`inline-flex items-center gap-1.5 rounded-lg px-3.5 py-1.5 text-xs font-medium transition-colors ${
              activeTab === 'favorites'
                ? 'bg-rose-500/20 text-rose-200'
                : 'text-zinc-400 hover:text-zinc-100'
            }`}
          >
            <Heart className="h-3.5 w-3.5" />
            <span>{t('favorites.title')}</span>
          </button>
          <button
            type="button"
            onClick={() => setActiveTab('watchlist')}
            className={`inline-flex items-center gap-1.5 rounded-lg px-3.5 py-1.5 text-xs font-medium transition-colors ${
              activeTab === 'watchlist'
                ? 'bg-amber-500/20 text-amber-200'
                : 'text-zinc-400 hover:text-zinc-100'
            }`}
          >
            <Bookmark className="h-3.5 w-3.5" />
            <span>{t('watchlist.title')}</span>
          </button>
        </div>
      </div>

      {activeQuery.isLoading ? (
        <div className="flex h-64 items-center justify-center">
          <Loader2 className="h-7 w-7 animate-spin text-amber-400" />
        </div>
      ) : activeQuery.isError ? (
        <QueryErrorState
          title={t('favorites.loadError')}
          error={activeQuery.error}
          onRetry={() => void activeQuery.refetch()}
          backTo="/"
        />
      ) : items.length === 0 ? (
        <div className="rounded-2xl border border-white/8 bg-white/[0.02] py-20 text-center">
          <p className="text-sm font-medium text-zinc-300">
            {activeTab === 'favorites' ? t('favorites.emptyTitle') : t('watchlist.emptyTitle')}
          </p>
          <p className="mt-1.5 text-xs text-zinc-500">
            {activeTab === 'favorites' ? t('favorites.emptyDesc') : t('watchlist.emptyDesc')}
          </p>
        </div>
      ) : (
        <div className="space-y-6">
          <div className="grid grid-cols-2 gap-4 sm:grid-cols-3 md:grid-cols-4 lg:grid-cols-5 xl:grid-cols-6">
            {items.map((item) => (
              <MediaCard key={item.Id} item={item} />
            ))}
          </div>
          {hasMore && (
            <div className="flex justify-center pt-2">
              <button
                type="button"
                disabled={activeQuery.isFetching}
                onClick={() => setLimit((prev) => prev + FAVORITES_PAGE_SIZE)}
                className="inline-flex items-center gap-2 rounded-xl border border-white/10 bg-white/[0.05] px-5 py-2.5 text-xs font-medium text-zinc-200 transition-colors hover:border-amber-400/40 hover:bg-white/10 disabled:opacity-50"
              >
                {activeQuery.isFetching && (
                  <Loader2 className="h-3.5 w-3.5 animate-spin text-amber-400" />
                )}
                <span>
                  {t('favorites.loadMoreCount', { shown: items.length, total })}
                </span>
              </button>
            </div>
          )}
        </div>
      )}
    </div>
  )
}
