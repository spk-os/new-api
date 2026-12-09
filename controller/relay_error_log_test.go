package controller

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel/deveco"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProcessChannelErrorUsesSnapshotWithoutLeakingChannelMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedisEnabled := common.RedisEnabled
	previousMainDatabaseType := common.MainDatabaseType()
	previousLogDatabaseType := common.LogDatabaseType()
	previousErrorLogEnabled := constant.ErrorLogEnabled

	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.User{}, &model.Log{}))
	model.DB, model.LOG_DB = database, database
	common.RedisEnabled = false
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	constant.ErrorLogEnabled = true
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled = previousRedisEnabled
		common.SetDatabaseTypes(previousMainDatabaseType, previousLogDatabaseType)
		constant.ErrorLogEnabled = previousErrorLogEnabled
		require.NoError(t, sqlDB.Close())
	})

	require.NoError(t, database.Create(&model.User{Id: 7, Username: "log-owner", Group: "default"}).Error)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx.Set("id", 7)
	ctx.Set("username", "log-owner")
	ctx.Set("token_name", "test-token")
	ctx.Set("token_id", 11)
	ctx.Set("original_model", "gpt-test")
	ctx.Set("group", "default")
	ctx.Set("channel_id", 202)
	ctx.Set("channel_name", "mutable-context-channel")
	ctx.Set("channel_type", 9)
	ctx.Set("use_channel", []string{"101"})
	common.SetContextKey(ctx, constant.ContextKeyRequestStartTime, time.Now().Add(-time.Second))

	channelSnapshot := types.ChannelError{
		ChannelId:   101,
		ChannelType: 1,
		ChannelName: "snapshot-channel",
		AutoBan:     false,
	}
	apiErr := types.NewOpenAIError(errors.New("upstream failed"), types.ErrorCodeBadResponseStatusCode, http.StatusBadGateway)

	processChannelError(ctx, channelSnapshot, apiErr, nil)

	var stored model.Log
	require.NoError(t, database.First(&stored).Error)
	assert.Equal(t, channelSnapshot.ChannelId, stored.ChannelId)
	storedOther, err := common.StrToMap(stored.Other)
	require.NoError(t, err)
	assert.Equal(t, float64(http.StatusBadGateway), storedOther["status_code"])
	for _, key := range []string{"channel_id", "channel_name", "channel_type"} {
		assert.NotContains(t, storedOther, key)
	}
	adminInfo, ok := storedOther["admin_info"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, []any{"101"}, adminInfo["use_channel"])

	logs, total, err := model.GetUserLogs(7, model.LogFilter{Type: model.LogTypeError}, 0, 10)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, logs, 1)
	assert.Equal(t, channelSnapshot.ChannelId, logs[0].ChannelId)
	assert.Empty(t, logs[0].ChannelName)
	userOther, err := common.StrToMap(logs[0].Other)
	require.NoError(t, err)
	assert.NotContains(t, userOther, "admin_info")
	for _, key := range []string{"channel_id", "channel_name", "channel_type"} {
		assert.NotContains(t, userOther, key)
	}
}

// TestProcessChannelErrorSkipsFailureAccountingForBodyTooLarge 请求体过大是请求
// 自身的问题，不是渠道的错：不得记渠道失败，否则健康渠道会被打进冷却、连累
// 其它正常请求。对照组确认普通上游 502 的记账语义未被改动。
func TestProcessChannelErrorSkipsFailureAccountingForBodyTooLarge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousErrorLogEnabled := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = false
	t.Cleanup(func() { constant.ErrorLogEnabled = previousErrorLogEnabled })

	const channelID = 987654
	service.ClearChannelCooldown(channelID)
	t.Cleanup(func() { service.ClearChannelCooldown(channelID) })

	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	snapshot := types.ChannelError{
		ChannelId:   channelID,
		ChannelType: constant.ChannelTypeDevEco,
		ChannelName: "deveco-test",
	}

	tooLarge := types.NewOpenAIError(
		errors.New("Request body is too largger: code=403, message=Built-in model service is currently overloaded"),
		deveco.ErrorCodeRequestBodyTooLarge,
		http.StatusRequestEntityTooLarge,
		types.ErrOptionWithSkipRetry(),
	)
	for i := 0; i < service.GeneralFailureThreshold+2; i++ {
		processChannelError(ctx, snapshot, tooLarge, nil)
	}
	assert.False(t, service.IsChannelInCooldown(channelID), "请求体过大不得把渠道打进冷却")

	service.ClearChannelCooldown(channelID)
	upstream := types.NewOpenAIError(errors.New("upstream failed"), types.ErrorCodeBadResponse, http.StatusBadGateway)
	for i := 0; i < service.GeneralFailureThreshold; i++ {
		processChannelError(ctx, snapshot, upstream, nil)
	}
	assert.True(t, service.IsChannelInCooldown(channelID), "普通上游失败仍按原阈值进冷却")
}

// TestProcessChannelErrorSkipsFailureAccountingForClientError400 上游 400 是客户端
// 请求缺陷（上游正确拒绝了非法内容），不是渠道健康失败。中毒会话跨多轮重放同一份
// 非法历史时，每笔 400 都记渠道失败会把健康渠道打进冷却、单渠道模型随即 503
// （2026-12-09 事故）。对照组确认 502（服务端）与 429（限流）的冷却语义未被改动，
// 证明豁免仅限 400。
func TestProcessChannelErrorSkipsFailureAccountingForClientError400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousErrorLogEnabled := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = false
	t.Cleanup(func() { constant.ErrorLogEnabled = previousErrorLogEnabled })

	const channelID = 987655
	service.ClearChannelCooldown(channelID)
	t.Cleanup(func() { service.ClearChannelCooldown(channelID) })

	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	snapshot := types.ChannelError{
		ChannelId:   channelID,
		ChannelType: constant.ChannelTypeOpenAI,
		ChannelName: "client-error-test",
	}

	// 模拟中毒会话反复重放：远超阈值的连续 400 不得把渠道打进冷却。
	clientErr := types.NewOpenAIError(
		errors.New("InvalidParameter: tool call id is empty"),
		types.ErrorCodeInvalidRequest,
		http.StatusBadRequest,
		types.ErrOptionWithSkipRetry(),
	)
	for range service.GeneralFailureThreshold + 2 {
		processChannelError(ctx, snapshot, clientErr, nil)
	}
	assert.False(t, service.IsChannelInCooldown(channelID), "上游 400 客户端缺陷不得把渠道打进冷却")

	// 对照组一：普通上游 502 仍按原阈值进冷却。
	service.ClearChannelCooldown(channelID)
	upstream := types.NewOpenAIError(errors.New("upstream failed"), types.ErrorCodeBadResponse, http.StatusBadGateway)
	for range service.GeneralFailureThreshold {
		processChannelError(ctx, snapshot, upstream, nil)
	}
	assert.True(t, service.IsChannelInCooldown(channelID), "普通上游 502 仍按原阈值进冷却")

	// 对照组二：429 限流仍单次即冷却（豁免仅限 400，未误伤限流语义）。
	service.ClearChannelCooldown(channelID)
	rateLimited := types.NewOpenAIError(errors.New("rate limited"), types.ErrorCodeBadResponse, http.StatusTooManyRequests)
	processChannelError(ctx, snapshot, rateLimited, nil)
	assert.True(t, service.IsChannelInCooldown(channelID), "429 限流仍单次即冷却")
}
