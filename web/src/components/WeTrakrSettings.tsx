import { api } from '../api/client'
import type { UserWeTrakrStatus } from '../api/types'
import { PersonalTrackerCard } from './PersonalTrackerCard'

export function WeTrakrSettings({ userId }: { userId: string }) {
  return (
    <PersonalTrackerCard<UserWeTrakrStatus>
      userId={userId}
      providerKey="wetrakr"
      accentClass="text-violet-400"
      buttonClass="bg-violet-500 hover:bg-violet-400"
      focusClass="focus:border-violet-400/60"
      getStatus={() => api.getUserWeTrakr()}
      updateStatus={(cfg) => api.updateUserWeTrakr(cfg)}
      disconnect={() => api.disconnectUserWeTrakr()}
      startDeviceAuth={(req) => api.startWeTrakrDeviceAuth(req)}
      pollDeviceToken={() => api.pollWeTrakrDeviceToken()}
      emptyStatus={(enabled) => ({
        Enabled: enabled,
        Configured: false,
        ClientId: '',
        AccessTokenConfigured: false,
        RefreshTokenConfigured: false,
        ScrobblePlayback: true,
        SyncWatched: true,
      })}
    />
  )
}
