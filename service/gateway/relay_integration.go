package gateway

import (
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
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
// when unset. The relay retry loop falls back to common.RetryTimes when this
// is 0 and to ModelsForChainRetries for model chains.
func GetMaxRetries(plan *GatewayPlan) int {
	if plan == nil || plan.Retry == nil || plan.Retry.Model == nil {
		return 0
	}
	return plan.Retry.Model.MaxRetries
}

// ModelsForChainRetries returns how many retries a model chain (tier request
// or ordered dispatch list) needs: one attempt per listed model beyond the
// first. 0 for every other request. The per-model max-retries budget does not
// apply here because chain failover is the list's contract, not a retry of
// the same model.
func ModelsForChainRetries(plan *GatewayPlan) int {
	if !IsModelChainRequest(plan) || len(plan.Candidates) < 2 {
		return 0
	}
	return len(plan.Candidates) - 1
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
//
// statusCode classifies the failure: 5xx, 408 and 0 (no HTTP status, e.g.
// transport error) are probe-eligible and go through the probe gate when
// enabled, while client/quota/rate-limit errors (401/402/403/429/400) use the
// plain threshold cooldown path.
func RecordProviderFailureForChannel(c *gin.Context, channelId int, statusCode int) {
	plan := GetGatewayPlanFromContext(c)
	if plan == nil {
		return
	}
	for _, cand := range plan.Candidates {
		if cand == nil || cand.ChannelId != channelId {
			continue
		}
		probeEligible := statusCode >= 500 || statusCode == http.StatusRequestTimeout || statusCode == 0
		if probeEligible {
			if enabled, _, _ := probeDefaults(); enabled {
				if triggered, epoch := RecordProviderFailureProbeGate(cand.ProviderId); triggered {
					launchProviderProbe(cand.ProviderId, epoch, channelId, cand.ActualModel, contextSessionId(c))
				}
				return
			}
		}
		RecordProviderFailure(cand.ProviderId)
		return
	}
}

// RecordProviderSuccessForChannel maps a channel ID to its provider ID via the
// gateway plan's candidate list and records a provider-level success: the
// provider's failure state is reset and any session avoidance for the pair is
// cleared. No-op when no plan exists or the channel is not in the plan.
func RecordProviderSuccessForChannel(c *gin.Context, channelId int) {
	plan := GetGatewayPlanFromContext(c)
	if plan == nil {
		return
	}
	for _, cand := range plan.Candidates {
		if cand == nil || cand.ChannelId != channelId {
			continue
		}
		ResetProviderHealth(cand.ProviderId)
		ClearSessionAvoid(contextSessionId(c), cand.ProviderId, cand.ActualModel)
		return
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
// a capability/alias list or a model_name_mapping chain, head and tail
// alike). Every other request keeps its pre-existing retry semantics.
func IsModelChainRequest(plan *GatewayPlan) bool {
	return plan != nil && (plan.TierRequest != "" || plan.ChainRequest != "")
}

// NextChainCandidate returns the failover target for the retry loop: the
// first plan candidate in list order whose channel is usable and whose
// provider/model pair has not been tried in this request. Tier requests walk
// every candidate; ordered-dispatch requests walk the chain members only
// (tag-fallback models are left to the pre-existing retry path).
//
// A candidate is skipped when its channel is unknown (disabled or not synced)
// or when the same provider+model identity was already tried (several models
// of one provider share a channel, so the channel id alone cannot distinguish
// them), and so is every channel that already failed in this request: the
// channel that just returned an error would not serve it for another model.
//
// Provider cooldown deliberately does not filter here: the chain is the
// client-configured failover order, and the provider that just failed is put
// on cooldown by the same attempt, so filtering on it would make the whole
// chain unreachable exactly when failover is needed. The daily_token_max
// hard cap DOES filter: it is an admin constraint, not a failure signal, and
// a capped provider must not receive any new attempt (see nextChainCandidate).
func NextChainCandidate(c *gin.Context, plan *GatewayPlan, failedChannelId int) (*Candidate, bool) {
	sessionId := ""
	if c != nil {
		sessionId = contextSessionId(c)
	}
	next := nextChainCandidate(plan, recordAttempts(c, failedChannelId), sessionId)
	if next == nil {
		return nil, false
	}
	return next, true
}

// ChainRetryParam is the part of the relay retry picker (service.RetryParam)
// a chain advance must update: the model the loop's next picker call asks
// for. Declared here instead of importing service, which depends on this
// package.
type ChainRetryParam struct {
	ModelName string
}

// ChainTarget is the channel the retry loop must use for a chain candidate.
type ChainTarget struct {
	Candidate *Candidate
	Channel   *model.Channel
	// OwnChannel is false when the target is the candidate's failover channel
	// (its own channel cannot serve the attempt). Switching models on the
	// same channel stays cheap; switching channels needs a full relay rebuild.
	OwnChannel bool
}

// ChainChannelServesModel reports whether a gateway channel can serve model:
// the channel's configured models list model itself (or its ratio-matching
// form), or the channel's model mapping rewrites another model (an alias) to
// it. It is how a failover target is told apart from its provider's other
// channels, which share the provider and the group but serve other models.
func ChainChannelServesModel(ch *model.Channel, modelName string) bool {
	if ch == nil || modelName == "" {
		return false
	}
	normalized := ratio_setting.FormatMatchingModelName(modelName)
	for _, m := range ch.GetModels() {
		if m == modelName || m == normalized {
			return true
		}
	}
	mapping := ch.GetModelMapping()
	if mapping == "" || mapping == "{}" {
		return false
	}
	var modelMap map[string]string
	if err := common.UnmarshalJsonStr(mapping, &modelMap); err != nil {
		return false
	}
	for _, target := range modelMap {
		if target == modelName || target == normalized {
			return true
		}
	}
	return false
}

// ResolveChainChannel finds the channel serving model among channelIds, in
// order. channelIds is the candidate's own channel followed by the provider's
// other channels; the first enabled one that serves the model wins.
func ResolveChainChannel(modelName string, channelIds []int) (*model.Channel, bool) {
	for _, id := range channelIds {
		if id <= 0 {
			continue
		}
		ch, err := model.CacheGetChannel(id)
		if err != nil || ch == nil || ch.Status != common.ChannelStatusEnabled {
			continue
		}
		if ChainChannelServesModel(ch, modelName) {
			return ch, true
		}
	}
	return nil, false
}

// NextChainTarget returns the failover target of a chain request: the first
// untried chain candidate (see NextChainCandidate) whose channel can be
// resolved, ready to be bound to the next attempt. A candidate's own channel
// is preferred; its failover channel is used when the own channel is gone.
func NextChainTarget(c *gin.Context, plan *GatewayPlan, failedChannelId int, param *ChainRetryParam) (*ChainTarget, bool) {
	cand, ok := NextChainCandidate(c, plan, failedChannelId)
	if !ok {
		return nil, false
	}
	target := &ChainTarget{Candidate: cand, OwnChannel: true}
	for _, id := range []int{cand.ChannelId, cand.FailoverChannelId} {
		if id <= 0 {
			continue
		}
		ch, err := model.CacheGetChannel(id)
		if err == nil && ch != nil && ch.Status == common.ChannelStatusEnabled {
			target.OwnChannel = id == cand.ChannelId
			if !target.OwnChannel {
				cand.FailoverChannelId = id
			}
			target.Channel = ch
			break
		}
	}
	if target.Channel == nil {
		return nil, false
	}
	return target, true
}

// AdvanceModelChain moves a chain request whose current model has no usable
// channel (every channel tried or in cooldown) to the next untried listed
// model. It rewrites the request body model, resolves the target channel,
// binds that channel model to param.ModelName and reports it as used. The
// caller still owns binding the channel to its own relay context, the retry
// log and the request/price rebuild. It reports false when the chain is
// exhausted or the next member has no usable channel, in which case the
// caller keeps its own error handling.
func AdvanceModelChain(c *gin.Context, plan *GatewayPlan, param *ChainRetryParam, channelId int) (*ChainTarget, bool) {
	target, ok := NextChainTarget(c, plan, channelId, param)
	if !ok {
		return nil, false
	}
	cand := target.Candidate
	RewriteRequestBodyModel(c, cand.ActualModel)
	plan.ReloadModel = cand.ActualModel
	if param != nil {
		param.ModelName = cand.ActualModel
	}
	recordAttempt(c, cand)
	return target, true
}

// chainAttempts is the request-scoped state chain failover reasons about:
// every provider+model identity already attempted plus every channel already
// used (in both cases including the channel that just failed, which the retry
// loop adds via "use_channel" before the relay attempt).
type chainAttempts struct {
	models   map[string]bool
	channels map[int]bool
}

func recordAttempts(c *gin.Context, failedChannelId int) chainAttempts {
	return chainAttempts{models: triedModelIdentities(c), channels: triedTierChannelIds(c, failedChannelId)}
}

// recordAttempt marks a candidate as attempted: its provider+model identity.
func recordAttempt(c *gin.Context, cand *Candidate) {
	if c == nil || cand == nil {
		return
	}
	c.Set(useModelContextKey, append(c.GetStringSlice(useModelContextKey), cand.ChainKey()))
}

// nextChainCandidate picks the failover target of a chain request, or nil when
// the chain is exhausted. See NextChainCandidate for the skipping rules.
//
// Session avoidance is a soft preference: the first pass skips candidates the
// session avoids; when every eligible candidate is avoided the second pass
// ignores avoidance (all other skip rules unchanged) so the chain never loses
// its last option.
func nextChainCandidate(plan *GatewayPlan, attempts chainAttempts, sessionId string) *Candidate {
	if !IsModelChainRequest(plan) {
		return nil
	}
	tierRequest := plan.TierRequest != ""
	usable := func(cand *Candidate, ignoreAvoid bool) bool {
		if cand == nil || (cand.ChannelId <= 0 && cand.FailoverChannelId <= 0) {
			return false
		}
		if !tierRequest && !cand.OrderedChain {
			return false
		}
		// An already-tried model is always skipped: several models of one
		// provider share a channel, so the channel id alone cannot tell them
		// apart. Tier requests additionally skip every channel that already
		// failed in this request; model chains do not, because failover there
		// is to the next model, which the same channel serves under its own
		// upstream identity.
		if attempts.models[cand.ChainKey()] || (tierRequest && attempts.channels[cand.ChannelId]) {
			return false
		}
		// daily_token_max is a hard admin cap, unlike cooldown: a provider
		// that exhausted today's cap must not receive any new attempt, even
		// through chain failover (usage may cross the cap mid-request).
		if providerDailyMaxExceeded(cand.ProviderId) {
			return false
		}
		if !ignoreAvoid && IsSessionAvoided(sessionId, cand.ProviderId, cand.ActualModel) {
			return false
		}
		return true
	}
	for _, cand := range plan.Candidates {
		if usable(cand, false) {
			return cand
		}
	}
	for _, cand := range plan.Candidates {
		if usable(cand, true) {
			return cand
		}
	}
	return nil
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
// request's tried set. Called once an attempt for that model has started.
func RecordUsedModel(c *gin.Context, cand *Candidate) {
	recordAttempt(c, cand)
}

// NextPlanRetryChannel returns the plan-ordered retry target for a
// non-chain gateway request whose attempt on failedChannelId just failed.
// It walks plan.Candidates in the plan's priority order and returns the
// first usable candidate: not the failed channel, not already tried in
// this request ("use_channel"), not channel-cooled (excludeChannelIds),
// not capped by daily_token_max, on an enabled channel, and not avoided by
// the request's session. A provider in cooldown or avoided by the session
// is demoted, not excluded — when every remaining candidate sits on a
// cooling or avoided provider the first otherwise-usable one is returned
// anyway (mirrors BuildGatewayPlan: cooldown never removes the last
// option). Session avoidance is re-read live because a probe may have bound
// the session mid-retry. Returns false for chain requests (they keep
// NextChainCandidate semantics) or when the plan has no usable candidate
// left, in which case the caller falls back to the native channel reselection.
func NextPlanRetryChannel(c *gin.Context, plan *GatewayPlan, failedChannelId int, excludeChannelIds map[int]bool) (*Candidate, bool) {
	if plan == nil || IsModelChainRequest(plan) {
		return nil, false
	}
	tried := triedTierChannelIds(c, failedChannelId)
	sessionId := ""
	if c != nil {
		sessionId = contextSessionId(c)
	}
	var fallback *Candidate
	for _, cand := range plan.Candidates {
		if cand == nil || cand.ChannelId <= 0 {
			continue
		}
		if tried[cand.ChannelId] || excludeChannelIds[cand.ChannelId] {
			continue
		}
		if providerDailyMaxExceeded(cand.ProviderId) {
			continue
		}
		if ch, err := model.CacheGetChannel(cand.ChannelId); err != nil || ch == nil || ch.Status != common.ChannelStatusEnabled {
			continue
		}
		if IsProviderInCooldown(cand.ProviderId) || IsSessionAvoided(sessionId, cand.ProviderId, cand.ActualModel) {
			if fallback == nil {
				fallback = cand
			}
			continue
		}
		return cand, true
	}
	if fallback == nil {
		return nil, false
	}
	return fallback, true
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
