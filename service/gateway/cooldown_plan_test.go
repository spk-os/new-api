package gateway

// 429 限流场景下的 plan 保底与冷却保持测试：
//
// 生产事故（2026-11-01 Jp8lIrMv）：qoder provider 因 429 达 failureThreshold
// 进 300s 冷却后，BuildGatewayPlan 把全部候选跳过、不建 plan，请求回落
// native RetryTimes=5 零 backoff 快打上游；每次兜底捞回 ch40 又被
// ClearChannelCooldown 清空失败计数，180s 渠道冷却一毫秒没活过
// （"最后手段恢复"当日刷 31363 次）。
//
// 修复后契约：
//  1. 全 provider 冷却时仍建 plan —— yaml 的 maxRetries/backoffIntervals/
//     switchDelay 普适生效，429（"稍后重试"）不再被快打；
//  2. 兜底捞回不再清冷却 —— 失败计数与冷却状态跨重试保持。

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cooldownPlanConfig 两个 provider 各一条链：链首 provider 冷却后请求必须
// 仍可被 plan 服务（保底候选），且健康 provider 未冷却时优先选健康者。
// 渠道按 provider Name（channelName 规则）种入测试库，resolveChannelId 按
// 名字查到后绑定 ChannelId。
func cooldownPlanConfig() *GatewayYaml {
	group := baseDefaultGroup()
	return &GatewayYaml{
		LLMGateway: map[string]*StrategyGroup{"default": group},
		ModelNameMapping: []string{
			"agent-x: coolA,coolB",
		},
		Providers: map[string]*Provider{
			"pa": {Name: "e2e-coolpa", Order: 1, Enabled: true, Key: "k1", Models: []*ModelGroup{
				{Name: "m", Model: "coolA", Enabled: true},
			}},
			"pb": {Name: "e2e-coolpb", Order: 2, Enabled: true, Key: "k2", Models: []*ModelGroup{
				{Name: "m", Model: "coolB", Enabled: true},
			}},
		},
	}
}

// TestBuildGatewayPlan_HealthyProviderPreferred 保护正常路径：无冷却时按
// 配置顺序选链首 provider。
func TestBuildGatewayPlan_HealthyProviderPreferred(t *testing.T) {
	db := setupDailyTierTestDB(t)
	for _, name := range []string{"e2e-coolpa", "e2e-coolpb"} {
		require.NoError(t, db.Create(&model.Channel{Name: name, Key: "sk-e2e", Status: common.ChannelStatusEnabled, Models: "coolA,coolB"}).Error)
	}
	resetDailyTierState(t)
	setTestConfig(t, cooldownPlanConfig())
	ClearAffinityBindings()
	t.Cleanup(ClearAffinityBindings)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	c.Set("group", "default")
	setTestBody(t, c, `{"model":"coolA","messages":[]}`)

	prof := ResolveEffectiveProfile("default", "", "", "")
	require.NotNil(t, prof)
	plan, picked, ok := BuildGatewayPlan(c, cooldownPlanConfig(), "", "", "default", prof, "coolA", &GatewayOptions{})
	require.True(t, ok)
	require.NotNil(t, plan)
	require.NotNil(t, picked)
	assert.Equal(t, "pa", picked.ProviderId, "无冷却时链首 provider 被选中")
}

// TestBuildGatewayPlan_AllProvidersCooldownStillPlans 保护修复核心：全部
// provider 都在冷却时 plan 依然建立（picked 落到保底候选），调用方不再
// 回落零 backoff 的 native 路径。日志里对应"all providers in cooldown"。
func TestBuildGatewayPlan_AllProvidersCooldownStillPlans(t *testing.T) {
	db := setupDailyTierTestDB(t)
	for _, name := range []string{"e2e-coolpa", "e2e-coolpb"} {
		require.NoError(t, db.Create(&model.Channel{Name: name, Key: "sk-e2e", Status: common.ChannelStatusEnabled, Models: "coolA,coolB"}).Error)
	}
	resetDailyTierState(t)
	setTestConfig(t, cooldownPlanConfig())
	ClearAffinityBindings()
	t.Cleanup(ClearAffinityBindings)

	ForceProviderCooldown("pa")
	ForceProviderCooldown("pb")
	t.Cleanup(func() {
		ResetProviderHealth("pa")
		ResetProviderHealth("pb")
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	c.Set("group", "default")
	setTestBody(t, c, `{"model":"coolA","messages":[]}`)

	prof := ResolveEffectiveProfile("default", "", "", "")
	require.NotNil(t, prof)
	plan, picked, ok := BuildGatewayPlan(c, cooldownPlanConfig(), "", "", "default", prof, "coolA", &GatewayOptions{})
	require.True(t, ok, "全 provider 冷却时必须仍建 plan（保底候选）")
	require.NotNil(t, plan)
	require.NotNil(t, picked)
	assert.Equal(t, "pa", picked.ProviderId, "保底候选 = 第一个有渠道的候选")
	assert.Greater(t, picked.ChannelId, 0, "保底候选必须已绑定渠道")
}

// TestBuildGatewayPlan_PartialCooldownPicksHealthy 保护部分冷却：冷却的
// provider 的候选保留在 plan 里（链 failover 仍可到达）但 pick 落到健康
// provider；请求体被改写到健康 provider 的链尾模型 coolB。
func TestBuildGatewayPlan_PartialCooldownPicksHealthy(t *testing.T) {
	db := setupDailyTierTestDB(t)
	for _, name := range []string{"e2e-coolpa", "e2e-coolpb"} {
		require.NoError(t, db.Create(&model.Channel{Name: name, Key: "sk-e2e", Status: common.ChannelStatusEnabled, Models: "coolA,coolB"}).Error)
	}
	resetDailyTierState(t)
	setTestConfig(t, cooldownPlanConfig())
	ClearAffinityBindings()
	t.Cleanup(ClearAffinityBindings)

	ForceProviderCooldown("pa")
	t.Cleanup(func() { ResetProviderHealth("pa") })

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	c.Set("group", "default")
	c.Set(mappingChainContextKey, []string{"coolA", "coolB"})
	setTestBody(t, c, `{"model":"coolA","messages":[]}`)

	prof := ResolveEffectiveProfile("default", "", "", "")
	require.NotNil(t, prof)
	plan, picked, ok := BuildGatewayPlan(c, cooldownPlanConfig(), "", "", "default", prof, "coolA", &GatewayOptions{})
	require.True(t, ok)
	require.NotNil(t, picked)
	assert.Equal(t, "pb", picked.ProviderId, "链首 provider 冷却时 pick 落到健康 provider")
	assert.Equal(t, "coolB", picked.ActualModel, "健康 provider 服务的是链尾模型")
	require.NotNil(t, plan)
}

// TestPickPlanCandidate_FallbackSelection 单元级保护 pickPlanCandidate 的
// 两级选择：健康优先、全冷却给保底、无候选返回 nil。
func TestPickPlanCandidate_FallbackSelection(t *testing.T) {
	cooling := &Candidate{ProviderId: "pa", ActualModel: "m1", ChannelId: 1}
	healthy := &Candidate{ProviderId: "pb", ActualModel: "m2", ChannelId: 2}

	ForceProviderCooldown("pa")
	t.Cleanup(func() { ResetProviderHealth("pa") })

	// 冷却在前、健康在后：选健康者，fallback 仍是第一个有渠道的候选。
	picked, fallback := pickPlanCandidate([]*Candidate{cooling, healthy})
	require.NotNil(t, picked)
	assert.Equal(t, "pb", picked.ProviderId)
	require.NotNil(t, fallback)
	assert.Equal(t, "pa", fallback.ProviderId, "fallback 是第一个有渠道的候选（含冷却者）")

	// 全冷却：picked 为 nil、fallback 保留 —— BuildGatewayPlan 用它保底。
	picked, fallback = pickPlanCandidate([]*Candidate{cooling})
	assert.Nil(t, picked)
	require.NotNil(t, fallback)
	assert.Equal(t, "pa", fallback.ProviderId)

	// 无渠道候选：两者皆 nil（不建 plan，保持无渠道语义）。
	picked, fallback = pickPlanCandidate([]*Candidate{{ProviderId: "px", ActualModel: "m", ChannelId: 0}})
	assert.Nil(t, picked)
	assert.Nil(t, fallback)
}
