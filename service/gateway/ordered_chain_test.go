package gateway

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// orderedChainConfig 复刻生产形态：auto-free 列表 [qwen3.8-flash, hw_glm-5.3]，
// 其中 deveco 的 provider order 比 qoder 更靠前——若只按 provider order
// 排序，hw_glm-5.3 会抢在 qwen3.8-flash 前面。
func orderedChainConfig() *GatewayYaml {
	cfg := twoProviderConfig()
	cfg.LLMGateway["default"].Routing.ModelCapabilities = map[string][]string{
		"free": {"qwen3.8-flash", "hw_glm-5.3"},
	}
	// 只保留列表内的两个 provider，free tag 兜底才不会混入基础配置的 free 模型。
	cfg.Providers = map[string]*Provider{
		"deveco": {
			Name: "deveco", URL: "u4", Key: "k4", Order: 0, Enabled: true,
			Models: []*ModelGroup{
				{Name: "free", Model: "hw_glm-5.3", Order: 1, Enabled: true, Tags: []string{"free"}},
			},
		},
		"qoder": {
			Name: "qoder", URL: "u5", Key: "k5", Order: 3, Enabled: true,
			Models: []*ModelGroup{
				{Name: "free", Model: "qwen3.8-flash", Order: 1, Enabled: true, Tags: []string{"free"}},
			},
		},
	}
	return cfg
}

// TestBuildCandidates_AutoFreeHonorsListOrder 保护有序列表优先级：
// auto-free 的候选必须按 modelCapabilities.free 配置顺序排列，
// 而不是被 provider order 打乱。
func TestBuildCandidates_AutoFreeHonorsListOrder(t *testing.T) {
	setTestConfig(t, orderedChainConfig())
	prof := ResolveEffectiveProfile("default", "", "", "")

	cands := BuildCandidates(prof, "auto-free", nil)
	require.Len(t, cands, 2)
	assert.Equal(t, "qwen3.8-flash", cands[0].ActualModel, "列表第一条必须优先，即使其 provider order 更大")
	assert.Equal(t, "hw_glm-5.3", cands[1].ActualModel)
	assert.True(t, cands[0].OrderedChain, "链头是链成员")
	assert.True(t, cands[1].OrderedChain, "后备模型同样是链成员，链头失败后可被 failover 选中")
	assert.Equal(t, 0, cands[0].GateRank)
	assert.Equal(t, 1, cands[1].GateRank)
}

// TestBuildCandidates_OrderedListSurvivesDailyTier 保护层间优先级：
// 日常 tier 调度只能在同一列表位次内重排，不能把后备模型顶到链头前面。
func TestBuildCandidates_OrderedListSurvivesDailyTier(t *testing.T) {
	setTestConfig(t, orderedChainConfig())
	prof := ResolveEffectiveProfile("default", "", "", "")

	out, allBroken := ApplyDailyTierScheduling(BuildCandidates(prof, "auto-free", nil))
	require.False(t, allBroken)
	require.Len(t, out, 2)
	assert.Equal(t, "qwen3.8-flash", out[0].ActualModel, "tier 重排不得越过有序列表位次")
	assert.Equal(t, "hw_glm-5.3", out[1].ActualModel)
}

// TestBuildCandidates_TierEnabledKeepsListedAheadOfUnlisted 保护生产形态：
// 开启 daily_token_tiers 且列表内外模型混排时，列表外靠 tag 兜底进来的模型
// 绝不能因为 tier 更低就抢到列表模型前面（比较器方向写反时的回归）。
func TestBuildCandidates_TierEnabledKeepsListedAheadOfUnlisted(t *testing.T) {
	resetDailyTierState(t)
	setupDailyTierTestDB(t)
	cfg := orderedChainConfig()
	cfg.DailyTokenTiers = []float64{5000, 10000}
	// 列表外的 free tag 兜底模型，provider order 最靠前、tier 最低。
	cfg.Providers["fallback"] = &Provider{
		Name: "fallback", URL: "u6", Key: "k6", Order: -1, Enabled: true,
		Models: []*ModelGroup{
			{Name: "free", Model: "tag-only-free", Order: 1, Enabled: true, Tags: []string{"free"}},
		},
	}
	setTestConfig(t, cfg)
	prof := ResolveEffectiveProfile("default", "", "", "")

	seedDailyTierChannel(t, "qoder", 5000*10000) // 链头 tier 1
	seedDailyTierChannel(t, "deveco", 0)         // tier 0
	seedDailyTierChannel(t, "fallback", 0)       // tier 0

	cands := BuildCandidates(prof, "auto-free", nil)
	require.Len(t, cands, 3)
	require.Equal(t, "qwen3.8-flash", cands[0].ActualModel, "sanity: sortCandidates 已把链头排第一")
	require.Equal(t, -1, cands[2].GateRank, "sanity: tag 兜底模型在列表外")

	out, allBroken := ApplyDailyTierScheduling(cands)
	require.False(t, allBroken)
	require.Len(t, out, 3)
	assert.Equal(t, "qwen3.8-flash", out[0].ActualModel, "链头 tier 更高也必须留在第一位")
	assert.Equal(t, "hw_glm-5.3", out[1].ActualModel)
	assert.Equal(t, "tag-only-free", out[2].ActualModel, "列表外兜底模型必须排在所有列表模型之后")
	assert.Equal(t, 1, out[0].DailyTier)
	assert.Equal(t, 0, out[2].DailyTier)
}

// TestBuildCandidates_TierReordersInsideOneListRank 保护两层规则能叠加：
// 同一列表位次、同一 provider order 内部仍按 tier 升序重排（列表优先级与
// tier 调度不互相吞掉），但 provider order 不同的候选不被 tier 重排。
func TestBuildCandidates_TierReordersInsideOneListRank(t *testing.T) {
	resetDailyTierState(t)
	setupDailyTierTestDB(t)
	cfg := orderedChainConfig()
	cfg.DailyTokenTiers = []float64{5000, 10000}
	// 第二个 provider 也提供链头模型（同列表位次），provider order 相同。
	cfg.Providers["qoder2"] = &Provider{
		Name: "qoder2", URL: "u7", Key: "k7", Order: 3, Enabled: true,
		Models: []*ModelGroup{
			{Name: "free", Model: "qwen3.8-flash", Order: 1, Enabled: true, Tags: []string{"free"}},
		},
	}
	setTestConfig(t, cfg)
	prof := ResolveEffectiveProfile("default", "", "", "")

	seedDailyTierChannel(t, "qoder", 5000*10000) // tier 1
	seedDailyTierChannel(t, "qoder2", 0)         // tier 0
	seedDailyTierChannel(t, "deveco", 0)         // tier 0

	out, allBroken := ApplyDailyTierScheduling(BuildCandidates(prof, "auto-free", nil))
	require.False(t, allBroken)
	require.Len(t, out, 3)
	assert.Equal(t, "qoder2", out[0].ProviderId, "同列表位次同 order 内 tier 低者靠前")
	assert.Equal(t, "qoder", out[1].ProviderId)
	assert.Equal(t, "deveco", out[2].ProviderId, "下一列表位次仍排在其后")
}

// TestBuildCandidates_OrderedListTimeWindowHead 保护时间窗头选择：
// 窗命中的条目成为链头，其余条目仍按配置顺序排在后面。
func TestBuildCandidates_OrderedListTimeWindowHead(t *testing.T) {
	cfg := orderedChainConfig()
	cfg.LLMGateway["default"].Routing.ModelCapabilities = map[string][]string{
		"free": {"qwen3.8-flash", "[01-07]hw_glm-5.3"},
	}
	setTestConfig(t, cfg)
	prof := ResolveEffectiveProfile("default", "", "", "")

	setHour(t, 3)
	cands := BuildCandidates(prof, "auto-free", nil)
	require.Len(t, cands, 2)
	assert.Equal(t, "hw_glm-5.3", cands[0].ActualModel, "窗内小时由窗模型领跑")
	assert.True(t, cands[0].OrderedChain)
	assert.Equal(t, "qwen3.8-flash", cands[1].ActualModel)
	assert.Equal(t, 1, cands[1].GateRank)

	setHour(t, 12)
	cands = BuildCandidates(prof, "auto-free", nil)
	require.Len(t, cands, 2)
	assert.Equal(t, "qwen3.8-flash", cands[0].ActualModel, "窗外小时回落到配置顺序第一条")
}

func chainCand(providerId string, channelId int, model string, inChain bool) *Candidate {
	rank := -1
	if inChain {
		rank = 0
	}
	return &Candidate{
		ProviderId:   providerId,
		ChannelId:    channelId,
		ActualModel:  model,
		GateRank:     rank,
		OrderedChain: inChain,
	}
}

// TestNextChainCandidate_FailsOverToListTail 保护链式 failover：链头失败后
// 必须能切到列表后面的模型（跨 provider），且已尝试的身份不再派发。
func TestNextChainCandidate_FailsOverToListTail(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	head := chainCand("deveco", 10, "qwen3.8-flash", true)
	tail := chainCand("qoder", 11, "hw_glm-5.3", true)
	tail.GateRank = 1
	plan := &GatewayPlan{
		ChainRequest: "qwen3.8-flash",
		Candidates:   []*Candidate{head, tail},
	}

	RecordUsedModel(c, head)
	got, ok := NextChainCandidate(c, plan, 10)
	require.True(t, ok, "链头失败后必须切到链尾")
	assert.Equal(t, "hw_glm-5.3", got.ActualModel)
	assert.Equal(t, 11, got.ChannelId)

	RecordUsedModel(c, got)
	_, ok = NextChainCandidate(c, plan, 11)
	assert.False(t, ok, "整条链尝试完毕后报告链耗尽")
}

// TestOrderedDispatchModel_PicksChainHead 保护链头识别：链头是 GateRank 0
// 的成员，不依赖候选切片里谁排在第一位。
func TestOrderedDispatchModel_PicksChainHead(t *testing.T) {
	head := chainCand("deveco", 10, "qwen3.8-flash", true)
	tail := chainCand("qoder", 11, "hw_glm-5.3", true)
	tail.GateRank = 1
	unlisted := chainCand("other", 12, "exact-model", false)

	assert.Equal(t, "qwen3.8-flash", orderedDispatchModel([]*Candidate{unlisted, tail, head}))
	assert.Equal(t, "", orderedDispatchModel([]*Candidate{unlisted}))
}

// TestNextChainCandidate_DedupesSameProviderModels 保护同 provider 多模型
// 去重：同一 provider 的多个模型共用 channel，channel id 相同也要按
// provider+model 身份区分，已尝试的模型绝不再次派发。
func TestNextChainCandidate_DedupesSameProviderModels(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	plan := &GatewayPlan{
		ChainRequest: "qwen3.8-flash",
		Candidates: []*Candidate{
			chainCand("qoder", 7, "qwen3.8-flash", true),
			chainCand("qoder", 7, "qwen3.5-flash", true),
			chainCand("deveco", 3, "hw_glm-5.3", false), // 非链成员：不得被选中
		},
	}

	RecordUsedModel(c, plan.Candidates[0])
	got, ok := NextChainCandidate(c, plan, 7)
	require.True(t, ok)
	assert.Equal(t, "qwen3.5-flash", got.ActualModel, "同 provider 同 channel 的下一个模型仍可切换")

	RecordUsedModel(c, got)
	_, ok = NextChainCandidate(c, plan, 7)
	assert.False(t, ok, "只剩非链成员时必须报告链耗尽")
}

// TestPlanForOrderedChainSetsChainRequest 保护中间件计划形态：
// 有序列表请求生成 ChainRequest 且链头候选被记录为已尝试。
func TestPlanForOrderedChainSetsChainRequest(t *testing.T) {
	setupDailyTierTestDB(t)
	tierMiddlewareEnv(t)
	setTestConfig(t, orderedChainConfig())
	seedTierChannel(t, "qoder")
	seedTierChannel(t, "deveco")
	ClearAffinityBindings()
	t.Cleanup(ClearAffinityBindings)

	w, reached, plan, _ := tierMiddlewareRequest(t, `{"model":"auto-free","messages":[]}`, nil)
	require.True(t, reached)
	require.Equal(t, 200, w.Code)
	require.NotNil(t, plan)
	assert.Equal(t, "", plan.TierRequest)
	assert.Equal(t, "qwen3.8-flash", plan.ChainRequest, "有序列表请求必须携带链头用于跨模型 failover")
	require.NotEmpty(t, plan.Candidates)
	assert.Equal(t, "qwen3.8-flash", plan.Candidates[0].ActualModel)
	assert.True(t, IsModelChainRequest(plan))
}

// TestMatchMappingChain_ListOrderAndWindow 保护 model_name_mapping 链：
// 首个匹配规则展开为时间窗头 + 裸条目按配置顺序；时间窗约束整条链
// （带窗条目窗外不入链，全带窗不命中时链空、规则不匹配）。
func TestMatchMappingChain_ListOrderAndWindow(t *testing.T) {
	rules := []string{"auto-mini: [01-07]qwen3.8-flash,hw_glm-5.3"}

	setHour(t, 3)
	chain, ok := matchMappingChain(rules, "auto-mini")
	require.True(t, ok)
	assert.Equal(t, []string{"qwen3.8-flash", "hw_glm-5.3"}, chain)

	// 窗外：带窗条目被排除，链 = 裸条目（hw_glm-5.3 是唯一裸条目）
	setHour(t, 12)
	chain, ok = matchMappingChain(rules, "auto-mini")
	require.True(t, ok)
	assert.Equal(t, []string{"hw_glm-5.3"}, chain, "窗外小时链只含裸条目，窗模型不入链")

	// 窗命中优先于裸条目：窗模型领跑，裸条目作为后备。
	setHour(t, 3)
	chain, ok = matchMappingChain([]string{"auto-mini: [01-07]qwen3.8-flash,hw_glm-5.3"}, "auto-mini")
	require.True(t, ok)
	assert.Equal(t, []string{"qwen3.8-flash", "hw_glm-5.3"}, chain)

	chain, ok = matchMappingChain([]string{"auto-mini: hw_glm-5.3"}, "auto-mini")
	require.True(t, ok)
	assert.Equal(t, []string{"hw_glm-5.3"}, chain)

	// 全带窗不命中：链空 → 规则不匹配（请求不改写、不回落）
	setHour(t, 12)
	chain, ok = matchMappingChain([]string{"auto-mini: [01-07]qwen3.8-flash"}, "auto-mini")
	require.False(t, ok, "全带窗不命中时不得产生链")
	assert.Empty(t, chain)
}
