package gateway

import (
	"sync"
	"time"
)

const (
	defaultFailureThreshold = 3
	defaultFailureWindowSec = 1200
	defaultCooldownSec      = 300
	defaultProbeTimeoutSec  = 10
	defaultSessionAvoidTTL  = 300
)

var providerHealthMap sync.Map

var healthMu sync.Mutex

func healthDefaults() (int, int, int) {
	threshold := defaultFailureThreshold
	window := defaultFailureWindowSec
	cooldown := defaultCooldownSec

	cfg := GetConfig()
	if cfg == nil {
		return threshold, window, cooldown
	}
	for _, group := range cfg.LLMGateway {
		if group == nil || group.LLMCommon == nil || group.LLMCommon.ProviderRetry == nil {
			continue
		}
		ps := group.LLMCommon.ProviderRetry.Provider
		if ps == nil {
			continue
		}
		if ps.FailureThreshold > 0 {
			threshold = ps.FailureThreshold
		}
		if ps.FailureWindow > 0 {
			window = ps.FailureWindow
		}
		if ps.CooldownPeriod > 0 {
			cooldown = ps.CooldownPeriod
		}
		break
	}
	return threshold, window, cooldown
}

// probeDefaults reads the probe gate settings from the first provider config:
// enabled (default true), probe timeout seconds (default 10) and session
// avoid TTL seconds (default 300).
func probeDefaults() (bool, int, int) {
	enabled := true
	timeoutSec := defaultProbeTimeoutSec
	avoidTTLSec := defaultSessionAvoidTTL

	cfg := GetConfig()
	if cfg == nil {
		return enabled, timeoutSec, avoidTTLSec
	}
	for _, group := range cfg.LLMGateway {
		if group == nil || group.LLMCommon == nil || group.LLMCommon.ProviderRetry == nil {
			continue
		}
		ps := group.LLMCommon.ProviderRetry.Provider
		if ps == nil {
			continue
		}
		if ps.ProbeOnCooldown != nil {
			enabled = *ps.ProbeOnCooldown
		}
		if ps.ProbeTimeoutSec > 0 {
			timeoutSec = ps.ProbeTimeoutSec
		}
		if ps.SessionAvoidTTLSeconds > 0 {
			avoidTTLSec = ps.SessionAvoidTTLSeconds
		}
		break
	}
	return enabled, timeoutSec, avoidTTLSec
}

// loadHealthLocked returns the stored health entry or a fresh one. Caller
// must hold healthMu for writes; reads that mutate must also hold healthMu.
func loadHealthLocked(providerId string) *ProviderHealth {
	var h *ProviderHealth
	if v, ok := providerHealthMap.Load(providerId); ok {
		h, _ = v.(*ProviderHealth)
	}
	if h == nil {
		h = &ProviderHealth{}
	}
	return h
}

// countFailureLocked applies the shared failure-window reset and increments
// the failure count. When the provider is already in a real cooldown the
// count is only a renewal counter: reaching the threshold extends the
// cooldown and resets the count, so sporadic single failures during a
// cooldown do not extend it indefinitely. When the threshold triggers a real
// cooldown while a probe is pending, the pending state is cleared and the
// epoch bumped (same shape as ForceProviderCooldown) so an in-flight probe
// result cannot resurrect the provider and clear the fresh cooldown.
func countFailureLocked(h *ProviderHealth, now time.Time, threshold, windowSec, cooldownSec int) {
	if h.FailureWindowStart.IsZero() ||
		now.Sub(h.FailureWindowStart) > time.Duration(windowSec)*time.Second {
		h.FailureWindowStart = now
		h.FailureCount = 0
	}
	h.FailureCount++
	if h.FailureCount < threshold {
		return
	}
	h.FailureCount = 0
	h.CooldownUntil = now.Add(time.Duration(cooldownSec) * time.Second)
	if h.ProbePending {
		h.ProbePending = false
		h.ProbePendingUntil = time.Time{}
		h.Epoch++
	}
}

// RecordProviderFailure increments failure count for a provider; when the
// count reaches the configured threshold within the failure window the
// provider is placed in cooldown and the count is cleared immediately. A
// provider already in a real cooldown keeps counting and only extends the
// cooldown when the threshold is reached again.
func RecordProviderFailure(providerId string) {
	if providerId == "" {
		return
	}
	threshold, windowSec, cooldownSec := healthDefaults()
	now := nowFunc()

	healthMu.Lock()
	defer healthMu.Unlock()

	h := loadHealthLocked(providerId)
	countFailureLocked(h, now, threshold, windowSec, cooldownSec)
	providerHealthMap.Store(providerId, h)
}

// RecordProviderFailureProbeGate records a failure under the probe gate. It
// shares the window/count logic of RecordProviderFailure:
//   - already in a real cooldown → renewal handling, returns false;
//   - a probe is already pending and unexpired → deduped, returns false;
//   - a pending probe has expired → converts to a real cooldown (epoch bumped),
//     then renewal handling like an active cooldown, returns false;
//   - count reaches the threshold → the provider is parked in the pending
//     probe state for probeTimeoutSec+5 seconds with the count cleared,
//     returning true and the current epoch for the caller's probe.
func RecordProviderFailureProbeGate(providerId string) (triggered bool, epoch uint64) {
	if providerId == "" {
		return false, 0
	}
	threshold, windowSec, cooldownSec := healthDefaults()
	_, probeTimeoutSec, _ := probeDefaults()
	now := nowFunc()

	healthMu.Lock()
	defer healthMu.Unlock()

	h := loadHealthLocked(providerId)
	if h.CooldownUntil.After(now) {
		countFailureLocked(h, now, threshold, windowSec, cooldownSec)
		providerHealthMap.Store(providerId, h)
		return false, 0
	}
	if h.ProbePending && !now.After(h.ProbePendingUntil) {
		providerHealthMap.Store(providerId, h)
		return false, 0
	}
	if h.ProbePending && now.After(h.ProbePendingUntil) {
		// Expired pending probe: same lazy conversion as IsProviderInCooldown
		// so a late result from the old probe is rejected by the bumped epoch.
		h.CooldownUntil = now.Add(time.Duration(cooldownSec) * time.Second)
		h.FailureCount = 0
		h.ProbePending = false
		h.ProbePendingUntil = time.Time{}
		h.Epoch++
		countFailureLocked(h, now, threshold, windowSec, cooldownSec)
		providerHealthMap.Store(providerId, h)
		return false, 0
	}
	if h.FailureWindowStart.IsZero() ||
		now.Sub(h.FailureWindowStart) > time.Duration(windowSec)*time.Second {
		h.FailureWindowStart = now
		h.FailureCount = 0
	}
	h.FailureCount++
	if h.FailureCount >= threshold {
		h.FailureCount = 0
		h.ProbePending = true
		h.ProbePendingUntil = now.Add(time.Duration(probeTimeoutSec+5) * time.Second)
		providerHealthMap.Store(providerId, h)
		return true, h.Epoch
	}
	providerHealthMap.Store(providerId, h)
	return false, 0
}

// ForceProviderCooldown places a provider into cooldown immediately,
// bypassing the failure threshold. Used for unrecoverable upstream errors
// (e.g. quota exhaustion) where retrying the same provider is pointless.
// Force wins over a pending probe: it clears ProbePending and bumps Epoch so
// an in-flight probe result is discarded.
func ForceProviderCooldown(providerId string) {
	if providerId == "" {
		return
	}
	_, _, cooldownSec := healthDefaults()

	healthMu.Lock()
	defer healthMu.Unlock()

	h := loadHealthLocked(providerId)
	h.CooldownUntil = nowFunc().Add(time.Duration(cooldownSec) * time.Second)
	if h.ProbePending {
		h.ProbePending = false
		h.ProbePendingUntil = time.Time{}
		h.Epoch++
	}
	providerHealthMap.Store(providerId, h)
}

// IsProviderInCooldown reports whether the provider is currently cooling down
// (real cooldown or pending probe). An expired pending probe converts lazily
// into a real cooldown with the epoch bumped.
func IsProviderInCooldown(providerId string) bool {
	if providerId == "" {
		return false
	}
	v, ok := providerHealthMap.Load(providerId)
	if !ok {
		return false
	}
	h, _ := v.(*ProviderHealth)
	if h == nil {
		return false
	}
	now := nowFunc()
	if h.CooldownUntil.After(now) {
		return true
	}
	if !h.ProbePending {
		return false
	}
	if !now.After(h.ProbePendingUntil) {
		return true
	}
	_, _, cooldownSec := healthDefaults()
	healthMu.Lock()
	defer healthMu.Unlock()
	cur := loadHealthLocked(providerId)
	if cur.ProbePending && now.After(cur.ProbePendingUntil) {
		cur.CooldownUntil = now.Add(time.Duration(cooldownSec) * time.Second)
		cur.ProbePending = false
		cur.ProbePendingUntil = time.Time{}
		cur.FailureCount = 0
		cur.Epoch++
		providerHealthMap.Store(providerId, cur)
		return true
	}
	// State changed while waiting for the lock: report the current state.
	return cur.CooldownUntil.After(now) || cur.ProbePending
}

// GetProviderHealth returns a snapshot of the current health entry, or nil
// when nothing is recorded for the provider.
func GetProviderHealth(providerId string) *ProviderHealth {
	if providerId == "" {
		return nil
	}
	v, ok := providerHealthMap.Load(providerId)
	if !ok {
		return nil
	}
	h, _ := v.(*ProviderHealth)
	if h == nil {
		return nil
	}
	cp := *h
	return &cp
}

// ResetProviderHealth clears failure count, cooldown and pending probe for a
// provider. The entry is kept (not deleted) and Epoch bumped so any in-flight
// probe result from before the reset is discarded instead of re-cooling the
// provider later.
func ResetProviderHealth(providerId string) {
	if providerId == "" {
		return
	}
	healthMu.Lock()
	defer healthMu.Unlock()
	h := loadHealthLocked(providerId)
	h.FailureCount = 0
	h.CooldownUntil = time.Time{}
	h.FailureWindowStart = time.Time{}
	h.ProbePending = false
	h.ProbePendingUntil = time.Time{}
	h.Epoch++
	providerHealthMap.Store(providerId, h)
}

// ResolveProbeSuccess settles a pending probe as successful: the pending flag
// and all failure state are cleared and Epoch bumped. Returns false (result
// discarded) when the entry is missing, the epoch does not match, or no probe
// is pending.
func ResolveProbeSuccess(providerId string, epoch uint64) bool {
	if providerId == "" {
		return false
	}
	healthMu.Lock()
	defer healthMu.Unlock()
	v, ok := providerHealthMap.Load(providerId)
	if !ok {
		return false
	}
	h, _ := v.(*ProviderHealth)
	if h == nil || h.Epoch != epoch || !h.ProbePending {
		return false
	}
	h.FailureCount = 0
	h.CooldownUntil = time.Time{}
	h.FailureWindowStart = time.Time{}
	h.ProbePending = false
	h.ProbePendingUntil = time.Time{}
	h.Epoch++
	providerHealthMap.Store(providerId, h)
	return true
}

// ResolveProbeFailure settles a pending probe as failed: the provider enters
// a real cooldown and Epoch is bumped. Returns false (result discarded) when
// the entry is missing, the epoch does not match, or no probe is pending.
func ResolveProbeFailure(providerId string, epoch uint64) bool {
	if providerId == "" {
		return false
	}
	_, _, cooldownSec := healthDefaults()
	now := nowFunc()
	healthMu.Lock()
	defer healthMu.Unlock()
	v, ok := providerHealthMap.Load(providerId)
	if !ok {
		return false
	}
	h, _ := v.(*ProviderHealth)
	if h == nil || h.Epoch != epoch || !h.ProbePending {
		return false
	}
	h.ProbePending = false
	h.ProbePendingUntil = time.Time{}
	h.CooldownUntil = now.Add(time.Duration(cooldownSec) * time.Second)
	h.FailureCount = 0
	h.Epoch++
	providerHealthMap.Store(providerId, h)
	return true
}

// GetCooldownProviders returns providerIds currently in cooldown.
func GetCooldownProviders() []string {
	now := nowFunc()
	var out []string
	providerHealthMap.Range(func(k, v any) bool {
		pid, _ := k.(string)
		h, _ := v.(*ProviderHealth)
		if h != nil && h.CooldownUntil.After(now) {
			out = append(out, pid)
		}
		return true
	})
	return out
}

var nowFunc = time.Now
