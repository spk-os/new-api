package gateway

import (
	"io"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// chainPlan builds the plan the strategy pass produces for an ordered
// dispatch list (model_name_mapping chain / capability list).
// headAttempted marks the plan head as already attempted, as the strategy
// pass does for the model the request was first dispatched to.
func chainPlan(c *gin.Context, cands ...*Candidate) *GatewayPlan {
	for i, cand := range cands {
		cand.OrderedChain = true
		cand.GateRank = i
	}
	RecordUsedModel(c, cands[0])
	return &GatewayPlan{ChainRequest: cands[0].ActualModel, Candidates: cands}
}

// TestNextChainCandidate_OrderedList protects the public contract "if the
// head model fails, switch to the next listed model": candidates are offered
// in list order, an already-tried model is skipped even when it sits on a
// different channel, and exhaustion reports false.
func TestNextChainCandidate_OrderedList(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	plan := chainPlan(c,
		&Candidate{ProviderId: "head", ChannelId: 10, ActualModel: "chainA"},
		&Candidate{ProviderId: "tail", ChannelId: 11, ActualModel: "chainB"},
	)

	got, ok := NextChainCandidate(c, plan, 10)
	require.True(t, ok)
	assert.Equal(t, "chainB", got.ActualModel, "the head failed: the next listed model is the failover target")

	// The failed head must never come back, not even after its provider was
	// put on cooldown by a prior attempt: the tail stays the next offer.
	ForceProviderCooldown("head")
	t.Cleanup(func() { ResetProviderHealth("head") })
	got, ok = NextChainCandidate(c, plan, 10)
	require.True(t, ok)
	assert.Equal(t, "tail", got.ProviderId, "the failed head is never offered again")
	ResetProviderHealth("head")

	// A model chain may move to the next model on the very channel that just
	// failed: the channel serves the tail under its own upstream identity.
	got, ok = NextChainCandidate(c, plan, 11)
	require.True(t, ok)
	assert.Equal(t, "chainB", got.ActualModel, "the chain's next model is offered on the failed channel too")

	// A tried identity is skipped by provider+model, not by channel: marking
	// the tail as tried must not resurrect the head when both share a channel.
	c.Set(useModelContextKey, []string{plan.Candidates[1].ChainKey()})
	got, ok = NextChainCandidate(c, plan, 10)
	require.True(t, ok)
	assert.NotEqual(t, "tail", got.ProviderId, "the tried identity is skipped even on a different channel")
	c.Set(useModelContextKey, nil)

	c.Set(useModelContextKey, []string{
		plan.Candidates[0].ChainKey(),
		plan.Candidates[1].ChainKey(),
	})
	_, ok = NextChainCandidate(c, plan, 11)
	assert.False(t, ok, "every listed model tried must report exhaustion")
}

// TestNextChainCandidate_ChainIgnoresCooldown protects the chain order
// contract: the model that just failed puts its provider on cooldown, so
// filtering on cooldown here would make the rest of the chain unreachable.
func TestNextChainCandidate_ChainIgnoresCooldown(t *testing.T) {
	c := &gin.Context{}
	plan := chainPlan(c,
		&Candidate{ProviderId: "head", ChannelId: 10, ActualModel: "chainA"},
		&Candidate{ProviderId: "tail", ChannelId: 11, ActualModel: "chainB"},
	)
	ForceProviderCooldown("tail")
	t.Cleanup(func() { ResetProviderHealth("tail") })

	got, ok := NextChainCandidate(c, plan, 10)
	require.True(t, ok)
	assert.Equal(t, "tail", got.ProviderId)
}

// TestNextChainCandidate_SkipsDailyMaxCapped protects the hard-cap contract
// on the failover path: unlike cooldown, daily_token_max is an admin
// constraint — a provider that reached today's cap (including crossing it
// mid-request) must never receive the next chain attempt.
func TestNextChainCandidate_SkipsDailyMaxCapped(t *testing.T) {
	resetDailyTierState(t)
	setupDailyTierTestDB(t)
	prevCfg := GetConfig()
	t.Cleanup(func() { SetConfig(prevCfg) })
	SetConfig(&GatewayYaml{Providers: map[string]*Provider{
		"head": {Name: "ch-head", Enabled: true},
		"tail": {Name: "ch-tail", Enabled: true, DailyTokenMax: 1}, // 1W = 10000 tokens
	}})
	seedDailyTierChannel(t, "ch-head", 0)
	tailId := seedDailyTierChannel(t, "ch-tail", 9999)

	c := &gin.Context{}
	plan := chainPlan(c,
		&Candidate{ProviderId: "head", ChannelId: 10, ActualModel: "chainA"},
		&Candidate{ProviderId: "tail", ChannelId: 11, ActualModel: "chainB"},
	)

	got, ok := NextChainCandidate(c, plan, 10)
	require.True(t, ok)
	assert.Equal(t, "tail", got.ProviderId, "below the cap the tail is a normal failover target")

	// Usage crosses the cap mid-request: the tail must no longer be offered.
	RecordChannelDailyUsage(tailId, 1)
	_, ok = NextChainCandidate(c, plan, 10)
	assert.False(t, ok, "a provider at its daily_token_max must not receive a failover attempt")
}

// TestNextChainCandidate_OrderedChainOnly protects the scope: without a
// TierRequest only OrderedChain candidates are chain members, and a plan
// without any chain request yields nothing.
func TestNextChainCandidate_OrderedChainOnly(t *testing.T) {
	c := &gin.Context{}
	plain := &GatewayPlan{ChainRequest: "chainA", Candidates: []*Candidate{
		{ProviderId: "head", ChannelId: 10, ActualModel: "chainA"},
	}}
	_, ok := NextChainCandidate(c, plain, 10)
	assert.False(t, ok, "non-chain candidates are left to the pre-existing retry path")

	assert.False(t, IsModelChainRequest(&GatewayPlan{Candidates: plain.Candidates}))
}

// TestAdvanceModelChain_RewritesBodyAndModel protects the advancement wiring
// the retry loop depends on: once the head model has no usable channel, the
// body carries the next listed model, the retry picker asks for it, and the
// candidate is recorded so the chain cannot offer it again.
func TestAdvanceModelChain_RewritesBodyAndModel(t *testing.T) {
	db := setupDailyTierTestDB(t)
	previousMemoryCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	ch := &model.Channel{Name: "e2e-chaintail", Key: "sk-e2e", Status: common.ChannelStatusEnabled, Models: "chainB"}
	require.NoError(t, db.Create(ch).Error)
	model.CacheUpdateChannel(ch)
	t.Cleanup(func() {
		common.MemoryCacheEnabled = previousMemoryCache
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	setTestBody(t, c, `{"model":"chainA","messages":[]}`)
	plan := chainPlan(c,
		&Candidate{ProviderId: "spare", ChannelId: ch.Id, ActualModel: "chainC"},
		&Candidate{ProviderId: "tail", ChannelId: ch.Id, ActualModel: "chainB"},
	)

	target, ok := AdvanceModelChain(c, plan, &ChainRetryParam{}, 10)
	require.True(t, ok)
	assert.Equal(t, ch.Id, target.Channel.Id)
	assert.True(t, target.OwnChannel)
	assert.Equal(t, "chainB", plan.ReloadModel)
	assert.Contains(t, readTestBody(t, c), `"model":"chainB"`)
	assert.Contains(t, c.GetStringSlice(useModelContextKey), target.Candidate.ChainKey(),
		"the advanced model must be recorded as tried")

	_, ok = AdvanceModelChain(c, plan, &ChainRetryParam{}, ch.Id)
	assert.False(t, ok, "the same model must not be offered twice")
}

// TestChainChannelServesModel protects the failover-channel predicate: a
// channel serves a model when it lists it (in ratio-matching form too) or
// maps an alias to it, and never when it lists other models only.
func TestChainChannelServesModel(t *testing.T) {
	mapping := `{"alias":"chainC"}`
	ch := &model.Channel{Models: "chainB,other", ModelMapping: &mapping}
	assert.False(t, ChainChannelServesModel(ch, "chainA"))
	assert.True(t, ChainChannelServesModel(ch, "chainB"))
	assert.True(t, ChainChannelServesModel(ch, "chainC"), "a mapping target is served by the channel")
	assert.False(t, ChainChannelServesModel(nil, "chainB"))
	assert.False(t, ChainChannelServesModel(ch, ""))
}

// setTestBody installs body as the request body the gateway helpers read.
func setTestBody(t *testing.T, c *gin.Context, body string) {
	t.Helper()
	storage, err := common.CreateBodyStorage([]byte(body))
	require.NoError(t, err)
	c.Set(common.KeyBodyStorage, storage)
	c.Request.Body = io.NopCloser(storage)
}

// readTestBody returns the current request body after the helpers rewrote it.
func readTestBody(t *testing.T, c *gin.Context) string {
	t.Helper()
	storage, err := common.GetBodyStorage(c)
	require.NoError(t, err)
	bs, err := storage.Bytes()
	require.NoError(t, err)
	return string(bs)
}

// mappingChainConfig is the sandbox shape: model_name_mapping rewrites chainA
// to "chainA:chainB", the head provider is ordered first and the tail second,
// and providers[].models list both chain members (fallback parser).
func mappingChainConfig() *GatewayYaml {
	group := baseDefaultGroup()
	return &GatewayYaml{
		LLMGateway:       map[string]*StrategyGroup{"default": group},
		ModelNameMapping: []string{"chainA:chainB"},
		Providers: map[string]*Provider{
			"chainhead": {Name: "e2e-chainhead", Order: 1, Enabled: true, Models: []*ModelGroup{
				{Name: "head", Model: "chainA,chainB", Enabled: true},
			}},
			"chaintail": {Name: "e2e-chaintail", Order: 2, Enabled: true, Models: []*ModelGroup{
				{Name: "tail", Model: "chainA,chainB", Enabled: true},
			}},
		},
	}
}

// TestBuildGatewayPlan_MappingChainHeadFirst protects the mapping-chain
// contract end to end: after model_name_mapping rewrote the body to the head
// model, the strategy pass must still expand the request into the full
// mapping chain (the mapped name no longer matches the providers' model
// groups by exact match), keep the chain head as the dispatched model, and
// offer the tail when the head fails.
func TestBuildGatewayPlan_MappingChainHeadFirst(t *testing.T) {
	db := setupDailyTierTestDB(t)
	for _, name := range []string{"e2e-chainhead", "e2e-chaintail"} {
		require.NoError(t, db.Create(&model.Channel{Name: name, Key: "sk-e2e", Status: common.ChannelStatusEnabled, Models: "chainA,chainB"}).Error)
	}
	resetDailyTierState(t)
	cfg := mappingChainConfig()
	setTestConfig(t, cfg)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	c.Set("group", "default")
	c.Set(mappingChainContextKey, []string{"chainA", "chainB"})
	setTestBody(t, c, `{"model":"chainA","messages":[]}`)
	// The first strategy pass dispatched the head model already: it is tried
	// before the head's channel fails, so the failover must not re-offer it.
	RecordUsedModel(c, &Candidate{ProviderId: "chainhead", ActualModel: "chainA"})
	prof := ResolveEffectiveProfile("default", "", "", "")
	require.NotNil(t, prof)

	plan, picked, ok := BuildGatewayPlan(c, cfg, "", "", "default", prof, "chainA", &GatewayOptions{})
	require.True(t, ok, "the mapping chain must be servable")
	require.NotNil(t, picked)
	assert.Equal(t, "chainA", picked.ActualModel, "the chain head is dispatched first")
	assert.Equal(t, "chainhead", picked.ProviderId)
	assert.Equal(t, "chainA", plan.ChainRequest, "the plan is an ordered chain request")
	require.Len(t, plan.Candidates, 4, "both chain members on both providers are candidates")
	head := plan.Candidates[0]
	assert.Equal(t, "chainhead", head.ProviderId, "every channel of the head model precedes the tail")
	assert.Equal(t, "chainA", head.ActualModel)
	for _, cand := range plan.Candidates {
		assert.True(t, cand.OrderedChain)
	}
	assert.Equal(t, "chainA", plan.Candidates[1].ActualModel)
	assert.Equal(t, "chainB", plan.Candidates[2].ActualModel, "the tail follows the head")

	// The head model failed: its other provider comes first, then the tail.
	got, ok := NextChainCandidate(c, plan, picked.ChannelId)
	require.True(t, ok, "the head's own channel failed; its other channel and the tail remain")
	assert.Equal(t, "chaintail", got.ProviderId)
	assert.Equal(t, "chainA", got.ActualModel, "the head model is still untried on the tail provider")

	RecordUsedModel(c, got)
	got, ok = NextChainCandidate(c, plan, got.ChannelId)
	require.True(t, ok)
	assert.Equal(t, "chainB", got.ActualModel, "once the head model is tried everywhere the tail model follows")
	assert.Equal(t, "chainhead", got.ProviderId, "the list order (head, tail) is kept per model")
}

// TestGatewayStrategyPass_MappingChainReusesPlan protects the second
// strategy pass (the middleware runs globally and again on the relay route
// group): with the plan from the first pass in context and the body rewritten
// to the chain head, the pass must reuse the plan with ReloadModel set to the
// head — rebuilding from the mapped name would size a chain-less plan.
func TestGatewayStrategyPass_MappingChainReusesPlan(t *testing.T) {
	setupDailyTierTestDB(t)
	resetDailyTierState(t)
	cfg := mappingChainConfig()
	setTestConfig(t, cfg)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	c.Set("group", "default")
	c.Set(mappingChainContextKey, []string{"chainA", "chainB"})
	setTestBody(t, c, `{"model":"chainA","messages":[]}`)
	common.SetContextKey(c, constant.ContextKeyGatewayPlan, &GatewayPlan{
		ChainRequest: "chainA",
		Candidates: []*Candidate{
			{ProviderId: "chainhead", ActualModel: "chainA", OrderedChain: true},
			{ProviderId: "chaintail", ActualModel: "chainB", OrderedChain: true, GateRank: 1},
		},
	})
	previousEnabled := common.GatewayRoutingEnabled
	common.GatewayRoutingEnabled = true
	t.Cleanup(func() { common.GatewayRoutingEnabled = previousEnabled })

	GatewayStrategyMiddleware()(c)

	plan := GetGatewayPlanFromContext(c)
	require.NotNil(t, plan, "the second pass must keep the first pass plan")
	assert.Equal(t, "chainA", plan.ReloadModel, "the reused plan relays to the chain head")
	assert.Equal(t, "chainB", plan.Candidates[1].ActualModel, "the tail stays behind the head")
}

// TestMappingChainActive_RequiresFailoverTarget protects the activation
// rule: only a chain with a failover target makes the request an ordered
// dispatch request. A single-model mapping is a plain rename; treating it as
// a chain would mark its only candidate as an ordered-chain member and change
// the retry path for ordinary mapped requests.
func TestMappingChainActive_RequiresFailoverTarget(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	assert.False(t, mappingChainActive(c), "no mapping chain in context")
	c.Set(mappingChainContextKey, []string{"chainA"})
	assert.False(t, mappingChainActive(c), "a single-model mapping is a rename, not a chain")
	c.Set(mappingChainContextKey, []string{"chainA", "chainB"})
	assert.True(t, mappingChainActive(c), "a chain with a failover target is active")
}
