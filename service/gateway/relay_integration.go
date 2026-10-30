package gateway

import (
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
)

// GetGatewayPlanFromContext extracts the gateway plan stored by
// GatewayStrategyMiddleware. Returns nil for non-gateway-routed requests.
func GetGatewayPlanFromContext(c *gin.Context) *GatewayPlan {
	if c == nil {
		return nil
	}
	v, ok := common.GetContextKey(c, constant.ContextKeyGatewayPlan)
	if !ok {
		return nil
	}
	plan, ok := v.(*GatewayPlan)
	if !ok {
		return nil
	}
	return plan
}

// ShouldRetryWithGatewayConfig checks whether a status code should be retried
// according to the gateway's retryableStatusCodes / nonRetryableStatusCodes
// lists. Returns (retryable, decided):
//
//	decided=true  — the code was found in one of the lists; retryable holds the answer.
//	decided=false — the code is in neither list; caller should fall through to core logic.
func ShouldRetryWithGatewayConfig(plan *GatewayPlan, code int) (retryable bool, decided bool) {
	if plan == nil || plan.Retry == nil || plan.Retry.Model == nil {
		return false, false
	}
	// nonRetryable takes precedence (more specific).
	for _, c := range plan.Retry.Model.NonRetryableStatusCodes {
		if c == code {
			return false, true
		}
	}
	for _, c := range plan.Retry.Model.RetryableStatusCodes {
		if c == code {
			return true, true
		}
	}
	return false, false
}

// GetMaxRetries returns the per-model max-retries from the gateway plan, or 0
// when unset (caller should fall back to common.RetryTimes).
func GetMaxRetries(plan *GatewayPlan) int {
	if plan == nil || plan.Retry == nil || plan.Retry.Model == nil {
		return 0
	}
	return plan.Retry.Model.MaxRetries
}

// GetBackoffInterval returns the backoff duration for the given attempt index
// (0-based). Returns 0 when no backoff is configured.
func GetBackoffInterval(plan *GatewayPlan, attempt int) time.Duration {
	if plan == nil || plan.Retry == nil || plan.Retry.Model == nil {
		return 0
	}
	intervals := plan.Retry.Model.BackoffIntervals
	if len(intervals) == 0 {
		return 0
	}
	idx := attempt
	if idx >= len(intervals) {
		idx = len(intervals) - 1
	}
	if idx < 0 {
		return 0
	}
	return time.Duration(intervals[idx]) * time.Second
}

// ShouldRetryByKey reports whether key-level retry is enabled in the gateway
// plan. Returns true when no plan is set (backward-compatible with existing
// relay behaviour).
func ShouldRetryByKey(plan *GatewayPlan) bool {
	if plan == nil || plan.Retry == nil || plan.Retry.Model == nil {
		return true
	}
	return plan.Retry.Model.RetryByKey
}

// GetProviderSwitchDelay returns the configured delay to apply before
// switching to a different provider/channel. Returns 0 when unset.
func GetProviderSwitchDelay(plan *GatewayPlan) time.Duration {
	if plan == nil || plan.Retry == nil || plan.Retry.Provider == nil {
		return 0
	}
	if plan.Retry.Provider.SwitchDelay > 0 {
		return time.Duration(plan.Retry.Provider.SwitchDelay) * time.Second
	}
	return 0
}

// RecordProviderFailureForChannel maps a channel ID to its provider ID via
// the gateway plan's candidate list and records a provider-level failure.
// No-op when no plan exists or the channel is not in the plan.
func RecordProviderFailureForChannel(c *gin.Context, channelId int) {
	plan := GetGatewayPlanFromContext(c)
	if plan == nil {
		return
	}
	for _, cand := range plan.Candidates {
		if cand != nil && cand.ChannelId == channelId {
			RecordProviderFailure(cand.ProviderId)
			return
		}
	}
}

// ForceProviderCooldownForChannel maps a channel ID to its provider ID via
// the gateway plan's candidate list and places the provider into cooldown
// immediately (bypassing the failure threshold). No-op when no plan exists
// or the channel is not in the plan.
func ForceProviderCooldownForChannel(c *gin.Context, channelId int) {
	plan := GetGatewayPlanFromContext(c)
	if plan == nil {
		return
	}
	for _, cand := range plan.Candidates {
		if cand != nil && cand.ChannelId == channelId {
			ForceProviderCooldown(cand.ProviderId)
			return
		}
	}
}

// IsTierRequest reports whether the request targeted a configured tier
// virtual model (auto_low/auto_mid/auto_high/auto_max) — i.e. the plan was
// built with TierRequest set.
func IsTierRequest(plan *GatewayPlan) bool {
	return plan != nil && plan.TierRequest != ""
}

// IsModelChainRequest reports whether the plan is eligible for cross-model
// failover: a tier request (all tier candidates) or an ordered-dispatch
// request (only the candidates marked OrderedChain, i.e. models listed by
// a capability/alias list or a model_name_mapping chain). Every other
// request keeps its pre-existing retry semantics.
func IsModelChainRequest(plan *GatewayPlan) bool {
	return plan != nil && (plan.TierRequest != "" || plan.ChainRequest != "")
}

// NextChainCandidate returns the failover target for the retry loop: the
// first plan candidate in list order whose channel is usable and whose
// provider/model pair has not been tried in this request. Tier requests walk
// every candidate; ordered-dispatch requests walk the chain members only
// (tag-fallback models are left to the pre-existing retry path).
//
// A candidate is skipped when its channel is unknown (disabled or not synced),
// when the provider is cooling down, or when the same provider+model identity
// was already tried (several models of one provider share a channel, so the
// channel id alone cannot distinguish them). In tier mode channels already
// used in this request are skipped as well; ordered chains only dedupe by
// provider+model so a provider's next model stays reachable.
func NextChainCandidate(c *gin.Context, plan *GatewayPlan, failedChannelId int) (*Candidate, bool) {
	if !IsModelChainRequest(plan) {
		return nil, false
	}
	tierRequest := plan.TierRequest != ""
	tried := triedTierChannelIds(c, failedChannelId)
	triedModels := triedModelIdentities(c)
	for _, cand := range plan.Candidates {
		if cand == nil || cand.ChannelId <= 0 {
			continue
		}
		if !tierRequest && !cand.OrderedChain {
			continue
		}
		// An already-tried model is always skipped. A tried channel is only
		// a reason to skip in tier mode: several models of one provider share
		// a channel, so in an ordered list the same channel must still be
		// reachable with the next listed model.
		if triedModels[cand.ChainKey()] {
			continue
		}
		if tierRequest && tried[cand.ChannelId] {
			continue
		}
		if IsProviderInCooldown(cand.ProviderId) {
			continue
		}
		return cand, true
	}
	return nil, false
}

// triedModelIdentities builds the set of provider+model identities already
// attempted in this request; the retry loop records each attempt.
func triedModelIdentities(c *gin.Context) map[string]bool {
	tried := make(map[string]bool, 4)
	if c == nil {
		return tried
	}
	for _, s := range c.GetStringSlice(useModelContextKey) {
		tried[s] = true
	}
	return tried
}

// useModelContextKey is the context list of provider+model identities
// attempted by the retry loop, the model-level counterpart of "use_channel".
const useModelContextKey = "_gateway_use_model"

// RecordUsedModel appends the candidate's provider+model identity to the
// request's tried set. Called by the retry loop after each attempt starts.
func RecordUsedModel(c *gin.Context, cand *Candidate) {
	if c == nil || cand == nil {
		return
	}
	c.Set(useModelContextKey, append(c.GetStringSlice(useModelContextKey), cand.ChainKey()))
}

// NextTierCandidate is the tier-only entry point kept for callers that
// explicitly want the tier semantics.
func NextTierCandidate(c *gin.Context, plan *GatewayPlan, failedChannelId int) (*Candidate, bool) {
	if !IsTierRequest(plan) {
		return nil, false
	}
	return NextChainCandidate(c, plan, failedChannelId)
}

// triedTierChannelIds builds the set of channels this request must not be
// routed to again: the channel that just failed plus every channel already
// attempted in the retry loop (the context's use_channel list). This keeps a
// model failover chain from ping-ponging back to a channel that already
// failed for this request (A fails -> B -> B fails -> A again).
func triedTierChannelIds(c *gin.Context, failedChannelId int) map[int]bool {
	tried := make(map[int]bool, 4)
	if failedChannelId > 0 {
		tried[failedChannelId] = true
	}
	if c != nil {
		for _, s := range c.GetStringSlice("use_channel") {
			id, err := strconv.Atoi(s)
			if err != nil {
				continue
			}
			tried[id] = true
		}
	}
	return tried
}
