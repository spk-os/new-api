package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// GatewayStrategyMiddleware identifies client/task, builds candidates, applies affinity,
// and locks the chosen channel id into the gin context for the existing distributor.
func GatewayStrategyMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !common.GatewayRoutingEnabled {
			c.Next()
			return
		}
		if requestedModelFrom(c) == "" {
			c.Next()
			return
		}
		cfg := GetConfig()
		if cfg == nil {
			c.Next()
			return
		}
		groupName := pickGroupName(c)
		group := cfg.LLMGateway[groupName]
		if group == nil {
			c.Next()
			return
		}
		if group.Enabled != nil && !*group.Enabled {
			c.Next()
			return
		}
		// The middleware is registered globally and again on the relay route
		// groups, so it runs twice per relay request. The second pass sees
		// the plan left by the first and the concrete model the first pass
		// rewrote the body to; rebuilding the plan there would replace the
		// sized chain with a chain-less one. Keep the existing plan when it
		// was sized for that model.
		//
		// A model_name_mapping request keeps its original model name on the
		// second pass and its ordered chain is rebuilt first: the planned
		// frontier is the chain head (the model the mapping middleware rewrote
		// the body to), not whichever model the client sent.
		reusePlan := func(existing *GatewayPlan, modelName string) {
			// The client did not name a tier: the concrete model here is the
			// one the plan relayed to. Record it so the retry loop can tell
			// which model the plan currently serves.
			if existing.ReloadModel == "" && modelName != "" {
				existing.ReloadModel = modelName
				existing.ReloadOptions = parseGatewayOptions(c)
			}
			c.Next()
		}
		if existing := GetGatewayPlanFromContext(c); existing != nil && mappingChainActive(c) {
			if planned := planFrontierModel(existing); planned != "" && mappingChainModels(c)[0] == planned {
				reusePlan(existing, planned)
				return
			}
		}
		concreteRequested := ""
		if m := requestedModelFrom(c); m != "" && !isVirtualModelName(m) {
			common.SetContextKey(c, constant.ContextKeyOriginalModel, m)
			concreteRequested = m
		}
		if existing := GetGatewayPlanFromContext(c); concreteRequested != "" && existing != nil && planCoversModel(existing, concreteRequested) {
			reusePlan(existing, concreteRequested)
			return
		}

		clientId := identifyClient(c, group.Affinity)
		taskId := identifyTask(c, group.Affinity)
		opts := parseGatewayOptions(c)
		prof := ResolveEffectiveProfile(groupName, clientId, "", "")

		if clientId != "" {
			common.SetContextKey(c, constant.ContextKeyGatewayClientId, clientId)
		}
		if taskId != "" {
			common.SetContextKey(c, constant.ContextKeyGatewayTaskId, taskId)
		}

		requestedModel := requestedModelFrom(c)
		if requestedModel != "" {
			common.SetContextKey(c, constant.ContextKeyGatewayRequestedModel, requestedModel)
		}

		plan, picked, ok := BuildGatewayPlan(c, cfg, clientId, taskId, groupName, prof, requestedModel, opts)
		if !ok {
			c.Next()
			return
		}

		common.SetContextKey(c, constant.ContextKeyGatewayPlan, plan)
		common.SetContextKey(c, constant.ContextKeyGatewayLockedChannelId, picked.ChannelId)
		common.SetContextKey(c, constant.ContextKeyGatewayActualModel, picked.ActualModel)

		// Rewrite request body model field so the entire downstream chain
		// (distributor, relay) uses the resolved actual model name.
		// This is critical for auto-{capability} models where the request
		// body contains a virtual model name like "auto-document".
		if requestedModel != picked.ActualModel {
			rewriteRequestBodyModel(c, picked.ActualModel)
			plan.ReloadModel = picked.ActualModel
			plan.ReloadOptions = opts
		}

		if common.GatewayAffinityEnabled && prof.Affinity != nil && prof.Affinity.Enabled && stickyEnabled(opts, c) && clientId != "" && taskId != "" && !plan.AffinityHit {
			ttl := time.Duration(0)
			if prof.Affinity.Binding != nil {
				ttl = time.Duration(prof.Affinity.Binding.TTL) * time.Second
			}
			rec := &AffinityBindingRecord{
				ClientId: clientId, TaskId: taskId,
				ProviderId: picked.ProviderId, ProviderName: picked.ProviderName,
				ChannelId: picked.ChannelId, KeyIndex: picked.KeyIndex,
				ActualModel: picked.ActualModel, ModelGroup: picked.ModelGroup,
			}
			SetAffinityBinding(rec, ttl)
		}

		if prof.Affinity != nil && prof.Affinity.Failover != nil && prof.Affinity.Failover.NotifyClient {
			h := prof.Affinity.Failover.NotifyHeader
			if h == "" {
				h = "X-Gateway-Notice"
			}
			if !plan.AffinityHit {
				c.Header(h, "no-affinity")
			}
		}
		c.Next()
	}
}

// BuildGatewayPlan sizes the candidate chain for the request and picks the
// first usable candidate. It is the single place that decides whether the
// request is a tier or ordered-dispatch (model chain) request. ok is false
// when no candidate can be served, in which case the request must fall
// through to the native channel path.
func BuildGatewayPlan(c *gin.Context, cfg *GatewayYaml, clientId, taskId, groupName string, prof *EffectiveProfile, requestedModel string, opts *GatewayOptions) (*GatewayPlan, *Candidate, bool) {
	var plan *GatewayPlan
	if common.GatewayAffinityEnabled && prof.Affinity != nil && prof.Affinity.Enabled && stickyEnabled(opts, c) && clientId != "" && taskId != "" {
		if rec := GetAffinityBinding(clientId, taskId); rec != nil && !rec.Broken {
			// A session-avoided binding is broken before the daily-tier check:
			// the session's recent probe success proved this provider+model
			// healthy while the session kept failing, so that takes precedence
			// and the request falls through to the normal rebuild.
			if IsSessionAvoided(contextSessionId(c), rec.ProviderId, rec.ActualModel) {
				BreakAffinityBinding(clientId, taskId)
			} else if cand := candidateFromBinding(cfg, rec, prof); cand != nil {
				// Daily tier drift check: a circuit-broken sticky provider
				// must always be dropped, and a healthy one is dropped when
				// it trails the best reachable tier by more than one
				// (one-tier gap keeps the session sticky).
				if shouldBreakAffinityByDailyTier(cand, prof, requestedModel, opts) {
					BreakAffinityBinding(clientId, taskId)
				} else {
					plan = &GatewayPlan{
						Profile:     prof,
						Retry:       prof.ProviderRetry,
						Candidates:  []*Candidate{cand},
						AffinityHit: true,
						Affinity:    prof.Affinity,
					}
					// Tier requests keep the full tier candidate chain
					// behind the sticky candidate so the retry layer can
					// fail over across the tier's other models when the
					// bound provider fails (cross-model failover).
					appendTierFallbackCandidates(plan, prof, requestedModel, c)
					if prof.Affinity.Binding != nil && prof.Affinity.Binding.ExtendOnAccess {
						ttl := time.Duration(prof.Affinity.Binding.TTL) * time.Second
						maxTTL := time.Duration(prof.Affinity.Binding.MaxTTL) * time.Second
						ExtendAffinityBinding(rec, ttl, maxTTL)
					}
				}
			}
		}
	}
	if plan == nil {
		cands := buildCandidates(prof, requestedModel, opts, c)
		// Daily token hard cap (daily_token_max): drop providers that
		// already exhausted today's cap. When every candidate is capped,
		// short-circuit with 403 — the request must not fall through to
		// the native channel path.
		cands, maxBroken := ApplyDailyTokenMax(cands)
		if maxBroken {
			abortWithGatewayDailyTokenMax(c, requestedModel)
			return nil, nil, false
		}
		// Daily token-tier scheduling: reorder by today's usage tier
		// (outranks the static order) and drop circuit-broken providers.
		// When every candidate is broken, short-circuit with 403 — the
		// request must not fall through to the native channel path.
		cands, allBroken := ApplyDailyTierScheduling(cands)
		if allBroken {
			abortWithGatewayDailyTierBroken(c, requestedModel)
			return nil, nil, false
		}
		// Session balancing: spread distinct sessions across equal-priority
		// providers (reorders the first equal-priority block in place).
		if sid := ExtractSessionId(c); sid != "" {
			SessionBalanceCandidates(cands, sid)
		}
		plan = &GatewayPlan{Profile: prof, Retry: prof.ProviderRetry, Candidates: cands, Affinity: prof.Affinity}
		if isTierName(requestedModel) && tierConfigured(prof, requestedModel) {
			plan.TierRequest = requestedModel
		}
		// An ordered dispatch list (capability/alias list or mapping chain)
		// makes the listed models a failover chain: when the first model
		// fails the retry layer moves to the next listed model.
		if plan.TierRequest == "" && planHasChain(cands) {
			plan.ChainRequest = orderedDispatchModel(cands)
		}
	}

	// Bind every candidate to its own channel up front: chain failover picks
	// a later candidate directly, and may even pick one that shares the
	// picked channel (another model of the same provider), so the picked
	// candidate alone cannot identify the channel that failed.
	for _, cand := range plan.Candidates {
		if id, ok := resolveChannelId(cand); ok {
			cand.ChannelId = id
		}
	}
	// Pick the first candidate on a healthy provider; when every provider is
	// cooling down keep the first channel-bound candidate anyway. Returning
	// no plan here would drop the request to the native RetryTimes path with
	// zero backoff — a rapid-fire burst on an upstream that just rate-limited
	// us (429 means "retry later"), the exact moment the plan's configured
	// maxRetries/backoffIntervals/switchDelay are needed most. A cooling
	// provider still serves — through the plan's retry budget, not around it.
	picked, fallback := pickPlanCandidate(plan.Candidates, contextSessionId(c))
	if picked == nil && fallback != nil {
		picked = fallback
		common.SysLog(fmt.Sprintf("gateway: all providers in cooldown, planning %s via provider %s with configured backoff",
			fallback.ActualModel, fallback.ProviderId))
	}
	if picked == nil {
		return nil, nil, false
	}
	// Record the provider's other channel serving the same model (if any) as
	// the candidate's failover channel, so a channel that is gone or disabled
	// mid-request can still serve this model from the same provider.
	picked.FailoverChannelId = resolveFailoverChannelId(picked, cfg)
	// Record the picked provider+model identity so the retry layer's chain
	// failover never re-offers a model that was already attempted.
	RecordUsedModel(c, picked)
	return plan, picked, true
}

// pickPlanCandidate picks the plan's serving candidate: the first candidate
// whose provider is not cooling down and whose channel is bound. The second
// return value is the fallback — the first channel-bound candidate whatever
// its provider's cooldown state — used by BuildGatewayPlan when every
// provider is cooling down so the request keeps the plan (and its configured
// retry/backoff) instead of dropping to the zero-backoff native path.
func pickPlanCandidate(cands []*Candidate, sessionId ...string) (picked, fallback *Candidate) {
	sid := ""
	if len(sessionId) > 0 {
		sid = sessionId[0]
	}
	for _, cand := range cands {
		if cand == nil || cand.ChannelId <= 0 {
			continue
		}
		if fallback == nil {
			fallback = cand
		}
		if IsProviderInCooldown(cand.ProviderId) {
			continue
		}
		// Session avoidance demotes the candidate (soft): it is skipped while
		// another candidate is available, but fallback still keeps the first
		// channel-bound candidate so a fully avoided plan keeps serving.
		if IsSessionAvoided(sid, cand.ProviderId, cand.ActualModel) {
			continue
		}
		return cand, fallback
	}
	return nil, fallback
}

// isVirtualModelName reports whether model is a gateway virtual model ("auto"
// or any auto-<capability>), i.e. a name the strategy middleware
// rewrites to a concrete upstream model.
func isVirtualModelName(modelName string) bool {
	return modelName == "auto" || strings.HasPrefix(modelName, "auto-")
}

// planCoversModel reports whether plan was sized for modelName — its tier,
// its chain head, or a listed candidate — i.e. whether it is the plan the
// strategy pass built before rewriting the body to modelName.
func planCoversModel(plan *GatewayPlan, modelName string) bool {
	if plan == nil {
		return false
	}
	if plan.ReloadModel == modelName || plan.TierRequest == modelName || plan.ChainRequest == modelName {
		return true
	}
	for _, cand := range plan.Candidates {
		if cand != nil && cand.ActualModel == modelName {
			return true
		}
	}
	return false
}

// planFrontierModel returns the model the plan has already committed to: the
// tier it was sized for, or the ordered chain's current model (the plan head
// that has not been failed over past yet). Used to recognise the second
// strategy pass, whose body still names the client's model. Empty for plain
// plans.
func planFrontierModel(plan *GatewayPlan) string {
	if plan == nil {
		return ""
	}
	if plan.TierRequest != "" {
		return plan.TierRequest
	}
	return plan.ChainRequest
}

// ReuseGatewayPlanAfterModelRelaid keeps the request's gateway plan across a
// retry-loop re-entry that changed the body model. The retry loop re-runs the
// whole route chain, which drops the gateway context keys but keeps the
// "use_channel"/"_gateway_use_model" attempt records that carried the request
// to the relaid model; the strategy pass rebuilds the same chain from them.
// This re-applies the original chain, binding it to the relaid model and
// recording that model as attempted so the chain continues after it instead
// of being offered it again. No-op for non-chain plans.
func ReuseGatewayPlanAfterModelRelaid(c *gin.Context, plan *GatewayPlan) bool {
	if !IsModelChainRequest(plan) || plan.ReloadModel == "" {
		return false
	}
	modelName := requestedModelFrom(c)
	if modelName == "" || modelName == plan.ReloadModel {
		return false
	}
	plan.ReloadModel = modelName
	common.SetContextKey(c, constant.ContextKeyGatewayPlan, plan)
	for _, cand := range plan.Candidates {
		if cand != nil && cand.ActualModel == modelName {
			if cand.ChannelId > 0 {
				common.SetContextKey(c, constant.ContextKeyGatewayLockedChannelId, cand.ChannelId)
			}
			RecordUsedModel(c, cand)
			break
		}
	}
	return true
}

// modelNameListed reports whether modelName appears in the group's routing
// (modelCapabilities entries) or in the configured model_name_mapping chains.
func modelNameListed(cfg *GatewayYaml, group *StrategyGroup, modelName string) bool {
	if group != nil && group.Routing != nil {
		for _, models := range group.Routing.ModelCapabilities {
			for _, m := range models {
				if m == modelName {
					return true
				}
			}
		}
	}
	if cfg == nil {
		return false
	}
	for _, entry := range cfg.ModelNameMapping {
		pattern, replacement, ok := strings.Cut(entry, ":")
		if !ok {
			continue
		}
		if strings.TrimSpace(pattern) == modelName || strings.TrimSpace(replacement) == modelName {
			return true
		}
	}
	return false
}

func pickGroupName(c *gin.Context) string {
	if g := c.GetHeader("X-Gateway-Group"); g != "" {
		return g
	}
	return "default"
}

func identifyClient(c *gin.Context, aff *AffinityConfig) string {
	if v := c.GetHeader("X-Client-ID"); v != "" {
		return v
	}
	if aff == nil {
		return ""
	}
	for _, r := range aff.ClientIdentification {
		switch r.Source {
		case "header":
			if r.Key != "" {
				if v := c.GetHeader(r.Key); v != "" {
					return v
				}
			}
		case "userAgent":
			ua := c.GetHeader("User-Agent")
			for _, p := range r.Patterns {
				if p.Pattern != "" && strings.Contains(strings.ToLower(ua), strings.ToLower(p.Pattern)) {
					return p.ClientId
				}
			}
		}
	}
	return ""
}

func identifyTask(c *gin.Context, aff *AffinityConfig) string {
	if v := c.GetHeader("X-Task-ID"); v != "" {
		return v
	}
	if v := c.GetHeader("X-Conversation-ID"); v != "" {
		return v
	}
	if aff == nil {
		return ""
	}
	for _, r := range aff.TaskIdentification {
		if r.Source == "header" && r.Key != "" {
			if v := c.GetHeader(r.Key); v != "" {
				return v
			}
		}
	}
	return ""
}

func parseGatewayOptions(c *gin.Context) *GatewayOptions {
	bs := readRequestBodyBytes(c)
	if len(bs) == 0 {
		return nil
	}
	var raw struct {
		GatewayOptions *GatewayOptions `json:"gateway_options"`
	}
	if err := json.Unmarshal(bs, &raw); err != nil {
		return nil
	}
	return raw.GatewayOptions
}

func requestedModelFrom(c *gin.Context) string {
	if m, ok := common.GetContextKey(c, constant.ContextKeyOriginalModel); ok {
		if s, ok2 := m.(string); ok2 && s != "" {
			return s
		}
	}
	bs := readRequestBodyBytes(c)
	if len(bs) == 0 {
		return ""
	}
	if !gjson.ValidBytes(bs) {
		return ""
	}
	return gjson.GetBytes(bs, "model").String()
}

func rewriteRequestBodyModel(c *gin.Context, actualModel string) {
	bs := readRequestBodyBytes(c)
	if len(bs) == 0 {
		return
	}
	if !gjson.ValidBytes(bs) {
		return
	}
	modelVal := gjson.GetBytes(bs, "model")
	if !modelVal.Exists() {
		return
	}
	start := modelVal.Index
	end := start + len(modelVal.Raw)
	quoted := `"` + actualModel + `"`
	newBs := make([]byte, 0, len(bs)+len(quoted)-(end-start))
	newBs = append(newBs, bs[:start]...)
	newBs = append(newBs, quoted...)
	newBs = append(newBs, bs[end:]...)
	newStorage, err := common.CreateBodyStorage(newBs)
	if err != nil {
		return
	}
	// The effort context follows the model whichever rewrite this is (mapping
	// hit, plan pick, chain or tier failover), so a failover never keeps the
	// previous model's effort. It is set only once the body really names the
	// new model: an early return above left the body on the previous model, and
	// the effort must stay on that model's too.
	setModelEffortContext(c, actualModel)
	c.Set(common.KeyBodyStorage, newStorage)
	c.Request.Body = io.NopCloser(newStorage)
}

func readRequestBodyBytes(c *gin.Context) []byte {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return nil
	}
	bs, err := storage.Bytes()
	if err != nil {
		return nil
	}
	if _, seekErr := storage.Seek(0, io.SeekStart); seekErr != nil {
		return nil
	}
	c.Request.Body = io.NopCloser(storage)
	return bs
}

func stickyEnabled(opts *GatewayOptions, c *gin.Context) bool {
	if opts != nil && opts.Sticky != nil {
		return *opts.Sticky
	}
	if v := c.GetHeader("X-Sticky-Route"); v != "" {
		v = strings.ToLower(strings.TrimSpace(v))
		return v == "1" || v == "true" || v == "yes"
	}
	return true
}

// RewriteRequestBodyModel rewrites the request body's top-level "model" field
// to actualModel so the downstream chain (distributor, relay, upstream) uses
// the concrete model. Exported for the tier failover path in the relay retry
// loop, which must switch the body model when moving to the tier's next
// candidate. No-op when the body is missing, invalid JSON, or has no model
// field.
func RewriteRequestBodyModel(c *gin.Context, actualModel string) {
	rewriteRequestBodyModel(c, actualModel)
}

// resolveFailoverChannelId returns the id of the provider's channel that serves
// the same actual model as the candidate, or 0 when the candidate's own
// channel already serves it (or none exists). Provider channels are named
// after the provider, so they are listed by name and resolved against the
// model each one actually serves.
func resolveFailoverChannelId(cand *Candidate, cfg *GatewayYaml) int {
	if cand == nil || cand.ChannelId <= 0 || cand.ActualModel == "" {
		return 0
	}
	p := cfg.Providers[cand.ProviderId]
	if p == nil {
		return 0
	}
	ids := make([]int, 0, len(p.Models))
	for _, mg := range p.Models {
		if mg == nil || !mg.Enabled {
			continue
		}
		var ch model.Channel
		if err := model.DB.Select("id").Where("name = ?", channelName(cand.ProviderId, mg.Name)).First(&ch).Error; err != nil {
			continue
		}
		if ch.Id == cand.ChannelId {
			return 0
		}
		ids = append(ids, ch.Id)
	}
	ch, ok := ResolveChainChannel(cand.ActualModel, ids)
	if !ok {
		return 0
	}
	return ch.Id
}

// tierConfigured reports whether the group's effective routing actually
// declares tierName. A request naming a tier that is not configured (e.g.
// "auto_max" with only auto_low defined) is not a tier request — it falls
// through to the alias/exact match semantics.
func tierConfigured(prof *EffectiveProfile, tierName string) bool {
	if prof == nil || prof.Routing == nil || prof.Routing.Tiers == nil {
		return false
	}
	t := prof.Routing.Tiers[tierName]
	return t != nil && len(t.Models) > 0
}

// appendTierFallbackCandidates extends an affinity-hit tier plan with the
// tier's full candidate chain: sticky candidate first, then every tier
// candidate not already covered by the sticky one (dedup by
// provider+model+channel). The retry layer walks this chain on failure, so a
// sticky hit on a tier request still has cross-model failover available.
func appendTierFallbackCandidates(plan *GatewayPlan, prof *EffectiveProfile, requestedModel string, c *gin.Context) {
	if plan == nil || len(plan.Candidates) == 0 {
		return
	}
	tierReq := isTierName(requestedModel) && tierConfigured(prof, requestedModel)
	if !tierReq && !planHasChain(plan.Candidates) {
		return
	}
	if tierReq && plan.TierRequest == "" {
		plan.TierRequest = requestedModel
	}
	sticky := plan.Candidates[0]
	extra := buildCandidates(prof, requestedModel, nil, c)
	seen := make(map[string]bool, len(extra)+1)
	seen[stickyKey(sticky)] = true
	for _, cand := range extra {
		if cand == nil {
			continue
		}
		k := stickyKey(cand)
		if seen[k] {
			continue
		}
		seen[k] = true
		plan.Candidates = append(plan.Candidates, cand)
	}
	// The chain's own dispatch model follows the retry layer on failure.
	if tierReq {
		return
	}
	if planHasChain(plan.Candidates) {
		if disp := orderedDispatchModel(plan.Candidates); disp != "" {
			plan.ChainRequest = disp
		}
	}
}

// planHasChain reports whether any candidate of the plan belongs to an
// ordered dispatch list (see Candidate.OrderedChain).
func planHasChain(cands []*Candidate) bool {
	for _, cand := range cands {
		if cand != nil && cand.OrderedChain {
			return true
		}
	}
	return false
}

// orderedDispatchModel returns the model the ordered list dispatches to — the
// actual model of the chain head (GateRank 0), whatever provider serves it.
func orderedDispatchModel(cands []*Candidate) string {
	head := ""
	headRank := 0
	for _, cand := range cands {
		if cand == nil || !cand.OrderedChain || cand.GateRank < 0 {
			continue
		}
		if head == "" || cand.GateRank < headRank {
			head, headRank = cand.ActualModel, cand.GateRank
		}
	}
	return head
}

// stickyKey identifies a candidate for affinity-hit dedup: the same provider
// serving the same concrete model is the same failover unit.
func stickyKey(c *Candidate) string {
	return c.ProviderId + "\x00" + c.ActualModel
}

func candidateFromBinding(cfg *GatewayYaml, rec *AffinityBindingRecord, prof *EffectiveProfile) *Candidate {
	if cfg == nil || rec == nil {
		return nil
	}
	p := cfg.Providers[rec.ProviderId]
	if p == nil || !p.Enabled {
		return nil
	}
	for _, mg := range p.Models {
		if mg == nil || mg.Name != rec.ModelGroup || !mg.Enabled {
			continue
		}
		actual := rec.ActualModel
		if actual == "" {
			parts := splitCSV(mg.Model)
			if len(parts) > 0 {
				actual = parts[0]
			}
		}
		keys := splitCSV(p.Key)
		return &Candidate{
			ProviderId: rec.ProviderId, ProviderName: p.Name,
			KeyIndex: rec.KeyIndex, Keys: keys,
			ModelGroup: mg.Name, ActualModel: actual,
			IsFree: hasTag(mg, "free"),
		}
	}
	_ = prof
	return nil
}

func resolveChannelId(c *Candidate) (int, bool) {
	if c == nil {
		return 0, false
	}
	if c.ChannelId > 0 {
		return c.ChannelId, true
	}
	name := channelName(c.ProviderId, c.ModelGroup)
	var ch model.Channel
	if err := model.DB.Select("id, status").Where("name = ?", name).First(&ch).Error; err != nil {
		return 0, false
	}
	if ch.Status != common.ChannelStatusEnabled {
		return 0, false
	}
	return ch.Id, true
}
