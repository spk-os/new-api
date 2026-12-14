package gateway

// 探针门控（C 修复）状态机与 epoch 守卫测试：
//
// 生产事故背景（2026-12-14 计划评审）：挂起 pending 探针过期后新失败直接开启
// 新一轮探针，旧 epoch 的迟到结果反而被接受（DEF-2），迟到探针结果没有
// epoch 守卫会覆盖更新过的状态（DEF-1）。本文件按 health.go 的实现钉死状态
// 机契约：阈值触发、未过期去重、真冷却零星失败不续期、过期 pending 懒转真
// 冷却 + epoch 递增使旧结果作废、Reset/Force/Resolve 后旧 epoch 结果一律丢弃。

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupProbeGateState 清空全局健康状态与时钟，测试结束恢复。
func setupProbeGateState(t *testing.T) {
	t.Helper()
	providerHealthMap = sync.Map{}
	nowFunc = time.Now
	SetConfig(nil)
	ClearSessionAvoidStore()
	t.Cleanup(func() {
		providerHealthMap = sync.Map{}
		nowFunc = time.Now
		SetConfig(nil)
	})
}

// freezeNowAt 固定时钟到 at，返回推进函数；测试结束恢复真实时钟。
func freezeNowAt(at time.Time) func(time.Duration) {
	cur := at
	nowFunc = func() time.Time { return cur }
	return func(d time.Duration) { cur = cur.Add(d) }
}

// probeGateTriggered 记录 n 次探针门控失败，返回最后一次是否触发探针与
// 触发时返回的 epoch。
func probeGateTriggered(providerId string, n int) (bool, uint64) {
	var triggered bool
	var epoch uint64
	for range n {
		triggered, epoch = RecordProviderFailureProbeGate(providerId)
	}
	return triggered, epoch
}

// TestProbeGate_ThresholdParksPending 阈值触发：3 失败进 pending（计数清零、
// PendingUntil≈now+15s（probeTimeoutSec 10+5）、IsProviderInCooldown=true、
// 返回当前 epoch）。
func TestProbeGate_ThresholdParksPending(t *testing.T) {
	setupProbeGateState(t)
	start := time.Unix(1_700_000_000, 0)
	advance := freezeNowAt(start)

	triggered, epoch := probeGateTriggered("zen", 2)
	assert.False(t, triggered, "两次失败未达阈值 3 不触发探针")
	h := GetProviderHealth("zen")
	require.NotNil(t, h)
	assert.Equal(t, 2, h.FailureCount)
	assert.False(t, h.ProbePending)

	triggered, epoch = probeGateTriggered("zen", 1)
	assert.True(t, triggered, "第三次失败触发探针")
	assert.Equal(t, uint64(0), epoch, "无状态迁移时 epoch 保持 0")

	h = GetProviderHealth("zen")
	require.NotNil(t, h)
	assert.True(t, h.ProbePending, "阈值触发后进 pending 探针态")
	assert.False(t, h.FailureCount > 0, "触发后失败计数必须清零")
	assert.Equal(t, 0, h.FailureCount)
	require.False(t, h.ProbePendingUntil.IsZero())
	assert.True(t, h.ProbePendingUntil.Sub(start) >= 15*time.Second,
		"pending 至少持续 probeTimeoutSec+5=15s，实际 %v", h.ProbePendingUntil.Sub(start))
	assert.True(t, h.ProbePendingUntil.Sub(start) <= 16*time.Second,
		"pending 不应显著超过 15s，实际 %v", h.ProbePendingUntil.Sub(start))
	assert.True(t, h.CooldownUntil.IsZero(), "pending 阶段不是真冷却")
	assert.True(t, IsProviderInCooldown("zen"), "pending 计入冷却（仍需规避/降权）")

	// 未过期 pending：新失败被去重（不触发新探针、不改变状态）。
	advance(5 * time.Second)
	dedupTriggered, dedupEpoch := RecordProviderFailureProbeGate("zen")
	assert.False(t, dedupTriggered, "未过期 pending 的新失败被去重")
	assert.Equal(t, uint64(0), dedupEpoch)
	h = GetProviderHealth("zen")
	require.NotNil(t, h)
	assert.True(t, h.ProbePending)
	assert.Equal(t, 0, h.FailureCount, "去重分支不累计计数")
	assert.True(t, h.ProbePendingUntil.Equal(start.Add(15*time.Second)), "去重分支不续期 pending")
}

// TestProbeGate_CooldownRenewalSemantics 真冷却中的续期记账：零星失败只计数
// 不续期冷却，再满阈值才续期 300s（保留条目语义）。
func TestProbeGate_CooldownRenewalSemantics(t *testing.T) {
	setupProbeGateState(t)
	start := time.Unix(1_700_000_000, 0)
	advance := freezeNowAt(start)

	// 直接构造真冷却（ForceProviderCooldown 走配额耗尽路径）。
	ForceProviderCooldown("zen")
	baseEpoch := GetProviderHealth("zen").Epoch
	require.True(t, IsProviderInCooldown("zen"))

	// 真冷却中：零星失败只计数，不触发探针也不续期冷却。
	_, epoch := RecordProviderFailureProbeGate("zen")
	assert.Equal(t, uint64(0), epoch, "冷却中失败不触发探针")
	h := GetProviderHealth("zen")
	require.NotNil(t, h)
	assert.Equal(t, 1, h.FailureCount, "冷却中失败进入续期计数")
	assert.Equal(t, start.Add(300*time.Second), h.CooldownUntil, "零星失败不续期冷却")

	// 再满阈值（2 次续 + 前 1 次 = 3）：冷却被续期到 now+300s。
	advance(100 * time.Second)
	probeGateTriggered("zen", 2)
	h = GetProviderHealth("zen")
	require.NotNil(t, h)
	assert.Equal(t, 0, h.FailureCount, "续满阈值后计数清零")
	assert.Equal(t, start.Add(100*time.Second).Add(300*time.Second), h.CooldownUntil,
		"再满阈值续期冷却到 now+300s")
	assert.Equal(t, baseEpoch, h.Epoch,
		"无 pending 的真冷却续期不 bump Epoch：转真冷却的各路径已清 pending+Epoch++，续期时无在飞探针需作废")
}

// TestProbeGate_PendingClearedByPlainThresholdPath R1-01 定向复验：pending
// 探针在飞时，连续纯阈值失败（RecordProviderFailure，429 路径）达阈值 → 设
// CooldownUntil 的同时清 pending + Epoch 递增；在飞探针的旧 epoch 成功结果
// ResolveProbeSuccess 必须 return false，新冷却不被清零。
func TestProbeGate_PendingClearedByPlainThresholdPath(t *testing.T) {
	setupProbeGateState(t)
	start := time.Unix(1_700_000_000, 0)
	freezeNowAt(start)

	triggered, epoch := probeGateTriggered("zen", 3)
	require.True(t, triggered)
	before := GetProviderHealth("zen")
	require.NotNil(t, before)
	require.True(t, before.ProbePending)

	// pending 在飞：纯阈值路径连续失败达阈值。
	for range 3 {
		RecordProviderFailure("zen")
	}
	h := GetProviderHealth("zen")
	require.NotNil(t, h)
	require.False(t, h.CooldownUntil.IsZero(), "纯阈值达阈值必须设 CooldownUntil")
	assert.False(t, h.ProbePending, "R1-01：达阈值设冷却时清除 pending，堵住 epoch 守卫漏洞")
	assert.Greater(t, h.Epoch, before.Epoch, "R1-01：清 pending 同时 Epoch 递增，在飞探针结果作废")
	require.Greater(t, h.Epoch, epoch)

	// 在飞探针的旧 epoch 成功结果必须被丢弃，冷却不被清零。
	assert.False(t, ResolveProbeSuccess("zen", epoch), "在飞探针成功结果不得复活/清零新冷却")
	h2 := GetProviderHealth("zen")
	require.NotNil(t, h2)
	require.False(t, h2.CooldownUntil.IsZero(), "被丢弃的成功结果不得清除冷却")
	assert.False(t, h2.ProbePending)
	assert.True(t, IsProviderInCooldown("zen"))
}

// TestProbeGate_ExpiredPendingConvertsToCooldown DEF-2 定向复验：过期 pending
// 遇新失败懒转真冷却 + epoch 递增；随后旧 epoch 的 ResolveProbeSuccess /
// ResolveProbeFailure 都必须 return false（迟到结果丢弃）。
func TestProbeGate_ExpiredPendingConvertsToCooldown(t *testing.T) {
	setupProbeGateState(t)
	start := time.Unix(1_700_000_000, 0)
	advance := freezeNowAt(start)

	triggered, epoch := probeGateTriggered("zen", 3)
	require.True(t, triggered)
	require.Equal(t, uint64(0), epoch)
	before := GetProviderHealth("zen")
	require.NotNil(t, before)
	require.True(t, before.ProbePending)

	// 推进到 pending 过期之后。
	advance(16 * time.Second)

	// 过期 pending 上的新失败：转真冷却，不触发新探针。
	ret, newEpoch := RecordProviderFailureProbeGate("zen")
	assert.False(t, ret, "过期 pending 的新失败转为真冷却而非再次触发探针")
	assert.Equal(t, uint64(0), newEpoch)

	h := GetProviderHealth("zen")
	require.NotNil(t, h)
	assert.False(t, h.ProbePending, "过期 pending 已清除")
	assert.True(t, h.ProbePendingUntil.IsZero())
	assert.Equal(t, 1, h.FailureCount,
		"转真冷却后走与真冷却分支相同的 countFailureLocked 续期记账：本次失败本身计数，FailureCount==1")
	require.False(t, h.CooldownUntil.IsZero())
	assert.True(t, h.CooldownUntil.Sub(start.Add(16*time.Second)) >= 300*time.Second,
		"真冷却 ≈ now+300s，实际 %v", h.CooldownUntil.Sub(start.Add(16*time.Second)))
	assert.True(t, IsProviderInCooldown("zen"))
	assert.Greater(t, h.Epoch, before.Epoch, "转冷却时 epoch 必须递增使旧探针结果作废")
	require.Greater(t, h.Epoch, epoch)

	// 旧 epoch 的迟到结果一律丢弃。
	assert.False(t, ResolveProbeSuccess("zen", epoch), "过期转换后旧 epoch 成功结果必须丢弃")
	assert.False(t, ResolveProbeFailure("zen", epoch), "过期转换后旧 epoch 失败结果必须丢弃")
	h2 := GetProviderHealth("zen")
	require.NotNil(t, h2)
	assert.True(t, h2.CooldownUntil.Equal(h.CooldownUntil), "被丢弃的结果不得改动冷却状态")
	assert.True(t, h2.Epoch == h.Epoch, "被丢弃的结果不得 bump epoch")
}

// TestProbeGate_EpochGuardResetForceResolve epoch 守卫矩阵：Reset/Force/
// Resolve 后旧 epoch 结果一律丢弃；Force 清 pending。
func TestProbeGate_EpochGuardResetForceResolve(t *testing.T) {
	setupProbeGateState(t)
	start := time.Unix(1_700_000_000, 0)
	freezeNowAt(start)

	// ResetProviderHealth：保留条目清零 + epoch++。
	probeGateTriggered("zen", 3)
	before := GetProviderHealth("zen")
	require.NotNil(t, before)
	require.True(t, before.ProbePending)
	ResetProviderHealth("zen")
	h := GetProviderHealth("zen")
	require.NotNil(t, h, "reset 保留健康条目")
	assert.False(t, h.ProbePending)
	assert.Equal(t, 0, h.FailureCount)
	assert.Greater(t, h.Epoch, before.Epoch, "reset 必须递增 epoch")
	assert.False(t, ResolveProbeSuccess("zen", before.Epoch), "reset 后旧 epoch 成功结果丢弃")
	assert.False(t, ResolveProbeFailure("zen", before.Epoch), "reset 后旧 epoch 失败结果丢弃")
	// 新 epoch 的结果同样必须因 pending 已清而被拒绝。
	assert.False(t, ResolveProbeSuccess("zen", h.Epoch), "pending 已清后任何结果都不被接受")

	// ForceProviderCooldown：清 pending + epoch++。
	ResetProviderHealth("zen")
	triggered, epoch := probeGateTriggered("zen", 3)
	require.True(t, triggered)
	ForceProviderCooldown("zen")
	h = GetProviderHealth("zen")
	require.NotNil(t, h)
	assert.False(t, h.ProbePending, "Force 清除 pending")
	require.False(t, h.CooldownUntil.IsZero())
	assert.Greater(t, h.Epoch, epoch, "Force 对 pending 至少 bump 一次 epoch")
	assert.False(t, ResolveProbeSuccess("zen", epoch), "Force 后旧 epoch 成功结果丢弃")
	assert.False(t, ResolveProbeFailure("zen", epoch), "Force 后旧 epoch 失败结果丢弃")

	// ResolveProbeSuccess：清 pending + epoch++，旧 epoch 结果丢弃。
	ResetProviderHealth("zen")
	triggered, epoch = probeGateTriggered("zen", 3)
	require.True(t, triggered)
	require.True(t, ResolveProbeSuccess("zen", epoch))
	h = GetProviderHealth("zen")
	require.NotNil(t, h)
	assert.False(t, h.ProbePending)
	assert.Greater(t, h.Epoch, epoch)
	assert.True(t, h.CooldownUntil.IsZero(), "探针成功后不进冷却")
	assert.False(t, ResolveProbeSuccess("zen", epoch), "success resolve 后旧 epoch 结果丢弃")

	// ResolveProbeFailure：转真冷却 + epoch++，旧 epoch 结果丢弃。
	ResetProviderHealth("zen")
	triggered, epoch = probeGateTriggered("zen", 3)
	require.True(t, triggered)
	require.True(t, ResolveProbeFailure("zen", epoch))
	h = GetProviderHealth("zen")
	require.NotNil(t, h)
	assert.False(t, h.ProbePending)
	require.False(t, h.CooldownUntil.IsZero())
	assert.Greater(t, h.Epoch, epoch)
	assert.False(t, ResolveProbeFailure("zen", epoch), "failure resolve 后旧 epoch 结果丢弃")

	// 不存在的 provider：Resolve 一律 false。
	assert.False(t, ResolveProbeSuccess("nonexistent-probe", 0))
	assert.False(t, ResolveProbeFailure("nonexistent-probe", 0))
}

// TestProbeGate_LazyExpiryIsProviderInCooldown 懒过期：IsProviderInCooldown 对
// 过期 pending 直接转真冷却 + epoch++（不等待下一次失败）。
func TestProbeGate_LazyExpiryIsProviderInCooldown(t *testing.T) {
	setupProbeGateState(t)
	start := time.Unix(1_700_000_000, 0)
	advance := freezeNowAt(start)

	triggered, epoch := probeGateTriggered("zen", 3)
	require.True(t, triggered)
	before := GetProviderHealth("zen")
	require.NotNil(t, before)
	require.True(t, before.ProbePending)

	advance(16 * time.Second)
	require.True(t, IsProviderInCooldown("zen"), "懒转后仍在冷却（真冷却态）")

	h := GetProviderHealth("zen")
	require.NotNil(t, h)
	assert.False(t, h.ProbePending, "懒过期转真冷却清除 pending")
	require.False(t, h.CooldownUntil.IsZero())
	assert.True(t, h.CooldownUntil.Sub(start.Add(16*time.Second)) >= 300*time.Second,
		"懒转真冷却 ≈ now+300s")
	assert.Greater(t, h.Epoch, before.Epoch, "懒转 bump epoch")
	// 旧 epoch 结果在懒转之后同样必须作废。
	assert.False(t, ResolveProbeSuccess("zen", epoch), "懒转后旧 epoch 成功结果丢弃")
	assert.False(t, ResolveProbeFailure("zen", epoch), "懒转后旧 epoch 失败结果丢弃")
}

// TestProbeGate_ConfigThresholdWindowProbeTimeout 配置生效：自定义阈值/
// 窗口/冷却时长/探针超时被 probeDefaults 与 healthDefaults 采用。
func TestProbeGate_ConfigThresholdWindowProbeTimeout(t *testing.T) {
	setupProbeGateState(t)
	start := time.Unix(1_700_000_000, 0)
	freezeNowAt(start)

	enabled := true
	SetConfig(&GatewayYaml{
		LLMGateway: map[string]*StrategyGroup{
			"default": {
				LLMCommon: &LLMCommon{
					ProviderRetry: &ProviderRetry{
						Provider: &ProviderSwitch{
							FailureThreshold: 2,
							FailureWindow:    600,
							CooldownPeriod:   120,
							// ProbeOnCooldown 显式开启；ProbeTimeoutSec=7 →
							// pending 至少 12s；SessionAvoidTTLSeconds 由
							// session_avoid_test.go 覆盖。
							ProbeOnCooldown:        &enabled,
							ProbeTimeoutSec:        7,
							SessionAvoidTTLSeconds: 300,
						},
					},
				},
			},
		},
	})

	gotEnabled, timeoutSec, avoidTTLSec := probeDefaults()
	assert.True(t, gotEnabled)
	assert.Equal(t, 7, timeoutSec)
	assert.Equal(t, 300, avoidTTLSec)

	triggered, _ := probeGateTriggered("zen", 2)
	assert.True(t, triggered, "阈值 2：第二次失败即触发探针")
	h := GetProviderHealth("zen")
	require.NotNil(t, h)
	require.True(t, h.ProbePending)
	assert.True(t, h.ProbePendingUntil.Sub(start) >= 12*time.Second,
		"ProbeTimeoutSec=7 → pending ≥ 12s，实际 %v", h.ProbePendingUntil.Sub(start))

	// 探针失败转真冷却：冷却时长取配置的 120s。
	require.True(t, ResolveProbeFailure("zen", GetProviderHealth("zen").Epoch))
	h = GetProviderHealth("zen")
	require.NotNil(t, h)
	assert.True(t, h.CooldownUntil.Sub(start) >= 120*time.Second,
		"CooldownPeriod=120 生效，实际 %v", h.CooldownUntil.Sub(start))
}
