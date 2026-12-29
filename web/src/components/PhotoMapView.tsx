import { useMemo, useState } from 'react'
import { Globe, MapPin } from 'lucide-react'
import { getImageUrl } from '../api/client'
import type { BaseItemDto } from '../api/types'
import { useI18n } from '../i18n/I18nContext'

interface PhotoMapViewProps {
  photos: BaseItemDto[]
  onSelectPhoto: (photo: BaseItemDto) => void
}

interface ProjectedPhoto {
  photo: BaseItemDto
  lat: number
  lon: number
  x: number
  y: number
}

interface PinCluster {
  id: string
  x: number
  y: number
  lat: number
  lon: number
  items: ProjectedPhoto[]
}

const MAP_WIDTH = 1000
const MAP_HEIGHT = 500
const CLUSTER_RADIUS = 22

export function projectLatLon(lat: number, lon: number): { x: number; y: number } {
  const clampedLat = Math.max(-90, Math.min(90, lat))
  const clampedLon = Math.max(-180, Math.min(180, lon))
  const x = ((clampedLon + 180) / 360) * MAP_WIDTH
  const y = ((90 - clampedLat) / 180) * MAP_HEIGHT
  return { x, y }
}

function formatCoord(lat: number, lon: number): string {
  const latDir = lat >= 0 ? 'N' : 'S'
  const lonDir = lon >= 0 ? 'E' : 'W'
  return `${Math.abs(lat).toFixed(3)}°${latDir}, ${Math.abs(lon).toFixed(3)}°${lonDir}`
}

// Simplified equirectangular continent paths (zero external tile dependency)
const CONTINENT_PATHS = [
  // North America
  'M 65 95 L 155 60 L 245 72 L 295 110 L 270 165 L 225 190 L 195 225 L 165 210 L 135 160 L 85 135 Z',
  // Greenland
  'M 325 32 L 400 28 L 415 68 L 365 88 L 330 66 Z',
  // South America
  'M 235 235 L 295 245 L 340 290 L 325 355 L 285 415 L 260 405 L 250 340 L 228 285 Z',
  // Europe
  'M 455 72 L 545 65 L 575 95 L 555 135 L 505 142 L 462 128 L 448 102 Z',
  // Africa
  'M 455 152 L 545 150 L 595 205 L 575 280 L 540 355 L 495 340 L 478 265 L 442 215 Z',
  // Asia
  'M 555 62 L 735 55 L 865 82 L 880 135 L 820 185 L 775 228 L 710 218 L 650 185 L 590 165 L 560 125 Z',
  // Japan / East Asia islands
  'M 862 138 L 884 128 L 892 152 L 870 166 Z',
  // Maritime SE Asia
  'M 770 245 L 835 252 L 845 270 L 775 268 Z',
  // Australia
  'M 785 305 L 875 298 L 895 355 L 845 385 L 788 362 Z',
  // New Zealand
  'M 920 375 L 942 365 L 948 395 L 925 405 Z',
]

export function PhotoMapView({ photos, onSelectPhoto }: PhotoMapViewProps) {
  const { t, formatDateTime } = useI18n()
  const [hoveredClusterId, setHoveredClusterId] = useState<string | null>(null)
  const [activeClusterId, setActiveClusterId] = useState<string | null>(null)

  const geotagged = useMemo<ProjectedPhoto[]>(() => {
    const out: ProjectedPhoto[] = []
    for (const photo of photos) {
      if (
        typeof photo.Latitude === 'number' &&
        typeof photo.Longitude === 'number' &&
        Number.isFinite(photo.Latitude) &&
        Number.isFinite(photo.Longitude)
      ) {
        const { x, y } = projectLatLon(photo.Latitude, photo.Longitude)
        out.push({ photo, lat: photo.Latitude, lon: photo.Longitude, x, y })
      }
    }
    return out
  }, [photos])

  const clusters = useMemo<PinCluster[]>(() => {
    const result: PinCluster[] = []
    for (const item of geotagged) {
      let merged = false
      for (const c of result) {
        const dx = c.x - item.x
        const dy = c.y - item.y
        if (Math.hypot(dx, dy) <= CLUSTER_RADIUS) {
          c.items.push(item)
          const n = c.items.length
          c.x = (c.x * (n - 1) + item.x) / n
          c.y = (c.y * (n - 1) + item.y) / n
          c.lat = (c.lat * (n - 1) + item.lat) / n
          c.lon = (c.lon * (n - 1) + item.lon) / n
          merged = true
          break
        }
      }
      if (!merged) {
        result.push({
          id: `cluster-${item.photo.Id}`,
          x: item.x,
          y: item.y,
          lat: item.lat,
          lon: item.lon,
          items: [item],
        })
      }
    }
    return result
  }, [geotagged])

  const activeCluster = useMemo(
    () => clusters.find((c) => c.id === activeClusterId) || null,
    [clusters, activeClusterId],
  )
  const hoveredCluster = useMemo(
    () => clusters.find((c) => c.id === hoveredClusterId) || null,
    [clusters, hoveredClusterId],
  )

  if (geotagged.length === 0) {
    return (
      <div
        data-testid="photo-map-empty"
        className="rounded-2xl border border-dashed border-white/12 bg-white/[0.02] px-6 py-16 text-center"
      >
        <div className="mx-auto mb-3 flex h-12 w-12 items-center justify-center rounded-2xl bg-amber-500/15 text-amber-400">
          <Globe className="h-6 w-6" />
        </div>
        <p className="text-sm font-medium text-zinc-200">{t('photoMap.noGpsTitle')}</p>
        <p className="mt-1 text-xs text-zinc-400">{t('photoMap.noGpsDesc')}</p>
      </div>
    )
  }

  const displayedList = activeCluster ? activeCluster.items : geotagged

  return (
    <div data-testid="photo-map-view" className="space-y-5">
      {/* Interactive Equirectangular World Map SVG */}
      <div className="ambra-media-surface relative overflow-hidden rounded-2xl border border-white/10 bg-[#0b0e17] p-3 shadow-xl">
        <div className="mb-2 flex flex-wrap items-center justify-between gap-2 px-1 text-xs text-zinc-400">
          <span className="inline-flex items-center gap-1.5 font-medium text-zinc-200">
            <Globe className="h-4 w-4 text-amber-400" />
            <span>{t('photoMap.title')}</span>
          </span>
          <div className="flex items-center gap-2">
            <span>{t('photoMap.geotaggedCount', { count: geotagged.length })}</span>
            {activeCluster && (
              <button
                type="button"
                onClick={() => setActiveClusterId(null)}
                className="rounded-lg border border-amber-400/30 bg-amber-500/15 px-2 py-0.5 text-[11px] font-medium text-amber-300 hover:bg-amber-500/25"
              >
                {t('photoMap.showAllPins')}
              </button>
            )}
          </div>
        </div>

        <div className="relative w-full overflow-hidden rounded-xl border border-white/8 bg-[#070a12]">
          <svg
            data-testid="photo-map-svg"
            viewBox={`0 0 ${MAP_WIDTH} ${MAP_HEIGHT}`}
            className="block h-auto w-full select-none"
            role="img"
            aria-label={t('photoMap.title')}
          >
            {/* Ocean background */}
            <rect x={0} y={0} width={MAP_WIDTH} height={MAP_HEIGHT} fill="#080d18" />

            {/* Graticule grid lines */}
            {[-60, -30, 0, 30, 60].map((lat) => {
              const { y } = projectLatLon(lat, 0)
              return (
                <line
                  key={`lat-${lat}`}
                  x1={0}
                  y1={y}
                  x2={MAP_WIDTH}
                  y2={y}
                  stroke={lat === 0 ? 'rgba(255,255,255,0.12)' : 'rgba(255,255,255,0.05)'}
                  strokeDasharray={lat === 0 ? undefined : '4 6'}
                />
              )
            })}
            {[-120, -60, 0, 60, 120].map((lon) => {
              const { x } = projectLatLon(0, lon)
              return (
                <line
                  key={`lon-${lon}`}
                  x1={x}
                  y1={0}
                  x2={x}
                  y2={MAP_HEIGHT}
                  stroke={lon === 0 ? 'rgba(255,255,255,0.12)' : 'rgba(255,255,255,0.05)'}
                  strokeDasharray={lon === 0 ? undefined : '4 6'}
                />
              )
            })}

            {/* Continents */}
            {CONTINENT_PATHS.map((d, idx) => (
              <path
                key={idx}
                d={d}
                fill="#172033"
                stroke="rgba(148, 163, 184, 0.28)"
                strokeWidth={1.2}
                strokeLinejoin="round"
              />
            ))}

            {/* GPS Pin Markers / Clusters */}
            {clusters.map((cluster) => {
              const isMulti = cluster.items.length > 1
              const isActive = activeClusterId === cluster.id
              const isHovered = hoveredClusterId === cluster.id
              const radius = isMulti ? 12 : 7
              return (
                <g
                  key={cluster.id}
                  data-testid={`photo-map-pin-${cluster.items[0].photo.Id}`}
                  transform={`translate(${cluster.x}, ${cluster.y})`}
                  className="cursor-pointer"
                  onMouseEnter={() => setHoveredClusterId(cluster.id)}
                  onMouseLeave={() => setHoveredClusterId(null)}
                  onClick={() => {
                    if (isMulti) {
                      setActiveClusterId((prev) => (prev === cluster.id ? null : cluster.id))
                    } else {
                      onSelectPhoto(cluster.items[0].photo)
                    }
                  }}
                >
                  <circle
                    r={radius + (isHovered || isActive ? 7 : 4)}
                    fill="rgba(245, 158, 11, 0.24)"
                  />
                  <circle
                    r={radius}
                    fill={isActive ? '#fde047' : '#f59e0b'}
                    stroke="#09090b"
                    strokeWidth={2}
                  />
                  {isMulti && (
                    <text
                      textAnchor="middle"
                      dominantBaseline="central"
                      fill="#09090b"
                      fontSize={10}
                      fontWeight={700}
                    >
                      {cluster.items.length}
                    </text>
                  )}
                </g>
              )
            })}
          </svg>

          {/* Hover tooltip */}
          {hoveredCluster && (
            <div
              data-testid="photo-map-tooltip"
              className="pointer-events-none absolute bottom-3 left-3 max-w-xs rounded-xl border border-white/15 bg-zinc-950/90 px-3 py-2 text-xs shadow-2xl backdrop-blur-md"
            >
              <p className="truncate font-semibold text-zinc-100">
                {hoveredCluster.items.length > 1
                  ? t('photoMap.clusterPhotos', { count: hoveredCluster.items.length })
                  : hoveredCluster.items[0].photo.Name}
              </p>
              <p className="mt-0.5 font-mono text-[11px] text-amber-300">
                {formatCoord(hoveredCluster.lat, hoveredCluster.lon)}
              </p>
            </div>
          )}
        </div>
      </div>

      {/* Geotagged Locations List */}
      <div className="space-y-2.5">
        <h3 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-zinc-400">
          <MapPin className="h-3.5 w-3.5 text-amber-400" />
          <span>{t('photoMap.locationsListTitle')}</span>
        </h3>
        <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
          {displayedList.map(({ photo, lat, lon }) => {
            const thumb = getImageUrl(photo.Id, 'Primary', {
              maxWidth: 240,
              tag: photo.ImageTags?.Primary,
            })
            return (
              <button
                key={photo.Id}
                type="button"
                data-testid={`photo-map-location-${photo.Id}`}
                onClick={() => onSelectPhoto(photo)}
                className="flex items-center gap-3 rounded-xl border border-white/8 bg-white/[0.02] p-2.5 text-left transition-colors hover:border-amber-400/40 hover:bg-white/[0.05]"
              >
                <div className="h-14 w-14 shrink-0 overflow-hidden rounded-lg bg-zinc-900">
                  {thumb ? (
                    <img
                      src={thumb}
                      alt={photo.Name}
                      className="h-full w-full object-cover"
                      loading="lazy"
                    />
                  ) : (
                    <div className="flex h-full w-full items-center justify-center text-zinc-600">
                      <MapPin className="h-5 w-5" />
                    </div>
                  )}
                </div>
                <div className="min-w-0 flex-1">
                  <p className="truncate text-xs font-semibold text-zinc-100">{photo.Name}</p>
                  <p className="mt-0.5 font-mono text-[11px] text-amber-300/90">
                    {formatCoord(lat, lon)}
                  </p>
                  {(photo.PremiereDate || photo.DateCreated) && (
                    <p className="mt-0.5 text-[11px] text-zinc-500">
                      {formatDateTime(photo.PremiereDate || photo.DateCreated || '')}
                    </p>
                  )}
                </div>
              </button>
            )
          })}
        </div>
      </div>
    </div>
  )
}
