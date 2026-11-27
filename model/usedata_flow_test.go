package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func seedFlowQuotaData(t *testing.T, quotaData QuotaData) {
	t.Helper()
	require.NoError(t, DB.Create(&quotaData).Error)
}

func seedFlowLookupData(t *testing.T) {
	t.Helper()
	require.NoError(t, DB.Create(&Channel{Id: 1, Name: "east"}).Error)
	require.NoError(t, DB.Create(&Channel{Id: 2, Name: "west"}).Error)
	require.NoError(t, DB.Create(&Token{Id: 11, UserId: 1, Key: "sk-primary", Name: "primary"}).Error)
	require.NoError(t, DB.Create(&Token{Id: 22, UserId: 2, Key: "sk-backup", Name: "backup"}).Error)
	require.NoError(t, DB.Delete(&Token{Id: 11}).Error)
}

func TestGetFlowQuotaDataUsesQuotaDataRoleSpecificDimensions(t *testing.T) {
	truncateTables(t)
	seedFlowLookupData(t)

	seedFlowQuotaData(t, QuotaData{
		UserID:    1,
		Username:  "alice",
		NodeName:  "node-a",
		TokenID:   11,
		UseGroup:  "vip",
		ModelName: "gpt-a",
		ChannelID: 1,
		CreatedAt: 1000,
		Count:     2,
		Quota:     100,
		TokenUsed: 40,
	})
	seedFlowQuotaData(t, QuotaData{
		UserID:    1,
		Username:  "alice",
		NodeName:  "node-a",
		TokenID:   11,
		UseGroup:  "vip",
		ModelName: "gpt-a",
		ChannelID: 1,
		CreatedAt: 1100,
		Count:     1,
		Quota:     50,
		TokenUsed: 20,
	})
	seedFlowQuotaData(t, QuotaData{
		UserID:    1,
		Username:  "alice",
		NodeName:  "node-a",
		TokenID:   11,
		UseGroup:  "vip",
		ModelName: "gpt-a",
		ChannelID: 2,
		CreatedAt: 1200,
		Count:     1,
		Quota:     25,
		TokenUsed: 10,
	})
	seedFlowQuotaData(t, QuotaData{
		UserID:    2,
		Username:  "bob",
		NodeName:  "node-b",
		TokenID:   22,
		UseGroup:  "default",
		ModelName: "gpt-b",
		ChannelID: 1,
		CreatedAt: 1300,
		Count:     3,
		Quota:     70,
		TokenUsed: 30,
	})
	seedFlowQuotaData(t, QuotaData{
		UserID:    1,
		Username:  "alice",
		ModelName: "legacy",
		CreatedAt: 1400,
		Count:     99,
		Quota:     999,
		TokenUsed: 999,
	})

	rootRows, err := GetFlowQuotaData(900, 2000, "", 0, common.RoleRootUser)
	require.NoError(t, err)
	require.Len(t, rootRows, 3)
	// Token 11 was soft-deleted, so its name is intentionally left empty for the
	// frontend to render a localized "deleted (id)" label instead.
	require.Equal(t, FlowQuotaData{
		UserID:      1,
		Username:    "alice",
		NodeName:    "node-a",
		TokenID:     11,
		TokenName:   "",
		UseGroup:    "vip",
		ChannelID:   1,
		ChannelName: "east",
		ModelName:   "gpt-a",
		TokenUsed:   60,
		Count:       3,
		Quota:       150,
	}, *rootRows[0])
	// A token that still exists resolves to its current name.
	require.Equal(t, 22, rootRows[1].TokenID)
	require.Equal(t, "backup", rootRows[1].TokenName)

	adminRows, err := GetFlowQuotaData(900, 2000, "alice", 0, common.RoleAdminUser)
	require.NoError(t, err)
	require.Len(t, adminRows, 2)
	require.Equal(t, 0, adminRows[0].TokenID)
	require.Empty(t, adminRows[0].TokenName)
	require.Empty(t, adminRows[0].NodeName)
	require.Equal(t, "alice", adminRows[0].Username)
	require.Equal(t, "vip", adminRows[0].UseGroup)
	require.Equal(t, "east", adminRows[0].ChannelName)
	require.Equal(t, 150, adminRows[0].Quota)

	selfRows, err := GetFlowQuotaData(900, 2000, "", 1, common.RoleCommonUser)
	require.NoError(t, err)
	require.Len(t, selfRows, 1)
	require.Empty(t, selfRows[0].Username)
	require.Equal(t, 0, selfRows[0].ChannelID)
	require.Empty(t, selfRows[0].ChannelName)
	require.Empty(t, selfRows[0].TokenName)
	require.Equal(t, "vip", selfRows[0].UseGroup)
	require.Equal(t, 175, selfRows[0].Quota)
}

func TestGetQuotaModelsByChannelFiltersAndAggregatesByModel(t *testing.T) {
	truncateTables(t)
	seedFlowLookupData(t)

	// 同一时间点、同一模型但分属不同渠道：按 渠道+模型+时间 分组时仍各自成行
	seedFlowQuotaData(t, QuotaData{
		UserID: 1, Username: "alice", ModelName: "gpt-a", ChannelID: 1,
		CreatedAt: 1000, Count: 2, Quota: 100, TokenUsed: 40,
		PromptTokens: 25, CompletionTokens: 15,
	})
	seedFlowQuotaData(t, QuotaData{
		UserID: 1, Username: "alice", ModelName: "gpt-b", ChannelID: 1,
		CreatedAt: 1000, Count: 1, Quota: 10, TokenUsed: 20,
	})
	seedFlowQuotaData(t, QuotaData{
		UserID: 1, Username: "alice", ModelName: "gpt-a", ChannelID: 2,
		CreatedAt: 1000, Count: 1, Quota: 50, TokenUsed: 30,
	})
	// channel_id=0 的历史行：指定渠道时排除，全部渠道口径时保留
	seedFlowQuotaData(t, QuotaData{
		UserID: 1, Username: "alice", ModelName: "gpt-a", CreatedAt: 1200,
		Count: 1, Quota: 5, TokenUsed: 10,
	})

	// 指定渠道：只返回该渠道、按模型分组的两行，不含 channel2 与 channel_id=0
	rows, err := GetQuotaModelsByChannel(900, 2000, 1)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	byModel := map[string]*ChannelQuotaData{}
	for _, row := range rows {
		require.Equal(t, 1, row.ChannelID)
		byModel[row.ModelName] = row
	}
	require.Equal(t, "east", byModel["gpt-a"].ChannelName)
	require.Equal(t, 2, byModel["gpt-a"].Count)
	require.Equal(t, 40, byModel["gpt-a"].TokenUsed)
	require.Equal(t, 100, byModel["gpt-a"].Quota)
	require.Equal(t, 25, byModel["gpt-a"].PromptTokens)
	require.Equal(t, 1, byModel["gpt-b"].Count)

	// 全部渠道（channelId=0）：4 行；同名同时间的 gpt-a 因分属 ch1/ch2 仍不合并，
	// channel_id=0 的历史行保留且 ChannelName 为空
	allRows, err := GetQuotaModelsByChannel(900, 2000, 0)
	require.NoError(t, err)
	require.Len(t, allRows, 4)
	gptATokens := 0
	gptAChannels := map[int]int{}
	var historicalRow *ChannelQuotaData
	for _, row := range allRows {
		if row.ModelName != "gpt-a" {
			continue
		}
		gptATokens += row.TokenUsed
		gptAChannels[row.ChannelID] = row.TokenUsed
		if row.ChannelID == 0 {
			historicalRow = row
		}
	}
	require.Equal(t, 80, gptATokens)
	require.Equal(t, map[int]int{1: 40, 2: 30, 0: 10}, gptAChannels)
	require.NotNil(t, historicalRow)
	require.Empty(t, historicalRow.ChannelName)
}

func TestLogQuotaDataSplitsRowsByUseGroupTokenChannelAndNode(t *testing.T) {
	truncateTables(t)
	CacheQuotaDataLock.Lock()
	CacheQuotaData = make(map[string]*QuotaData)
	CacheQuotaDataLock.Unlock()

	LogQuotaData(QuotaDataLogParams{
		UserID:    1,
		Username:  "alice",
		ModelName: "gpt-a",
		CreatedAt: 3661,
		UseGroup:  "vip",
		TokenID:   11,
		ChannelID: 1,
		NodeName:  "node-a",
		Quota:     100,
		TokenUsed: 40,
	})
	LogQuotaData(QuotaDataLogParams{
		UserID:    1,
		Username:  "alice",
		ModelName: "gpt-a",
		CreatedAt: 3700,
		UseGroup:  "vip",
		TokenID:   11,
		ChannelID: 1,
		NodeName:  "node-a",
		Quota:     50,
		TokenUsed: 20,
	})
	LogQuotaData(QuotaDataLogParams{
		UserID:    1,
		Username:  "alice",
		ModelName: "gpt-a",
		CreatedAt: 3700,
		UseGroup:  "default",
		TokenID:   11,
		ChannelID: 1,
		NodeName:  "node-a",
		Quota:     25,
		TokenUsed: 10,
	})

	SaveQuotaDataCache()

	var rows []QuotaData
	require.NoError(t, DB.Order("quota DESC").Find(&rows).Error)
	require.Len(t, rows, 2)
	require.Equal(t, int64(3600), rows[0].CreatedAt)
	require.Equal(t, "vip", rows[0].UseGroup)
	require.Equal(t, 11, rows[0].TokenID)
	require.Equal(t, 1, rows[0].ChannelID)
	require.Equal(t, "node-a", rows[0].NodeName)
	require.Equal(t, 2, rows[0].Count)
	require.Equal(t, 150, rows[0].Quota)
	require.Equal(t, 60, rows[0].TokenUsed)
	require.Equal(t, "default", rows[1].UseGroup)
	require.Equal(t, 25, rows[1].Quota)
}
