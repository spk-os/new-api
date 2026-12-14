package gateway

// 探针发射（launchProviderProbe，C 修复）四分支测试 + 并发闸测试。
//
// DEF-1 定向复验：探针成功→pending 清除 + SetSessionAvoid 生效；失败→真冷却
// 且不建会话绑定；超时→真冷却且不建绑定；hook nil→失败冷却。迟到结果（epoch
// 不匹配）丢弃且不建绑定。并发闸占满（probeSem=4）时立即按失败冷却。
//
// launchProviderProbe 走 gopool.Go 异步执行，测试用 require.Eventually 轮询
// 状态变化（上限 2s），不做死等 sleep。

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProbe_SuccessClearsPendingAndBindsSession DEF-1 分支一：探针成功 →
// pending 清除 + Epoch++ + 会话负向绑定生效（IsSessionAvoided=true）。
func TestProbe_SuccessClearsPendingAndBindsSession(t *testing.T) {
	setupProbeGateState(t)
	t.Cleanup(func() { ChannelProbeFunc = nil })

	c := ginContextWithSessionAndPlan("sess-probe-ok", &GatewayPlan{Candidates: []*Candidate{
		{ChannelId: 42, ProviderId: "probe-ok", ActualModel: "m1"},
	}})
	ChannelProbeFunc = func(ctx context.Context, channelId int, model string) error {
		return nil // 渠道健康
	}

	RecordProviderFailureForChannel(c, 42, 500)
	RecordProviderFailureForChannel(c, 42, 500)
	RecordProviderFailureForChannel(c, 42, 500)

	h := GetProviderHealth("probe-ok")
	require.NotNil(t, h)
	require.True(t, h.ProbePending, "前置：第三次失败进入 pending 探针态")
	epoch := h.Epoch

	require.Eventually(t, func() bool {
		hh := GetProviderHealth("probe-ok")
		return hh != nil && !hh.ProbePending
	}, 2*time.Second, 10*time.Millisecond, "探针成功必须清除 pending")

	h = GetProviderHealth("probe-ok")
	require.NotNil(t, h)
	assert.Greater(t, h.Epoch, epoch, "成功 resolve bump epoch")
	assert.True(t, h.CooldownUntil.IsZero(), "探针成功后不进冷却")
	assert.False(t, IsProviderInCooldown("probe-ok"))
	assert.True(t, IsSessionAvoided("sess-probe-ok", "probe-ok", "m1"),
		"渠道健康、会话有问题 → 会话负向绑定该 provider+model")
}

// TestProbe_FailureCoolsWithoutSessionBinding DEF-1 分支二：探针失败 → 转真
// 冷却 + 不建会话绑定（IsSessionAvoided=false）。
func TestProbe_FailureCoolsWithoutSessionBinding(t *testing.T) {
	setupProbeGateState(t)
	t.Cleanup(func() { ChannelProbeFunc = nil })

	c := ginContextWithSessionAndPlan("sess-probe-fail", &GatewayPlan{Candidates: []*Candidate{
		{ChannelId: 42, ProviderId: "probe-fail", ActualModel: "m1"},
	}})
	ChannelProbeFunc = func(ctx context.Context, channelId int, model string) error {
		return assert.AnError
	}

	for range 3 {
		RecordProviderFailureForChannel(c, 42, 500)
	}

	require.Eventually(t, func() bool {
		h := GetProviderHealth("probe-fail")
		return h != nil && !h.ProbePending && !h.CooldownUntil.IsZero()
	}, 2*time.Second, 10*time.Millisecond, "探针失败必须转真冷却")

	assert.True(t, IsProviderInCooldown("probe-fail"))
	assert.False(t, IsSessionAvoided("sess-probe-fail", "probe-fail", "m1"),
		"渠道本身不健康 → 不建会话绑定")
}

// TestProbe_TimeoutCoolsWithoutSessionBinding DEF-1 分支三：探针超时（hook
// 阻塞超过 ProbeTimeoutSec=1）→ 真冷却且不建绑定。
func TestProbe_TimeoutCoolsWithoutSessionBinding(t *testing.T) {
	setupProbeGateState(t)
	t.Cleanup(func() { ChannelProbeFunc = nil })

	enabled := true
	SetConfig(&GatewayYaml{
		LLMGateway: map[string]*StrategyGroup{
			"default": {LLMCommon: &LLMCommon{ProviderRetry: &ProviderRetry{
				Provider: &ProviderSwitch{ProbeOnCooldown: &enabled, ProbeTimeoutSec: 1},
			}}},
		},
	})

	release := make(chan struct{})
	c := ginContextWithSessionAndPlan("sess-probe-timeout", &GatewayPlan{Candidates: []*Candidate{
		{ChannelId: 42, ProviderId: "probe-timeout", ActualModel: "m1"},
	}})
	ChannelProbeFunc = func(ctx context.Context, channelId int, model string) error {
		<-release // 阻塞直到测试放行，超过 1s 探针超时
		return nil
	}
	t.Cleanup(func() { close(release) })

	for range 3 {
		RecordProviderFailureForChannel(c, 42, 500)
	}

	require.Eventually(t, func() bool {
		h := GetProviderHealth("probe-timeout")
		return h != nil && !h.ProbePending && !h.CooldownUntil.IsZero()
	}, 4*time.Second, 20*time.Millisecond, "探针超时必须转真冷却（timeout=1s，轮询上限 4s）")

	assert.True(t, IsProviderInCooldown("probe-timeout"))
	assert.False(t, IsSessionAvoided("sess-probe-timeout", "probe-timeout", "m1"),
		"超时分支不建会话绑定")
}

// TestProbe_NilHookTreatedAsFailure DEF-1 分支四：ChannelProbeFunc 为 nil →
// 按失败处理，转真冷却。
func TestProbe_NilHookTreatedAsFailure(t *testing.T) {
	setupProbeGateState(t)
	ChannelProbeFunc = nil

	c := ginContextWithSessionAndPlan("sess-probe-nilhook", &GatewayPlan{Candidates: []*Candidate{
		{ChannelId: 42, ProviderId: "probe-nilhook", ActualModel: "m1"},
	}})
	for range 3 {
		RecordProviderFailureForChannel(c, 42, 500)
	}

	require.Eventually(t, func() bool {
		h := GetProviderHealth("probe-nilhook")
		return h != nil && !h.ProbePending && !h.CooldownUntil.IsZero()
	}, 2*time.Second, 10*time.Millisecond, "hook 未接线必须按探针失败冷却")

	assert.True(t, IsProviderInCooldown("probe-nilhook"))
}

// TestProbe_LateResultDiscardedNoBinding 迟到结果丢弃：探针在飞时状态被
// reset（epoch 递增），之后到达的成功结果必须被丢弃，且不建会话绑定。
func TestProbe_LateResultDiscardedNoBinding(t *testing.T) {
	setupProbeGateState(t)
	t.Cleanup(func() { ChannelProbeFunc = nil })

	release := make(chan struct{})
	c := ginContextWithSessionAndPlan("sess-probe-late", &GatewayPlan{Candidates: []*Candidate{
		{ChannelId: 42, ProviderId: "probe-late", ActualModel: "m1"},
	}})
	ChannelProbeFunc = func(ctx context.Context, channelId int, model string) error {
		<-release
		return nil
	}

	for range 3 {
		RecordProviderFailureForChannel(c, 42, 500)
	}
	h := GetProviderHealth("probe-late")
	require.NotNil(t, h)
	require.True(t, h.ProbePending, "前置：探针 pending 中（hook 阻塞）")

	// 状态被 reset：epoch 递增，pending 清除；随后放行在飞 hook。
	ResetProviderHealth("probe-late")
	close(release)

	// 给在飞结果到达的时间：必须不改变 reset 后的状态、不建绑定。
	time.Sleep(200 * time.Millisecond)
	h = GetProviderHealth("probe-late")
	require.NotNil(t, h)
	assert.False(t, h.ProbePending, "迟到成功结果不得复活 pending")
	assert.True(t, h.CooldownUntil.IsZero(), "迟到成功结果不得覆盖 reset（这里本就该无冷却）")
	assert.False(t, IsSessionAvoided("sess-probe-late", "probe-late", "m1"),
		"被丢弃的迟到结果不得建立会话绑定")
}

// TestProbe_ConcurrencyLimitFailsImmediately 并发闸：占满 probeSem（4 槽）后
// 再发射 → 立即按失败冷却（不等待槽位）。测试结束释放槽位并恢复全局并发闸。
func TestProbe_ConcurrencyLimitFailsImmediately(t *testing.T) {
	setupProbeGateState(t)
	ChannelProbeFunc = nil

	// 直接占满 4 个槽位。
	for range cap(probeSem) {
		probeSem <- struct{}{}
	}
	t.Cleanup(func() {
		for range cap(probeSem) {
			select {
			case <-probeSem:
			default:
			}
		}
	})

	c := ginContextWithSessionAndPlan("sess-probe-sem", &GatewayPlan{Candidates: []*Candidate{
		{ChannelId: 42, ProviderId: "probe-sem", ActualModel: "m1"},
	}})
	launchStart := time.Now()
	for range 3 {
		RecordProviderFailureForChannel(c, 42, 500)
	}

	require.Eventually(t, func() bool {
		h := GetProviderHealth("probe-sem")
		return h != nil && !h.ProbePending && !h.CooldownUntil.IsZero()
	}, 2*time.Second, 5*time.Millisecond, "并发闸占满时探针必须立即按失败冷却")

	assert.Less(t, time.Since(launchStart), 2*time.Second, "立即失败而非等待槽位")
	assert.True(t, IsProviderInCooldown("probe-sem"))
	assert.False(t, IsSessionAvoided("sess-probe-sem", "probe-sem", "m1"), "闸拒绝分支不建会话绑定")

	// 释放槽位，恢复全局并发闸。
	for range cap(probeSem) {
		<-probeSem
	}
}

// TestProbe_HookPanicTreatedAsFailure 探针 hook panic 不炸掉探针 goroutine：
// defer recover 把 panic 转成 error 结果，按探针失败转真冷却。
func TestProbe_HookPanicTreatedAsFailure(t *testing.T) {
	setupProbeGateState(t)
	t.Cleanup(func() { ChannelProbeFunc = nil })

	c := ginContextWithSessionAndPlan("sess-probe-panic", &GatewayPlan{Candidates: []*Candidate{
		{ChannelId: 42, ProviderId: "probe-panic", ActualModel: "m1"},
	}})
	ChannelProbeFunc = func(ctx context.Context, channelId int, model string) error {
		panic("probe hook exploded")
	}

	for range 3 {
		RecordProviderFailureForChannel(c, 42, 500)
	}

	require.Eventually(t, func() bool {
		h := GetProviderHealth("probe-panic")
		return h != nil && !h.ProbePending && !h.CooldownUntil.IsZero()
	}, 2*time.Second, 10*time.Millisecond, "hook panic 必须被 recover 并按探针失败冷却")

	assert.True(t, IsProviderInCooldown("probe-panic"))
	assert.False(t, IsSessionAvoided("sess-probe-panic", "probe-panic", "m1"), "panic 分支不建会话绑定")
}
