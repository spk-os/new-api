package gateway

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTimeWindowChain_ExcludesOutOfWindowModels 保护新语义：时间窗严格约束
// 整条 failover 链，不只链首。带窗条目在窗外小时被完全排除——不得承接
// 负载；链只由窗内命中条目 + 裸条目（配置顺序）构成。全部带窗且全不
// 命中 → 链空 → 请求直接失败，不回落任何模型。
//
// 生产触发场景：agent-tester:[01-07]hy4-preview,qwen3.8-flash,hw_glm-5.3,
// glm-5.3-flash 在 9 点 qwen3.8-flash 失败后 failover 到 hy4-preview
// （窗外带窗模型），而管理员意图是时间窗外的负载只允许落在裸条目上。
func TestTimeWindowChain_ExcludesOutOfWindowModels(t *testing.T) {
	rules := []string{
		"agent-tester:[01-07]hy4-preview,qwen3.8-flash,hw_glm-5.3,glm-5.3-flash",
	}

	// 窗内（3 点）：链 = 窗模型领跑 + 其余按配置顺序（hy4-preview,qwen,hw_glm,glm-flash）
	setHour(t, 3)
	chain, ok := matchMappingChain(rules, "agent-tester")
	require.True(t, ok)
	assert.Equal(t, []string{"hy4-preview", "qwen3.8-flash", "hw_glm-5.3", "glm-5.3-flash"}, chain)

	// 窗外（9 点）：hy4-preview 被时间窗排除，链只剩裸条目
	setHour(t, 9)
	chain, ok = matchMappingChain(rules, "agent-tester")
	require.True(t, ok)
	assert.Equal(t, []string{"qwen3.8-flash", "hw_glm-5.3", "glm-5.3-flash"}, chain,
		"窗外小时不得负载到带窗模型，链只含裸条目")

	// 窗外边界（8 点仍在 [01-07] 外）：同上
	setHour(t, 8)
	chain, ok = matchMappingChain(rules, "agent-tester")
	require.True(t, ok)
	assert.Equal(t, []string{"qwen3.8-flash", "hw_glm-5.3", "glm-5.3-flash"}, chain)
}

// TestTimeWindowChain_AllWindowedNoHitEmptyChain 保护"全带窗且全不命中 →
// 链空 → 请求失败"：matchMappingChain 报告无匹配，中间件不改写 body，
// 请求按原名走原有路径（找不到渠道即失败），绝不回落到窗模型。
func TestTimeWindowChain_AllWindowedNoHitEmptyChain(t *testing.T) {
	rules := []string{"agent-reviewer:[01-07]hy4-preview,[18-08][12-14]deepseek-v4.1-flash"}

	// 9~11、15~17 点两窗均不命中且无裸条目 → 无链、无改写
	for _, h := range []int{9, 10, 11, 15, 16, 17} {
		setHour(t, h)
		chain, ok := matchMappingChain(rules, "agent-reviewer")
		assert.False(t, ok, "hour=%d 全带窗不命中不得产生链", h)
		assert.Empty(t, chain, "hour=%d 链必须为空", h)
	}

	// 窗命中：命中的窗条目入链。注意 [18-08] 跨午夜窗覆盖 0~8 点，4 点
	// 时两窗条目同时命中（[01-07] 与 [18-08]），链含两者、配置顺序在前者
	// 领跑——这正是 setHour 用 4 点会撞上跨午夜窗的原因。
	setHour(t, 4)
	chain, ok := matchMappingChain(rules, "agent-reviewer")
	require.True(t, ok)
	assert.Equal(t, []string{"hy4-preview", "deepseek-v4.1-flash"}, chain,
		"4 点 [01-07] 与 [18-08] 两窗同时命中，配置顺序 hy4-preview 领跑")

	// 12 点：[12-14] 命中（[18-08] 不含 12 点）
	setHour(t, 12)
	chain, ok = matchMappingChain(rules, "agent-reviewer")
	require.True(t, ok)
	assert.Equal(t, []string{"deepseek-v4.1-flash"}, chain,
		"12 点仅 [12-14] 命中")

	// 20 点：[18-08] 命中（[01-07] 不含 20 点）
	setHour(t, 20)
	chain, ok = matchMappingChain(rules, "agent-reviewer")
	require.True(t, ok)
	assert.Equal(t, []string{"deepseek-v4.1-flash"}, chain,
		"20 点仅 [18-08] 跨午夜窗命中")
}

// TestTimeWindowChain_WindowHitKeepsBareFallback 保护窗内行为不变：窗模型
// 领跑，裸条目按配置顺序跟随（failover 目标），供既有语义回归。
func TestTimeWindowChain_WindowHitKeepsBareFallback(t *testing.T) {
	rules := []string{"auto-mini: [01-07]qwen3.8-flash,hw_glm-5.3"}

	setHour(t, 3)
	chain, ok := matchMappingChain(rules, "auto-mini")
	require.True(t, ok)
	assert.Equal(t, []string{"qwen3.8-flash", "hw_glm-5.3"}, chain)

	// 窗外：唯一带窗条目被排除，链 = 裸条目
	setHour(t, 12)
	chain, ok = matchMappingChain(rules, "auto-mini")
	require.True(t, ok)
	assert.Equal(t, []string{"hw_glm-5.3"}, chain)
}

// TestTimeWindowChain_InsideWindowChainIncludesOnlyActiveWindowModels 保护
// 多窗共存时窗内链的构成：命中的窗条目领跑，其余【带窗但不命中】的条目
// 同样排除（它们有自己的窗口时间），裸条目作为 failover 保留。
func TestTimeWindowChain_InsideWindowChainIncludesOnlyActiveWindowModels(t *testing.T) {
	rules := []string{"agent-x:[01-07]night-model,[09-23]day-model,always-model"}

	setHour(t, 3) // night 窗命中
	chain, ok := matchMappingChain(rules, "agent-x")
	require.True(t, ok)
	assert.Equal(t, []string{"night-model", "always-model"}, chain,
		"窗内链 = 命中窗条目 + 裸条目；不命中的 day-model 不得入链")

	setHour(t, 12) // day 窗命中
	chain, ok = matchMappingChain(rules, "agent-x")
	require.True(t, ok)
	assert.Equal(t, []string{"day-model", "always-model"}, chain)
}

// TestCapabilityChain_ExcludesOutOfWindowModels 保护 auto/auto-free/
// auto-<capability> 的 capability 列表同语义：带窗条目窗外不承接负载。
// matchCapabilityEntry 窗外不再匹配窗模型（旧语义把它当兜底匹配）。
func TestCapabilityChain_ExcludesOutOfWindowModels(t *testing.T) {
	list := []string{"[01-07]hy4-preview", "hy3"}

	setHour(t, 3)
	assert.True(t, matchCapabilityEntry(list, "hy4-preview", timeWindowNowFunc()), "窗内窗模型匹配")
	assert.True(t, matchCapabilityEntry(list, "hy3", timeWindowNowFunc()), "裸条目始终匹配")

	setHour(t, 12)
	assert.False(t, matchCapabilityEntry(list, "hy4-preview", timeWindowNowFunc()),
		"窗外窗模型不得匹配（不承接负载）")
	assert.True(t, matchCapabilityEntry(list, "hy3", timeWindowNowFunc()))

	// 全带窗列表不命中 → 无匹配（链空）
	allWindowed := []string{"[18-08][12-14]deepseek-v4.1-flash"}
	setHour(t, 16)
	assert.False(t, matchCapabilityEntry(allWindowed, "deepseek-v4.1-flash", timeWindowNowFunc()),
		"全带窗不命中时不得兜底匹配第一条")
}

// TestBuildCandidates_AutoWindowedChainBareOnly 保护端到端：窗外小时
// auto/auto-<capability> 请求的候选只含裸条目模型，窗模型不产生候选。
func TestBuildCandidates_AutoWindowedChainBareOnly(t *testing.T) {
	cfg := twoProviderConfig()
	cfg.LLMGateway["default"].Routing.ModelCapabilities = map[string][]string{
		"document": {"[01-07]hy4-preview", "hy3"},
	}
	cfg.Providers["zen"].Models = []*ModelGroup{
		{Name: "free", Model: "hy4-preview", Order: 1, Enabled: true},
	}
	cfg.Providers["ali"].Models = []*ModelGroup{
		{Name: "coder", Model: "hy3", Order: 1, Enabled: true},
	}
	setTestConfig(t, cfg)
	prof := ResolveEffectiveProfile("default", "", "", "")

	// 窗外（12 点）：候选只有裸条目 hy3 —— hy4-preview 不得入链
	setHour(t, 12)
	cands := BuildCandidates(prof, "auto-document", nil)
	require.NotEmpty(t, cands)
	for _, cand := range cands {
		assert.NotEqual(t, "hy4-preview", cand.ActualModel,
			"窗外小时窗模型不得成为候选")
	}
	assert.Equal(t, "hy3", cands[0].ActualModel)

	// 窗内（3 点）：窗模型领跑，裸条目兜底
	setHour(t, 3)
	cands = BuildCandidates(prof, "auto-document", nil)
	require.NotEmpty(t, cands)
	assert.Equal(t, "hy4-preview", cands[0].ActualModel)
}
