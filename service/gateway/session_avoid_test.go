package gateway

// 会话负向绑定（sessionAvoidStore，C 修复）存储契约测试：
//
// key = sessionId+"\x00"+providerId+"\x00"+model；空 sessionId no-op；TTL 懒过期；
// model / provider 维度隔离；ClearSessionAvoid 精确删除。绑定由探针成功
// （渠道健康、会话有问题）建立，是软规避信号，由 avoid_selection_test.go 的
// 四路径软语义测试覆盖其选路效果。
//
// A 钩子（RecordProviderSuccessForChannel）也在此覆盖：成功映射到 plan 内
// provider → 健康清零 + Epoch++ + 对应会话规避清除；无 plan / 渠道不在 plan →
// no-op。

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// successCtxWithSession 构造带会话头与 plan 的最小 gin.Context。
func successCtxWithSession(sessionId string, plan *GatewayPlan) *gin.Context {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	req.Header.Set("X-Claude-Code-Session-Id", sessionId)
	c.Request = req
	if plan != nil {
		commonSetPlan(c, plan)
	}
	return c
}

// commonSetPlan 把 plan 写入上下文（constant.ContextKeyGatewayPlan）。抽成
// 帮助函数避免本文件直接依赖 common 的 SetContextKey 泛型细节。
func commonSetPlan(c *gin.Context, plan *GatewayPlan) {
	c.Set(string(constant.ContextKeyGatewayPlan), plan)
}

func TestSessionAvoid_SetIsolateAndTTL(t *testing.T) {
	ClearSessionAvoidStore()
	freezeNowAt(time.Unix(1_700_000_000, 0))
	t.Cleanup(ClearSessionAvoidStore)

	SetSessionAvoid("sess", "prov", "model-a", 5*time.Minute)
	assert.True(t, IsSessionAvoided("sess", "prov", "model-a"))

	// model 隔离：同 provider 不同 model 不互避。
	assert.False(t, IsSessionAvoided("sess", "prov", "model-b"), "同 provider 不同 model 不互避")

	// provider 隔离：同 model 不同 provider 不互避。
	SetSessionAvoid("sess", "prov2", "model-a", 5*time.Minute)
	assert.True(t, IsSessionAvoided("sess", "prov2", "model-a"))
	ClearSessionAvoid("sess", "prov2", "model-a")
	assert.False(t, IsSessionAvoided("sess", "prov2", "model-a"))

	// sessionId 隔离：别的会话不受该绑定影响。
	assert.False(t, IsSessionAvoided("sess-other", "prov", "model-a"), "其他会话不受该绑定影响")

	// 未设置的组合为 false。
	assert.False(t, IsSessionAvoided("sess", "prov", "model-x"))
	assert.False(t, IsSessionAvoided("missing", "prov", "model-a"))
}

func TestSessionAvoid_TTLExpiry(t *testing.T) {
	ClearSessionAvoidStore()
	advance := freezeNowAt(time.Unix(1_700_000_000, 0))
	t.Cleanup(ClearSessionAvoidStore)

	SetSessionAvoid("sess", "prov", "model-a", 2*time.Minute)
	assert.True(t, IsSessionAvoided("sess", "prov", "model-a"))

	// TTL 内仍被规避。
	advance(119 * time.Second)
	assert.True(t, IsSessionAvoided("sess", "prov", "model-a"))

	// TTL 过期后懒删除并返回 false。
	advance(2 * time.Second)
	assert.False(t, IsSessionAvoided("sess", "prov", "model-a"), "过期绑定懒删除后不再规避")
	// 且过期条目确实已被清理（再查一次仍 false）。
	assert.False(t, IsSessionAvoided("sess", "prov", "model-a"))
}

func TestSessionAvoid_EmptySessionIdNoOp(t *testing.T) {
	ClearSessionAvoidStore()
	freezeNowAt(time.Unix(1_700_000_000, 0))
	t.Cleanup(ClearSessionAvoidStore)

	SetSessionAvoid("", "prov", "model-a", 5*time.Minute)
	assert.False(t, IsSessionAvoided("", "prov", "model-a"), "空 sessionId 不建绑定")
	// 清理路径对空 sessionId 同样安全。
	ClearSessionAvoid("", "prov", "model-a")
}

func TestSessionAvoid_ClearRemovesExactPairOnly(t *testing.T) {
	ClearSessionAvoidStore()
	freezeNowAt(time.Unix(1_700_000_000, 0))
	t.Cleanup(ClearSessionAvoidStore)

	SetSessionAvoid("sess", "prov", "model-a", 5*time.Minute)
	SetSessionAvoid("sess", "prov", "model-b", 5*time.Minute)
	SetSessionAvoid("sess", "prov2", "model-a", 5*time.Minute)

	ClearSessionAvoid("sess", "prov", "model-a")
	assert.False(t, IsSessionAvoided("sess", "prov", "model-a"), "ClearSessionAvoid 精确删除目标对")
	assert.True(t, IsSessionAvoided("sess", "prov", "model-b"), "同 provider 其他 model 不受影响")
	assert.True(t, IsSessionAvoided("sess", "prov2", "model-a"), "其他 provider 不受影响")
}

func TestSessionAvoid_NonPositiveTTLFallsBackToDefault(t *testing.T) {
	ClearSessionAvoidStore()
	advance := freezeNowAt(time.Unix(1_700_000_000, 0))
	t.Cleanup(ClearSessionAvoidStore)

	SetSessionAvoid("sess", "prov", "model-a", 0)
	assert.True(t, IsSessionAvoided("sess", "prov", "model-a"), "ttl<=0 回落默认 300s")
	advance(299 * time.Second)
	assert.True(t, IsSessionAvoided("sess", "prov", "model-a"), "默认 TTL 300s 内仍规避")
	advance(2 * time.Second)
	assert.False(t, IsSessionAvoided("sess", "prov", "model-a"), "超过默认 300s 后过期")
}

// TestRecordProviderSuccessForChannel_ClearsHealthAndAvoid A 钩子单元契约：
// 成功映射到 plan 内 provider → 健康清零 + Epoch++ + 对应会话规避清除；
// 无 plan / 渠道不在 plan → no-op。
func TestRecordProviderSuccessForChannel_ClearsHealthAndAvoid(t *testing.T) {
	setupProbeGateState(t)
	freezeNowAt(time.Unix(1_700_000_000, 0))

	// 无 plan → no-op 不 panic。
	c := successCtxWithSession("succ-sess", nil)
	RecordProviderSuccessForChannel(c, 42)
	RecordProviderSuccessForChannel(nil, 42)

	// 带会话请求 + plan 内 provider 处于 pending 探针态 + 会话规避已建立。
	plan := &GatewayPlan{Candidates: []*Candidate{
		{ChannelId: 42, ProviderId: "succ-prov", ActualModel: "m1"},
		{ChannelId: 43, ProviderId: "succ-prov2", ActualModel: "m1"},
	}}
	c = successCtxWithSession("succ-sess", plan)

	triggered, _ := probeGateTriggered("succ-prov", 3)
	require.True(t, triggered)
	SetSessionAvoid("succ-sess", "succ-prov", "m1", 5*time.Minute)
	assert.True(t, IsSessionAvoided("succ-sess", "succ-prov", "m1"))
	beforeEpoch := GetProviderHealth("succ-prov").Epoch

	RecordProviderSuccessForChannel(c, 42)

	h := GetProviderHealth("succ-prov")
	require.NotNil(t, h)
	assert.Equal(t, 0, h.FailureCount, "成功后失败计数清零")
	assert.False(t, h.ProbePending, "成功清除 pending 探针态")
	assert.True(t, h.CooldownUntil.IsZero(), "成功清除冷却")
	assert.Greater(t, h.Epoch, beforeEpoch, "成功 reset bump epoch，飞行中探针结果作废")
	assert.False(t, IsSessionAvoided("succ-sess", "succ-prov", "m1"), "成功清除对应会话规避")

	// 渠道不在 plan → no-op：其它 provider 的冷却状态不被触碰。
	ForceProviderCooldown("succ-prov2")
	t.Cleanup(func() { ResetProviderHealth("succ-prov2") })
	RecordProviderSuccessForChannel(c, 999)
	require.True(t, IsProviderInCooldown("succ-prov2"), "渠道不在 plan 时成功钩子 no-op")
}
