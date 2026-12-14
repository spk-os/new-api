package gateway

// 探针选路四路径软语义测试（C 修复）+ 失败分类测试：
//
// 被避候选降权不排除（全被避保底仍在）：
//  1. pickPlanCandidate（middleware.go）：被避跳过但 fallback 保留首个
//     channel-bound；全被避 picked=nil、fallback 保底。
//  2. nextChainCandidate（relay_integration.go 两遍）：第一遍避被避，全被避
//     第二遍忽略 avoid，其余规则（已试、daily-cap）不变。
//  3. NextPlanRetryChannel：被避与冷却同降为 fallback，实时读（先选后建绑定
//     再选变化）。
//  4. 亲和 hit 被避 → BreakAffinityBinding 优先于 daily-tier 检查
//     （middleware.go BuildGatewayPlan）。
//
// 失败分类（RecordProviderFailureForChannel）：429/401/402/403 不走探针门控
// （直接阈值冷却路径）；500/502/408/0 走探针门控；ProbeOnCooldown=false 时
// 5xx 也走普通路径。

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ginContextWithSession 构造带会话头（无 plan）的 gin.Context。
func ginContextWithSession(sessionId string) *gin.Context {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("X-Claude-Code-Session-Id", sessionId)
	c.Request = req
	return c
}

// ginContextWithSessionAndPlan 构造带会话头与 plan 的 gin.Context。
func ginContextWithSessionAndPlan(sessionId string, plan *GatewayPlan) *gin.Context {
	c := ginContextWithSession(sessionId)
	common.SetContextKey(c, constant.ContextKeyGatewayPlan, plan)
	return c
}

// TestAvoid_PickPlanCandidate_SoftDemote 路径一：pickPlanCandidate 被避跳过
// 但 fallback 保留首个 channel-bound 候选；全被避保底仍在。
func TestAvoid_PickPlanCandidate_SoftDemote(t *testing.T) {
	ClearSessionAvoidStore()
	t.Cleanup(ClearSessionAvoidStore)

	avoided := &Candidate{ProviderId: "pa", ChannelId: 1, ActualModel: "m1"}
	healthy := &Candidate{ProviderId: "pb", ChannelId: 2, ActualModel: "m1"}

	SetSessionAvoid("sess-pick", "pa", "m1", 60*1e9)

	// 部分被避：跳过被避者选健康者，fallback 是首个 channel-bound 候选（含被避）。
	picked, fallback := pickPlanCandidate([]*Candidate{avoided, healthy}, "sess-pick")
	require.NotNil(t, picked)
	assert.Equal(t, "pb", picked.ProviderId, "被避候选被跳过")
	require.NotNil(t, fallback)
	assert.Equal(t, "pa", fallback.ProviderId, "fallback 保留首个 channel-bound 候选（软语义不剔除）")

	// 全被避：picked=nil、fallback 保底 —— BuildGatewayPlan 用它保底。
	picked, fallback = pickPlanCandidate([]*Candidate{avoided}, "sess-pick")
	assert.Nil(t, picked, "全被避时 picked 为 nil")
	require.NotNil(t, fallback, "全被避时 fallback 保底仍在")
	assert.Equal(t, "pa", fallback.ProviderId)

	// 无会话/无绑定时不受影响。
	picked, fallback = pickPlanCandidate([]*Candidate{avoided, healthy}, "")
	require.NotNil(t, picked)
	assert.Equal(t, "pa", picked.ProviderId, "无会话头时按原顺序选")
	require.NotNil(t, fallback)
}

// TestAvoid_NextChainCandidate_TwoPasses 路径二：nextChainCandidate 两遍。
// 部分被避 → 第一遍选未避者；全被避 → 第二遍忽略 avoid 仍出候选；已试/
// daily-cap 规则不被 avoid 绕过。
func TestAvoid_NextChainCandidate_TwoPasses(t *testing.T) {
	ClearSessionAvoidStore()
	t.Cleanup(ClearSessionAvoidStore)

	c := ginContextWithSession("sess-chain")
	plan := &GatewayPlan{ChainRequest: "chainA", Candidates: []*Candidate{
		{ProviderId: "pa", ChannelId: 10, ActualModel: "chainA", OrderedChain: true, GateRank: 0},
		{ProviderId: "pb", ChannelId: 11, ActualModel: "chainB", OrderedChain: true, GateRank: 1},
	}}
	RecordUsedModel(c, plan.Candidates[0]) // 链首已试

	// 部分被避：被避的链尾被跳过时第二遍仍可到达，但有健康候选时优先健康者。
	SetSessionAvoid("sess-chain", "pb", "chainB", 60*1e9)
	got, ok := NextChainCandidate(c, plan, 10)
	require.True(t, ok)
	assert.Equal(t, "pb", got.ProviderId, "链上唯一剩余候选即使被避也由第二遍保底返回（软语义）")

	// 全被避 → 第二遍忽略 avoid 仍出候选；已试规则不被绕过。
	SetSessionAvoid("sess-chain", "pa", "chainA", 60*1e9)
	c2 := ginContextWithSession("sess-chain2")
	plan2 := &GatewayPlan{ChainRequest: "chainA", Candidates: []*Candidate{
		{ProviderId: "pa", ChannelId: 10, ActualModel: "chainA", OrderedChain: true, GateRank: 0},
		{ProviderId: "pb", ChannelId: 11, ActualModel: "chainB", OrderedChain: true, GateRank: 1},
	}}
	RecordUsedModel(c2, plan2.Candidates[0])
	SetSessionAvoid("sess-chain2", "pb", "chainB", 60*1e9)
	got, ok = NextChainCandidate(c2, plan2, 10)
	require.True(t, ok, "全被避时第二遍忽略 avoid 仍出候选")
	assert.Equal(t, "pb", got.ProviderId)

	// 已试规则不被 avoid 绕过：链尾也已试 → 耗尽，第二遍也无可提供。
	RecordUsedModel(c2, got)
	_, ok = NextChainCandidate(c2, plan2, 11)
	assert.False(t, ok, "已试的候选不被 avoid 第二遍复活")
}

// TestAvoid_NextChainCandidate_DailyCapNotBypassedByAvoid daily-cap 规则不被
// avoid 绕过：触顶 provider 不因第二遍忽略 avoid 而被重新提供。
func TestAvoid_NextChainCandidate_DailyCapNotBypassedByAvoid(t *testing.T) {
	resetDailyTierState(t)
	setupDailyTierTestDB(t)
	prevCfg := GetConfig()
	t.Cleanup(func() { SetConfig(prevCfg) })
	SetConfig(&GatewayYaml{Providers: map[string]*Provider{
		"pa": {Name: "ch-avoid-cap-a", Enabled: true},
		"pb": {Name: "ch-avoid-cap-b", Enabled: true, DailyTokenMax: 1}, // 1W
	}})
	headId := seedDailyTierChannel(t, "ch-avoid-cap-a", 0)
	cappedId := seedDailyTierChannel(t, "ch-avoid-cap-b", 9999)

	ClearSessionAvoidStore()
	t.Cleanup(ClearSessionAvoidStore)
	c := ginContextWithSession("sess-cap")
	plan := &GatewayPlan{ChainRequest: "chainA", Candidates: []*Candidate{
		{ProviderId: "pa", ChannelId: headId, ActualModel: "chainA", OrderedChain: true, GateRank: 0},
		{ProviderId: "pb", ChannelId: cappedId, ActualModel: "chainB", OrderedChain: true, GateRank: 1},
	}}
	RecordUsedModel(c, plan.Candidates[0])
	SetSessionAvoid("sess-cap", "pa", "chainA", 60*1e9)

	// 未触顶：被避的 head 因已试仍跳过，尾部未触顶是正常候选。
	got, ok := NextChainCandidate(c, plan, headId)
	require.True(t, ok)
	assert.Equal(t, "pb", got.ProviderId)

	// 触顶后：即使全被避，第二遍也必须跳过触顶 provider。
	RecordChannelDailyUsage(cappedId, 1)
	_, ok = NextChainCandidate(c, plan, headId)
	assert.False(t, ok, "daily_token_max 触顶的 provider 不被 avoid 第二遍绕过")
}

// TestAvoid_NextPlanRetryChannel_LiveAvoidRead 路径三：NextPlanRetryChannel
// 被避降为 fallback + 实时读（先选后建绑定再选变化）。
func TestAvoid_NextPlanRetryChannel_LiveAvoidRead(t *testing.T) {
	db := setupDailyTierTestDB(t)
	enableChannelCache(t)
	idA := seedPlanRetryChannel(t, db, "avoid-pr-a", common.ChannelStatusEnabled)
	idB := seedPlanRetryChannel(t, db, "avoid-pr-b", common.ChannelStatusEnabled)

	ClearSessionAvoidStore()
	t.Cleanup(ClearSessionAvoidStore)

	c := ginContextWithSession("sess-retry")
	plan := &GatewayPlan{Candidates: []*Candidate{
		{ProviderId: "pa", ChannelId: idA, ActualModel: "m1"},
		{ProviderId: "pb", ChannelId: idB, ActualModel: "m1"},
	}}

	// 未建绑定：选 plan 顺序的下一个候选（idA 失败后 → idB）。
	got, ok := NextPlanRetryChannel(c, plan, idA, nil)
	require.True(t, ok)
	assert.Equal(t, idB, got.ChannelId)

	// 中途建绑定（探针成功在重试间落地）：实时读 —— 下次选择立即降级被避者，
	// 未被避的 idA 顶上（失败渠道改为不存在的渠道，两个候选都可用）。
	SetSessionAvoid("sess-retry", "pb", "m1", 60*1e9)
	got, ok = NextPlanRetryChannel(c, plan, 999999, nil)
	require.True(t, ok)
	assert.Equal(t, idA, got.ChannelId, "被避候选被降级，未被避候选优先")

	// 全被避：保底返回第一个其余条件可用的候选（软语义不剔除）。
	SetSessionAvoid("sess-retry", "pa", "m1", 60*1e9)
	got, ok = NextPlanRetryChannel(c, plan, 999999, nil)
	require.True(t, ok)
	assert.Equal(t, idA, got.ChannelId, "全被避时保底返回第一个可用候选")
}

// TestAvoid_AffinityHitBreaksBinding 路径四：亲和 hit 被避 → BreakAffinityBinding
// 优先于 daily-tier 检查（绑定被破，请求走重建）。
func TestAvoid_AffinityHitBreaksBinding(t *testing.T) {
	resetDailyTierState(t)
	setupDailyTierTestDB(t)
	prevRouting := common.GatewayRoutingEnabled
	prevAffinityEnabled := common.GatewayAffinityEnabled
	common.GatewayRoutingEnabled = true
	common.GatewayAffinityEnabled = true
	t.Cleanup(func() {
		common.GatewayRoutingEnabled = prevRouting
		common.GatewayAffinityEnabled = prevAffinityEnabled
	})

	setTestConfig(t, &GatewayYaml{
		LLMGateway: map[string]*StrategyGroup{
			"default": {
				Enabled:  dailyTierTestBoolPtr(true),
				Affinity: &AffinityConfig{Enabled: true, Binding: &AffinityBinding{TTL: 600, MaxTTL: 3600}},
			},
		},
		Providers: map[string]*Provider{
			"pa": {Name: "ch-avoid-aff-a", Enabled: true, Order: 0, Key: "k1", Models: []*ModelGroup{{Name: "default", Model: "m1", Enabled: true}}},
			"pb": {Name: "ch-avoid-aff-b", Enabled: true, Order: 0, Key: "k2", Models: []*ModelGroup{{Name: "default", Model: "m1", Enabled: true}}},
		},
	})
	idA := seedDailyTierChannel(t, "ch-avoid-aff-a", 0)
	seedDailyTierChannel(t, "ch-avoid-aff-b", 0)
	ClearAffinityBindings()
	t.Cleanup(ClearAffinityBindings)
	ClearSessionAvoidStore()
	t.Cleanup(ClearSessionAvoidStore)

	// 建立亲和绑定到 pa/m1。
	SetAffinityBinding(&AffinityBindingRecord{
		ClientId: "cli-avoid", TaskId: "task-avoid", ProviderId: "pa", ProviderName: "ch-avoid-aff-a",
		ChannelId: idA, ModelGroup: "default", ActualModel: "m1",
	}, 600*1e9)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Request.Header.Set("X-Client-ID", "cli-avoid")
	c.Request.Header.Set("X-Task-ID", "task-avoid")
	c.Request.Header.Set("X-Claude-Code-Session-Id", "sess-aff")
	c.Request.Header.Set("Content-Type", "application/json")
	setTestBody(t, c, `{"model":"m1","messages":[]}`)

	prof := ResolveEffectiveProfile("default", "cli-avoid", "", "")
	require.NotNil(t, prof)

	// 未被避：亲和命中，plan.AffinityHit=true。
	plan, picked, ok := BuildGatewayPlan(c, GetConfig(), "cli-avoid", "task-avoid", "default", prof, "m1", &GatewayOptions{})
	require.True(t, ok)
	require.NotNil(t, plan)
	assert.True(t, plan.AffinityHit, "前置：未避时亲和命中")
	assert.Equal(t, "pa", picked.ProviderId)

	// 会话负向绑定 pa/m1：亲和 hit 被避 → 绑定被破，重建不走亲和。
	SetSessionAvoid("sess-aff", "pa", "m1", 60*1e9)
	plan, picked, ok = BuildGatewayPlan(c, GetConfig(), "cli-avoid", "task-avoid", "default", prof, "m1", &GatewayOptions{})
	require.True(t, ok)
	require.NotNil(t, plan)
	assert.False(t, plan.AffinityHit, "被避的亲和绑定被破，plan 走重建")
	rec := GetAffinityBinding("cli-avoid", "task-avoid")
	require.NotNil(t, rec)
	assert.True(t, rec.Broken, "被避命中触发 BreakAffinityBinding")

	// 破绑后重建应可服务（选到 pb 或被避降级的 pa 保底，均可）。
	assert.NotNil(t, picked)
}

// TestFailureClassification_ClientErrorsBypassProbeGate 失败分类：
// 429/401/402/403 不走探针门控（直接阈值冷却路径）；500/502/408/0 走探针
// 门控；ProbeOnCooldown=false 时 5xx 也走普通路径。
func TestFailureClassification_ClientErrorsBypassProbeGate(t *testing.T) {
	setupProbeGateState(t)

	plan := func(channelId int, providerId string) *GatewayPlan {
		return &GatewayPlan{Candidates: []*Candidate{{ChannelId: channelId, ProviderId: providerId, ActualModel: "m1"}}}
	}

	// 429/401/402/403：三次达阈值走普通路径 → 真冷却（无 pending 中间态）。
	for _, code := range []int{429, 401, 402, 403} {
		providerId := "cls-" + strconv.Itoa(code)
		c := ginContextWithSessionAndPlan("sess-cls", plan(77, providerId))
		for range 3 {
			RecordProviderFailureForChannel(c, 77, code)
		}
		h := GetProviderHealth(providerId)
		require.NotNil(t, h, "code=%d：失败必须记账", code)
		assert.False(t, h.ProbePending, "code=%d：客户端类错误不走探针门控（无 pending 态）", code)
		assert.False(t, h.CooldownUntil.IsZero(), "code=%d：达阈值走普通冷却路径", code)
		assert.True(t, IsProviderInCooldown(providerId), "code=%d：达阈值后进入冷却", code)
		ResetProviderHealth(providerId)
	}

	// 500/502/408/0：三次达阈值走探针门控 → pending 态（非真冷却）。
	for _, code := range []int{500, 502, 408, 0} {
		providerId := "cls-" + strconv.Itoa(code)
		c := ginContextWithSessionAndPlan("sess-cls", plan(77, providerId))
		for range 2 {
			RecordProviderFailureForChannel(c, 77, code)
		}
		h := GetProviderHealth(providerId)
		require.NotNil(t, h)
		assert.False(t, h.ProbePending, "code=%d：两次失败未达阈值", code)
		RecordProviderFailureForChannel(c, 77, code)
		h = GetProviderHealth(providerId)
		require.NotNil(t, h, "code=%d：失败必须记账", code)
		assert.True(t, h.ProbePending, "code=%d：probe-eligible 失败达阈值进 pending 探针态", code)
		assert.True(t, h.CooldownUntil.IsZero(), "code=%d：pending 阶段不是真冷却", code)
		ResetProviderHealth(providerId)
	}
}

// TestFailureClassification_ProbeDisabledUsesPlainPath probeOnCooldown=false：
// 5xx 也走普通阈值冷却路径。
func TestFailureClassification_ProbeDisabledUsesPlainPath(t *testing.T) {
	setupProbeGateState(t)
	disabled := false
	SetConfig(&GatewayYaml{
		LLMGateway: map[string]*StrategyGroup{
			"default": {LLMCommon: &LLMCommon{ProviderRetry: &ProviderRetry{
				Provider: &ProviderSwitch{ProbeOnCooldown: &disabled},
			}}},
		},
	})

	c := ginContextWithSessionAndPlan("sess-cls-off", &GatewayPlan{Candidates: []*Candidate{
		{ChannelId: 77, ProviderId: "cls-probe-off", ActualModel: "m1"},
	}})
	for range 3 {
		RecordProviderFailureForChannel(c, 77, 500)
	}
	h := GetProviderHealth("cls-probe-off")
	require.NotNil(t, h)
	assert.False(t, h.ProbePending, "probeOnCooldown=false 时 5xx 走普通路径（无 pending）")
	assert.False(t, h.CooldownUntil.IsZero(), "普通路径达阈值直接真冷却")
}
