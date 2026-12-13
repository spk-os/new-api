package service

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func workbuddyAlarmTestContext(channelType int) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	common.SetContextKey(c, constant.ContextKeyChannelType, channelType)
	common.SetContextKey(c, constant.ContextKeyChannelId, 34)
	common.SetContextKey(c, constant.ContextKeyChannelName, "wb_main")
	return c
}

func TestAlarmWorkBuddyTokenExpiryGuardAndDedupe(t *testing.T) {
	alarmDedupeMap.Delete(workbuddyTokenAlarmKind)
	t.Cleanup(func() { alarmDedupeMap.Delete(workbuddyTokenAlarmKind) })

	var dispatched int
	prev := workbuddyAlarmDispatch
	workbuddyAlarmDispatch = func(webhookURL, title, detail string, ev alarmEvent) {
		dispatched++
	}
	t.Cleanup(func() { workbuddyAlarmDispatch = prev })

	// 非 workbuddy 渠道：no-op，不消费去重配额
	AlarmWorkBuddyTokenExpiry(workbuddyAlarmTestContext(1), "reason-a")
	require.Zero(t, dispatched)

	// workbuddy 渠道：首次发告警，1h 内同类去重
	AlarmWorkBuddyTokenExpiry(workbuddyAlarmTestContext(constant.ChannelTypeWorkBuddy), "refresh 401 invalid_grant")
	require.Equal(t, 1, dispatched)
	AlarmWorkBuddyTokenExpiry(workbuddyAlarmTestContext(constant.ChannelTypeWorkBuddy), "refresh 401 session_dead")
	require.Equal(t, 1, dispatched, "1h 去重窗口内同类告警不得重复发送")
}

func TestAlarmWorkBuddyTokenExpiryEventPayload(t *testing.T) {
	alarmDedupeMap.Delete(workbuddyTokenAlarmKind)
	t.Cleanup(func() { alarmDedupeMap.Delete(workbuddyTokenAlarmKind) })

	var gotTitle, gotDetail string
	var gotEv alarmEvent
	prev := workbuddyAlarmDispatch
	workbuddyAlarmDispatch = func(webhookURL, title, detail string, ev alarmEvent) {
		gotTitle, gotDetail, gotEv = title, detail, ev
	}
	t.Cleanup(func() { workbuddyAlarmDispatch = prev })

	AlarmWorkBuddyTokenExpiry(workbuddyAlarmTestContext(constant.ChannelTypeWorkBuddy), "refresh 401 invalid_grant")
	require.Equal(t, "workbuddy_token_expired", gotEv.Type)
	require.Equal(t, "new-api:workbuddy_token_expired:ch34", gotEv.Fingerprint)
	require.Equal(t, "new-api", gotEv.Labels["service_id"])
	assert.Equal(t, "34", gotEv.Labels["channel_id"])
	assert.Equal(t, "wb_main", gotEv.Labels["channel_name"])
	assert.Equal(t, "refresh 401 invalid_grant", gotEv.Details["reason"])
	assert.Equal(t, "WorkBuddy 渠道 Token 过期告警", gotTitle)
	assert.Contains(t, gotDetail, "渠道ID: 34")
	assert.Contains(t, gotDetail, "wb_main")
}
