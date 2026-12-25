package livetv

import (
	"strings"
	"sync"
	"time"
)

type tunerLeaseEntry struct {
	expiresAt time.Time // zero means held until explicitly released
	refCount  int       // used when multiple viewers share a multiplexed channel lease
}

func (h *Handler) ensureTunerLeaseMapsLocked() {
	if h.tunerLeases == nil {
		h.tunerLeases = make(map[string]map[string]*tunerLeaseEntry)
	}
	if h.recordingTunerLeases == nil {
		h.recordingTunerLeases = make(map[string]string)
	}
}

func (h *Handler) tunerCountForHost(tunerHostID string) int {
	id := strings.TrimSpace(tunerHostID)
	if id == "" {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, th := range h.state.TunerHosts {
		if th.Id == id {
			if th.TunerCount > 0 {
				return th.TunerCount
			}
			return 0
		}
	}
	return 0
}

func (h *Handler) pruneExpiredTunerLeasesLocked(tunerHostID string, now time.Time) {
	leases := h.tunerLeases[tunerHostID]
	for k, entry := range leases {
		if !entry.expiresAt.IsZero() && now.After(entry.expiresAt) {
			delete(leases, k)
		}
	}
	if len(leases) == 0 {
		delete(h.tunerLeases, tunerHostID)
	}
}

// tryAcquireTunerLease attempts to acquire (or refresh/share) a tuner slot for tunerHostID.
// When ttl == 0, the lease is held until the returned release function is called (supporting
// reference counting when shared==true for multiplexed channel viewers).
// When ttl > 0, the lease is a sliding TTL lease (used by HLS/transcode requests) and the
// returned release function is a no-op.
func (h *Handler) tryAcquireTunerLease(tunerHostID, leaseKey string, ttl time.Duration, shared bool) (func(), bool) {
	hostID := strings.TrimSpace(tunerHostID)
	if hostID == "" {
		return func() {}, true
	}
	limit := h.tunerCountForHost(hostID)
	if limit <= 0 {
		return func() {}, true
	}

	now := h.nowUTC()
	h.tunerLeaseMu.Lock()
	h.ensureTunerLeaseMapsLocked()
	h.pruneExpiredTunerLeasesLocked(hostID, now)

	leases := h.tunerLeases[hostID]
	if existing, exists := leases[leaseKey]; exists {
		if ttl > 0 {
			existing.expiresAt = now.Add(ttl)
			h.tunerLeaseMu.Unlock()
			return func() {}, true
		}
		if shared {
			existing.refCount++
			h.tunerLeaseMu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					h.releaseTunerLeaseRef(hostID, leaseKey)
				})
			}, true
		}
		// Non-shared duplicate key: already held.
		h.tunerLeaseMu.Unlock()
		var once sync.Once
		return func() {
			once.Do(func() {
				h.releaseTunerLease(hostID, leaseKey)
			})
		}, true
	}

	if len(leases) >= limit {
		h.tunerLeaseMu.Unlock()
		return nil, false
	}

	if leases == nil {
		leases = make(map[string]*tunerLeaseEntry)
		h.tunerLeases[hostID] = leases
	}
	entry := &tunerLeaseEntry{refCount: 1}
	if ttl > 0 {
		entry.expiresAt = now.Add(ttl)
	}
	leases[leaseKey] = entry
	h.tunerLeaseMu.Unlock()

	if ttl > 0 {
		return func() {}, true
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if shared {
				h.releaseTunerLeaseRef(hostID, leaseKey)
			} else {
				h.releaseTunerLease(hostID, leaseKey)
			}
		})
	}, true
}

func (h *Handler) releaseTunerLeaseRef(tunerHostID, leaseKey string) {
	h.tunerLeaseMu.Lock()
	defer h.tunerLeaseMu.Unlock()
	leases := h.tunerLeases[tunerHostID]
	if leases == nil {
		return
	}
	if entry, ok := leases[leaseKey]; ok {
		entry.refCount--
		if entry.refCount <= 0 {
			delete(leases, leaseKey)
		}
	}
	if len(leases) == 0 {
		delete(h.tunerLeases, tunerHostID)
	}
}

func (h *Handler) releaseTunerLease(tunerHostID, leaseKey string) {
	h.tunerLeaseMu.Lock()
	defer h.tunerLeaseMu.Unlock()
	leases := h.tunerLeases[tunerHostID]
	if leases == nil {
		return
	}
	delete(leases, leaseKey)
	if len(leases) == 0 {
		delete(h.tunerLeases, tunerHostID)
	}
}

// promoteTunerLeaseToTTL atomically converts a synchronous tuner lease (oldKey) into a sliding
// TTL lease (newKey) under tunerLeaseMu so no slot gap occurs during HLS sniff promotion.
func (h *Handler) promoteTunerLeaseToTTL(tunerHostID, oldKey, newKey string, ttl time.Duration) bool {
	hostID := strings.TrimSpace(tunerHostID)
	if hostID == "" {
		return true
	}
	limit := h.tunerCountForHost(hostID)
	if limit <= 0 {
		return true
	}
	now := h.nowUTC()
	h.tunerLeaseMu.Lock()
	defer h.tunerLeaseMu.Unlock()
	h.ensureTunerLeaseMapsLocked()
	h.pruneExpiredTunerLeasesLocked(hostID, now)

	leases := h.tunerLeases[hostID]
	if leases == nil {
		leases = make(map[string]*tunerLeaseEntry)
		h.tunerLeases[hostID] = leases
	}
	releaseOld := func() {
		if oldKey != "" && oldKey != newKey {
			if oldEntry, ok := leases[oldKey]; ok {
				oldEntry.refCount--
				if oldEntry.refCount <= 0 {
					delete(leases, oldKey)
				}
			}
		}
	}
	if existing, exists := leases[newKey]; exists {
		releaseOld()
		existing.expiresAt = now.Add(ttl)
		return true
	}
	projectedLen := len(leases)
	if oldKey != "" && oldKey != newKey {
		if oldEntry, ok := leases[oldKey]; ok && oldEntry.refCount <= 1 {
			projectedLen--
		}
	}
	if projectedLen >= limit {
		return false
	}
	releaseOld()
	leases[newKey] = &tunerLeaseEntry{
		refCount:  1,
		expiresAt: now.Add(ttl),
	}
	return true
}

// ActiveTunerLeaseCount returns the number of currently active tuner leases for tunerHostID.
func (h *Handler) ActiveTunerLeaseCount(tunerHostID string) int {
	hostID := strings.TrimSpace(tunerHostID)
	if hostID == "" {
		return 0
	}
	now := h.nowUTC()
	h.tunerLeaseMu.Lock()
	defer h.tunerLeaseMu.Unlock()
	h.pruneExpiredTunerLeasesLocked(hostID, now)
	return len(h.tunerLeases[hostID])
}

// acquireChannelTunerLease acquires a tuner lease for ch, or fails over to another enabled
// channel on a different tuner host that serves the same TvgId or Name when the primary tuner
// host's TunerCount slots are all in use.
func (h *Handler) acquireChannelTunerLease(ch *ChannelInfo, leaseKeyForChannel func(c *ChannelInfo) string, ttl time.Duration, shared bool) (*ChannelInfo, func(), bool) {
	if ch == nil {
		return nil, func() {}, true
	}
	if rel, ok := h.tryAcquireTunerLease(ch.TunerHostId, leaseKeyForChannel(ch), ttl, shared); ok {
		return ch, rel, true
	}

	// Primary tuner host is full; search for an alternate channel on another tuner host.
	altCandidates := h.findAlternateTunerChannels(ch)
	for i := range altCandidates {
		alt := altCandidates[i]
		if rel, ok := h.tryAcquireTunerLease(alt.TunerHostId, leaseKeyForChannel(&alt), ttl, shared); ok {
			return &alt, rel, true
		}
	}
	return nil, nil, false
}

// findAlternateTunerChannels returns enabled channels on different tuner hosts that match ch
// by non-empty TvgId (preferred) or case-insensitive Name.
func (h *Handler) findAlternateTunerChannels(ch *ChannelInfo) []ChannelInfo {
	if ch == nil {
		return nil
	}
	wantTvgID := strings.ToLower(strings.TrimSpace(ch.TvgId))
	wantName := strings.ToLower(strings.TrimSpace(ch.Name))

	h.mu.RLock()
	defer h.mu.RUnlock()

	var byTvgID, byName []ChannelInfo
	for _, cand := range h.state.Channels {
		if cand.Id == ch.Id || cand.Disabled || strings.TrimSpace(cand.StreamUrl) == "" {
			continue
		}
		if strings.TrimSpace(cand.TunerHostId) == strings.TrimSpace(ch.TunerHostId) {
			continue
		}
		if wantTvgID != "" && strings.ToLower(strings.TrimSpace(cand.TvgId)) == wantTvgID {
			byTvgID = append(byTvgID, cand)
			continue
		}
		if wantName != "" && strings.ToLower(strings.TrimSpace(cand.Name)) == wantName {
			byName = append(byName, cand)
		}
	}
	return append(byTvgID, byName...)
}

func (h *Handler) acquireRecordingTunerLease(timerID string, ch *ChannelInfo) (*ChannelInfo, bool) {
	leaseKey := "dvr:" + timerID
	resolved, _, ok := h.acquireChannelTunerLease(ch, func(_ *ChannelInfo) string {
		return leaseKey
	}, 0, false)
	if !ok {
		return nil, false
	}
	if resolved != nil && strings.TrimSpace(resolved.TunerHostId) != "" {
		h.tunerLeaseMu.Lock()
		h.ensureTunerLeaseMapsLocked()
		h.recordingTunerLeases[timerID] = resolved.TunerHostId
		h.tunerLeaseMu.Unlock()
	}
	return resolved, true
}

func (h *Handler) releaseRecordingTunerLease(timerID string) {
	if strings.TrimSpace(timerID) == "" {
		return
	}
	h.tunerLeaseMu.Lock()
	hostID := h.recordingTunerLeases[timerID]
	delete(h.recordingTunerLeases, timerID)
	h.tunerLeaseMu.Unlock()
	if hostID != "" {
		h.releaseTunerLease(hostID, "dvr:"+timerID)
	}
}

func (h *Handler) clearAllTunerLeases() {
	h.tunerLeaseMu.Lock()
	h.tunerLeases = make(map[string]map[string]*tunerLeaseEntry)
	h.recordingTunerLeases = make(map[string]string)
	h.tunerLeaseMu.Unlock()
}
