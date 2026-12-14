package gateway

// 非链式请求的 plan 顺序重试选路测试：首个渠道失败进入"trying different
// channel"分支时，重选必须沿 plan.Candidates 的 provider 顺序走，而不是
// 原生的随机重选（2026-12-14 事故：deveco #26 失败后随机落到 order 更低的
// wb_3633，而 plan 里还有三个健康的 deveco 渠道）。

import (
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// seedPlanRetryChannel 在测试库建渠道并写入内存渠道缓存（CacheGetChannel
// 走缓存），返回渠道 id。
func seedPlanRetryChannel(t *testing.T, db *gorm.DB, name string, status int) int {
	t.Helper()
	ch := &model.Channel{Name: name, Key: "sk-e2e", Status: status, Models: "m1,m2"}
	require.NoError(t, db.Create(ch).Error)
	model.CacheUpdateChannel(ch)
	return ch.Id
}

// enableChannelCache turns the memory channel cache on for the test: the
// plan-retry helper resolves candidates through model.CacheGetChannel.
func enableChannelCache(t *testing.T) {
	t.Helper()
	prev := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	t.Cleanup(func() { common.MemoryCacheEnabled = prev })
}

// TestNextPlanRetryChannel_PlanOrder 保护顺序契约：失败渠道之后的候选按
// plan 顺序提供；渠道级冷却（调用方传入）、use_channel 已试渠道都被跳过；
// 全部不可用时报告耗尽。
func TestNextPlanRetryChannel_PlanOrder(t *testing.T) {
	db := setupDailyTierTestDB(t)
	enableChannelCache(t)
	idA := seedPlanRetryChannel(t, db, "pr-a", common.ChannelStatusEnabled)
	idB := seedPlanRetryChannel(t, db, "pr-b", common.ChannelStatusEnabled)
	idC := seedPlanRetryChannel(t, db, "pr-c", common.ChannelStatusEnabled)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	plan := &GatewayPlan{Candidates: []*Candidate{
		{ProviderId: "pa", ChannelId: idA, ActualModel: "m1"},
		{ProviderId: "pb", ChannelId: idB, ActualModel: "m1"},
		{ProviderId: "pc", ChannelId: idC, ActualModel: "m1"},
	}}

	got, ok := NextPlanRetryChannel(c, plan, idA, nil)
	require.True(t, ok)
	assert.Equal(t, idB, got.ChannelId, "失败渠道之后按 plan 顺序提供下一个候选")

	// 调用方传入的渠道级冷却集合：冷却中的渠道被跳过。
	got, ok = NextPlanRetryChannel(c, plan, idA, map[int]bool{idB: true})
	require.True(t, ok)
	assert.Equal(t, idC, got.ChannelId, "渠道冷却的候选被跳过")

	// use_channel 里已试过的渠道同样被跳过。
	c.Set("use_channel", []string{strconv.Itoa(idB)})
	got, ok = NextPlanRetryChannel(c, plan, idA, nil)
	require.True(t, ok)
	assert.Equal(t, idC, got.ChannelId, "use_channel 已试过的渠道被跳过")
	c.Set("use_channel", nil)

	_, ok = NextPlanRetryChannel(c, plan, idA, map[int]bool{idB: true, idC: true})
	assert.False(t, ok, "候选全部不可用时报告耗尽，调用方回落原生重选")
}

// TestNextPlanRetryChannel_CooldownDemoted 保护降级语义：provider 冷却不
// 剔除候选——有健康候选时先给健康的；剩余候选全在冷却 provider 上时，
// 返回第一个其余条件可用的保底候选（与 BuildGatewayPlan 一致：冷却绝不
// 拿走最后一个选项）。
func TestNextPlanRetryChannel_CooldownDemoted(t *testing.T) {
	db := setupDailyTierTestDB(t)
	enableChannelCache(t)
	idA := seedPlanRetryChannel(t, db, "pr-cool-a", common.ChannelStatusEnabled)
	idB := seedPlanRetryChannel(t, db, "pr-cool-b", common.ChannelStatusEnabled)
	idC := seedPlanRetryChannel(t, db, "pr-cool-c", common.ChannelStatusEnabled)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	plan := &GatewayPlan{Candidates: []*Candidate{
		{ProviderId: "pa", ChannelId: idA, ActualModel: "m1"},
		{ProviderId: "pb", ChannelId: idB, ActualModel: "m1"},
		{ProviderId: "pc", ChannelId: idC, ActualModel: "m1"},
	}}

	ForceProviderCooldown("pa")
	ForceProviderCooldown("pb")
	t.Cleanup(func() {
		ResetProviderHealth("pa")
		ResetProviderHealth("pb")
	})

	got, ok := NextPlanRetryChannel(c, plan, 0, nil)
	require.True(t, ok)
	assert.Equal(t, idC, got.ChannelId, "冷却 provider 被降级：健康的候选优先")

	// 剩余健康候选也进冷却后，第一个其余条件可用的候选作为保底返回。
	ForceProviderCooldown("pc")
	t.Cleanup(func() { ResetProviderHealth("pc") })
	got, ok = NextPlanRetryChannel(c, plan, 0, nil)
	require.True(t, ok)
	assert.Equal(t, idA, got.ChannelId, "全部冷却时返回第一个可用的保底候选")
}

// TestNextPlanRetryChannel_SkipsDailyMaxCapped 保护硬顶契约：daily_token_max
// 是管理员约束而非失败信号（与冷却相反），触顶的 provider 不得再收到重试
// 尝试。构造方式与 chain_failover_test 的同类测试一致。
func TestNextPlanRetryChannel_SkipsDailyMaxCapped(t *testing.T) {
	resetDailyTierState(t)
	setupDailyTierTestDB(t)
	// 渠道解析走 DB（GetChannelById），避免内存渠道缓存与每日用量种子脱节。
	prevCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = false
	t.Cleanup(func() { common.MemoryCacheEnabled = prevCache })
	prevCfg := GetConfig()
	t.Cleanup(func() { SetConfig(prevCfg) })
	SetConfig(&GatewayYaml{Providers: map[string]*Provider{
		"capped": {Name: "ch-pr-cap", Enabled: true, DailyTokenMax: 1}, // 1W = 10000 tokens
		"open":   {Name: "ch-pr-open", Enabled: true},
	}})
	headId := seedDailyTierChannel(t, "ch-pr-cap", 9999)
	openId := seedDailyTierChannel(t, "ch-pr-open", 0)

	c := &gin.Context{}
	plan := &GatewayPlan{Candidates: []*Candidate{
		{ProviderId: "capped", ChannelId: headId, ActualModel: "m1"},
		{ProviderId: "open", ChannelId: openId, ActualModel: "m1"},
	}}

	got, ok := NextPlanRetryChannel(c, plan, 0, nil)
	require.True(t, ok)
	assert.Equal(t, "capped", got.ProviderId, "未触顶时硬顶 provider 是正常候选")

	// 用量越过硬顶：该 provider 不得再收到重试尝试。
	RecordChannelDailyUsage(headId, 1)
	got, ok = NextPlanRetryChannel(c, plan, 0, nil)
	require.True(t, ok)
	assert.Equal(t, "open", got.ProviderId, "daily_token_max 触顶的 provider 被跳过")
}

// TestNextPlanRetryChannel_ChainRejected 保护范围：链式请求（tier 或有序
// 派发链）继续走 NextChainCandidate 语义，本函数直接拒绝。
func TestNextPlanRetryChannel_ChainRejected(t *testing.T) {
	c := &gin.Context{}
	cands := []*Candidate{{ProviderId: "pa", ChannelId: 10, ActualModel: "m1"}}
	tier := &GatewayPlan{TierRequest: "auto_mid", Candidates: cands}
	_, ok := NextPlanRetryChannel(c, tier, 10, nil)
	assert.False(t, ok, "tier 请求保留 NextChainCandidate 语义")

	chain := &GatewayPlan{ChainRequest: "chainA", Candidates: cands}
	_, ok = NextPlanRetryChannel(c, chain, 10, nil)
	assert.False(t, ok, "有序派发链保留 NextChainCandidate 语义")
}

// TestNextPlanRetryChannel_SkipsUnusableChannels 保护渠道可用性过滤：
// disabled / 不在渠道缓存里的候选被跳过，ChannelId<=0 的占位候选同样跳过。
func TestNextPlanRetryChannel_SkipsUnusableChannels(t *testing.T) {
	db := setupDailyTierTestDB(t)
	enableChannelCache(t)
	idDisabled := seedPlanRetryChannel(t, db, "pr-off", common.ChannelStatusManuallyDisabled)
	idLive := seedPlanRetryChannel(t, db, "pr-live", common.ChannelStatusEnabled)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	plan := &GatewayPlan{Candidates: []*Candidate{
		{ProviderId: "p0", ChannelId: 0, ActualModel: "m1"},
		{ProviderId: "p1", ChannelId: idDisabled, ActualModel: "m1"},
		{ProviderId: "p2", ChannelId: 999999, ActualModel: "m1"},
		{ProviderId: "p3", ChannelId: idLive, ActualModel: "m1"},
	}}

	got, ok := NextPlanRetryChannel(c, plan, 0, nil)
	require.True(t, ok)
	assert.Equal(t, idLive, got.ChannelId, "无渠道、disabled、缓存缺失的候选全部跳过")
}
