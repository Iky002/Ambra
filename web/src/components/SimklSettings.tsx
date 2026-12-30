import { api } from '../api/client'
import type { UserSimklStatus } from '../api/types'
import { PersonalTrackerCard } from './PersonalTrackerCard'

export function SimklSettings({ userId }: { userId: string }) {
  return (
    <PersonalTrackerCard<UserSimklStatus>
      userId={userId}
      providerKey="simkl"
      accentClass="text-sky-400"
      buttonClass="bg-sky-500 hover:bg-sky-400"
      focusClass="focus:border-sky-400/60"
      supportsClientSecret
      getStatus={() => api.getUserSimkl()}
      updateStatus={(cfg) => api.updateUserSimkl(cfg)}
      disconnect={() => api.disconnectUserSimkl()}
      startDeviceAuth={(req) => api.startSimklDeviceAuth(req)}
      pollDeviceToken={() => api.pollSimklDeviceToken()}
      emptyStatus={(enabled) => ({
        Enabled: enabled,
        Configured: false,
        ClientId: '',
        ClientSecretConfigured: false,
        AccessTokenConfigured: false,
        RefreshTokenConfigured: false,
        ScrobblePlayback: true,
        SyncWatched: true,
      })}
    />
  )
}
