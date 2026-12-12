package model

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func truncateLogsTable(t *testing.T) {
	t.Helper()
	require.NoError(t, DB.Exec("DELETE FROM logs").Error)
}

func sessionTestContext(t *testing.T, headers map[string]string) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	for name, value := range headers {
		ctx.Request.Header.Set(name, value)
	}
	return ctx
}

func TestRecordConsumeLogStoresClaudeSessionFields(t *testing.T) {
	truncateLogsTable(t)
	common.LogConsumeEnabled = true
	t.Cleanup(func() { common.LogConsumeEnabled = true })

	ctx := sessionTestContext(t, map[string]string{"X-Claude-Code-Session-Id": "sid-consume"})
	// The middleware-resolved values win over the raw header.
	ctx.Set("_claude_session_id", "sid-consume")
	ctx.Set("_claude_session_title", "newapi-session-落库")

	RecordConsumeLog(ctx, 1, RecordConsumeLogParams{
		ModelName: "gpt-test",
		TokenName: "tk",
		Quota:     5,
		ChannelId: 1,
		Group:     "default",
		Other:     NewLogOther(),
	})

	var stored Log
	require.NoError(t, LOG_DB.Where("type = ?", LogTypeConsume).Order("id desc").First(&stored).Error)
	assert.Equal(t, "sid-consume", stored.SessionId)
	assert.Equal(t, "newapi-session-落库", stored.SessionTitle)
}

func TestRecordErrorLogFallsBackToSessionHeader(t *testing.T) {
	truncateLogsTable(t)

	// No middleware ran: the session id is recovered from the request header
	// and the title stays empty.
	ctx := sessionTestContext(t, map[string]string{"X-Session-Id": "sid-error"})

	RecordErrorLog(ctx, 1, 1, "gpt-test", "tk", "boom", 1, 0, false, "default", nil)

	var stored Log
	require.NoError(t, LOG_DB.Where("type = ?", LogTypeError).Order("id desc").First(&stored).Error)
	assert.Equal(t, "sid-error", stored.SessionId)
	assert.Equal(t, "", stored.SessionTitle)
}

func TestLogFilterSessionFuzzySearch(t *testing.T) {
	truncateLogsTable(t)
	logs := []Log{
		{UserId: 1, CreatedAt: 500, Type: LogTypeConsume, ModelName: "m", SessionId: "aaa-111", SessionTitle: "newapi-upstream-merge"},
		{UserId: 1, CreatedAt: 400, Type: LogTypeConsume, ModelName: "m", SessionId: "bbb-222", SessionTitle: "spk-os 巡检"},
		{UserId: 1, CreatedAt: 300, Type: LogTypeConsume, ModelName: "m", SessionId: "ccc-333", SessionTitle: ""},
	}
	for i := range logs {
		require.NoError(t, DB.Create(&logs[i]).Error)
	}

	t.Run("matches title substring", func(t *testing.T) {
		found, total, err := GetAllLogs(LogFilter{Session: "upstream-merge"}, 0, 10)
		require.NoError(t, err)
		assert.EqualValues(t, 1, total)
		require.Len(t, found, 1)
		assert.Equal(t, "aaa-111", found[0].SessionId)
	})

	t.Run("matches session id substring", func(t *testing.T) {
		_, total, err := GetAllLogs(LogFilter{Session: "bbb-2"}, 0, 10)
		require.NoError(t, err)
		assert.EqualValues(t, 1, total)
	})

	t.Run("matches Chinese title substring", func(t *testing.T) {
		_, total, err := GetAllLogs(LogFilter{Session: "巡检"}, 0, 10)
		require.NoError(t, err)
		assert.EqualValues(t, 1, total)
	})

	t.Run("empty filter adds no condition", func(t *testing.T) {
		_, total, err := GetAllLogs(LogFilter{}, 0, 10)
		require.NoError(t, err)
		assert.EqualValues(t, 3, total)
	})

	t.Run("underscores stay literal", func(t *testing.T) {
		// "aaa_111" must not match "aaa-111": _ is escaped, not a wildcard.
		_, total, err := GetAllLogs(LogFilter{Session: "aaa_111"}, 0, 10)
		require.NoError(t, err)
		assert.EqualValues(t, 0, total)
	})

	t.Run("percent typed by user stays literal", func(t *testing.T) {
		// "aa%-111" contains no row text; a bare % wildcard would match.
		_, total, err := GetAllLogs(LogFilter{Session: "aa%-111"}, 0, 10)
		require.NoError(t, err)
		assert.EqualValues(t, 0, total)
	})

	t.Run("keyword with many percents stays a literal", func(t *testing.T) {
		// a%b%c%d is one literal keyword: the shared wildcard-count rules do
		// not apply, but it matches no seeded row text.
		_, total, err := GetAllLogs(LogFilter{Session: "a%b%c%d"}, 0, 10)
		require.NoError(t, err)
		assert.EqualValues(t, 0, total)
	})

	t.Run("exclamation mark in keyword stays a literal", func(t *testing.T) {
		_, total, err := GetAllLogs(LogFilter{Session: "a!b"}, 0, 10)
		require.NoError(t, err)
		assert.EqualValues(t, 0, total)
	})

	t.Run("short keyword is rejected", func(t *testing.T) {
		_, _, err := GetAllLogs(LogFilter{Session: "a"}, 0, 10)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Fuzzy search keywords must be at least 2 characters long")
	})
}

func TestBuildLogFuzzyLikeCondition(t *testing.T) {
	originalLogDatabaseType := common.LogDatabaseType()
	t.Cleanup(func() { common.SetLogDatabaseType(originalLogDatabaseType) })

	t.Run("standard databases", func(t *testing.T) {
		common.SetLogDatabaseType(common.DatabaseTypeSQLite)
		condition, pattern, err := buildLogFuzzyLikeCondition("logs.session_title", "up!stream_50%")
		require.NoError(t, err)
		assert.Equal(t, "logs.session_title LIKE ? ESCAPE '!'", condition)
		assert.Equal(t, "%up!!stream!_50!%%", pattern)
	})

	t.Run("standard databases escape many percents", func(t *testing.T) {
		common.SetLogDatabaseType(common.DatabaseTypeSQLite)
		_, pattern, err := buildLogFuzzyLikeCondition("logs.session_title", "a%b%%c")
		require.NoError(t, err)
		assert.Equal(t, "%a!%b!%!%c%", pattern)
	})

	t.Run("clickhouse", func(t *testing.T) {
		common.SetLogDatabaseType(common.DatabaseTypeClickHouse)
		condition, pattern, err := buildLogFuzzyLikeCondition("logs.session_title", `up\stream%50`)
		require.NoError(t, err)
		assert.Equal(t, "logs.session_title LIKE ?", condition)
		assert.Equal(t, `%up\\stream\%50%`, pattern)
	})
}

func TestClickHouseLogCreateTableSQLSessionColumns(t *testing.T) {
	sql := clickHouseLogCreateTableSQL(0)
	for _, column := range []string{
		"client String DEFAULT ''",
		"session_id String DEFAULT ''",
		"session_title String DEFAULT ''",
	} {
		assert.Contains(t, sql, column)
	}
}

func TestLogJSONKeepsEmptySessionFields(t *testing.T) {
	// The session fields have no omitempty: empty values must still appear in
	// API responses so the frontend can render them as empty strings.
	data, err := common.Marshal(&Log{})
	require.NoError(t, err)
	assert.Contains(t, string(data), `"session_id":""`)
	assert.Contains(t, string(data), `"session_title":""`)
}

func TestSessionFieldsFromGinNilContext(t *testing.T) {
	sessionId, sessionTitle := sessionFieldsFromGin(nil)
	assert.Equal(t, "", sessionId)
	assert.Equal(t, "", sessionTitle)

	assert.Equal(t, "", SessionIdFromGin(nil))
}

func TestSessionIdHeaderFallbackCoversAliases(t *testing.T) {
	cases := []struct {
		header string
	}{
		{"X-Claude-Code-Session-Id"},
		{"X-Session-Id"},
		{"Session-Id"},
	}
	for i, c := range cases {
		ctx := sessionTestContext(t, nil)
		ctx.Request.Header.Set(c.header, "sid-"+string(rune('a'+i)))
		assert.Equal(t, "sid-"+string(rune('a'+i)), SessionIdFromGin(ctx), "header %s", c.header)
	}
}

// TestSessionIdHeaderOrderMatchesGateway pins the header names and priority
// order this package duplicates from service/gateway/session_balance.go
// (ExtractSessionId). model cannot import service/gateway (import cycle), so
// the duplication is deliberate and this test fails when either side drifts.
// The expected list below is the gateway-side order.
func TestSessionIdHeaderOrderMatchesGateway(t *testing.T) {
	expected := []string{"X-Claude-Code-Session-Id", "X-Session-Id", "Session-Id"}
	require.Equal(t, expected, claudeSessionIdHeaders)
}

// TestSessionIdInvalidUtf8IsDropped pins the R1-DEF-2 fix: a session id with
// invalid UTF-8 (Go's HTTP layer preserves such header bytes verbatim) is
// dropped to the empty string instead of being stored — PostgreSQL would
// reject the insert and silently drop the whole log row.
func TestSessionIdInvalidUtf8IsDropped(t *testing.T) {
	cases := []struct {
		name   string
		header string
	}{
		{"invalid prefix plus long ascii", "\xff\xfe" + strings.Repeat("a", 65)},
		{"invalid byte at end", "abc\xff"},
		{"lone continuation byte", "\x80"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			truncateLogsTable(t)
			common.LogConsumeEnabled = true
			ctx := sessionTestContext(t, map[string]string{"X-Claude-Code-Session-Id": tc.header})
			assert.Equal(t, "", SessionIdFromGin(ctx))

			RecordConsumeLog(ctx, 1, RecordConsumeLogParams{
				ModelName: "gpt-test",
				TokenName: "tk",
				Quota:     5,
				ChannelId: 1,
				Group:     "default",
				Other:     NewLogOther(),
			})
			var count int64
			require.NoError(t, DB.Model(&Log{}).Where("type = ?", LogTypeConsume).Count(&count).Error)
			assert.EqualValues(t, 1, count, "the log row must be persisted, not dropped")
			var stored Log
			require.NoError(t, LOG_DB.Where("type = ?", LogTypeConsume).First(&stored).Error)
			assert.Equal(t, "", stored.SessionId)
		})
	}
}

// TestSessionIdTruncationProtectsInsert asserts the DEF-1 fix: a client
// header longer than the varchar(64) column is truncated before the insert,
// so the consume log row is never dropped (1406/22001).
func TestSessionIdTruncationProtectsInsert(t *testing.T) {
	cases := []struct {
		name    string
		header  string
		wantLen int
	}{
		{"64 bytes fits as is", strings.Repeat("a", 64), 64},
		{"65 bytes truncates to 64", strings.Repeat("b", 65), 64},
		{"200 bytes truncates to 64", strings.Repeat("c", 200), 64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			truncateLogsTable(t)
			common.LogConsumeEnabled = true
			ctx := sessionTestContext(t, map[string]string{"X-Claude-Code-Session-Id": tc.header})
			RecordConsumeLog(ctx, 1, RecordConsumeLogParams{
				ModelName: "gpt-test",
				TokenName: "tk",
				Quota:     5,
				ChannelId: 1,
				Group:     "default",
				Other:     NewLogOther(),
			})
			var count int64
			require.NoError(t, DB.Model(&Log{}).Where("type = ?", LogTypeConsume).Count(&count).Error)
			assert.EqualValues(t, 1, count, "the log row must be persisted, not dropped")
			var stored Log
			require.NoError(t, LOG_DB.Where("type = ?", LogTypeConsume).First(&stored).Error)
			require.Len(t, stored.SessionId, tc.wantLen)
			assert.Equal(t, strings.Repeat(string(tc.header[0]), tc.wantLen), stored.SessionId)
		})
	}

	t.Run("multibyte truncation stays valid utf8", func(t *testing.T) {
		// 25 会 * 3 bytes = 75 bytes > 64: the cut must back off to a rune
		// boundary (63 bytes) instead of producing invalid UTF-8.
		assert.Equal(t, strings.Repeat("会", 21), truncateSessionIdBytes(strings.Repeat("会", 25), 64))
		assert.True(t, utf8.ValidString(truncateSessionIdBytes(strings.Repeat("会", 25), 64)))
		assert.LessOrEqual(t, len(truncateSessionIdBytes(strings.Repeat("会", 25), 64)), 64)

		// A boundary that lands exactly on a rune boundary keeps it.
		assert.Equal(t, strings.Repeat("会", 21)+"x", truncateSessionIdBytes(strings.Repeat("会", 21)+"xyz", 64))
	})
}

func TestSessionFilterWorksOnUserLogsAndExport(t *testing.T) {
	truncateLogsTable(t)
	require.NoError(t, DB.Create(&Log{
		UserId: 7, CreatedAt: 700, Type: LogTypeConsume, ModelName: "m",
		SessionId: "uid-7", SessionTitle: "用户自己的会话",
	}).Error)
	require.NoError(t, DB.Create(&Log{
		UserId: 8, CreatedAt: 800, Type: LogTypeConsume, ModelName: "m",
		SessionId: "uid-8", SessionTitle: "别人的会话",
	}).Error)

	logs, total, err := GetUserLogs(7, LogFilter{Session: "自己的会话"}, 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, logs, 1)
	assert.Equal(t, "uid-7", logs[0].SessionId)

	count := 0
	err = StreamUserLogs(t.Context(), 7, LogFilter{Session: "uid-7"}, func(log *Log) error {
		count++
		assert.Equal(t, "uid-7", log.SessionId)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	err = StreamAllLogs(t.Context(), LogFilter{Session: "别人的"}, common.RoleAdminUser, func(log *Log) error {
		assert.Equal(t, "uid-8", log.SessionId)
		return nil
	})
	require.NoError(t, err)
}

func TestSessionIdColumnIsIndexed(t *testing.T) {
	require.True(t, DB.Migrator().HasIndex(&Log{}, "idx_logs_session_id"),
		"session_id needs its plain index for id lookups")
	// Long titles stay within varchar(255) after rune truncation.
	longTitle := strings.Repeat("标题", 300)
	truncated := []rune(longTitle)
	if len(truncated) > 255 {
		truncated = truncated[:255]
	}
	require.NoError(t, DB.Create(&Log{
		UserId: 1, CreatedAt: 100, Type: LogTypeConsume, ModelName: "m",
		SessionId: "sid-long", SessionTitle: string(truncated),
	}).Error)
	var stored Log
	require.NoError(t, LOG_DB.Where("session_id = ?", "sid-long").First(&stored).Error)
	assert.Len(t, []rune(stored.SessionTitle), 255)
}

// TestSumUsedQuotaSessionFilter pins the R1-DEF-5 fix: the stat endpoint uses
// the same session keyword as the log list, so quota/rpm/tpm only count the
// matching rows.
func TestSumUsedQuotaSessionFilter(t *testing.T) {
	truncateLogsTable(t)
	now := time.Now().Unix()
	logs := []Log{
		{UserId: 1, CreatedAt: now - 10, Type: LogTypeConsume, ModelName: "m", Quota: 100, PromptTokens: 10, CompletionTokens: 20, SessionId: "aaa-111", SessionTitle: "newapi-upstream-merge"},
		{UserId: 1, CreatedAt: now - 20, Type: LogTypeConsume, ModelName: "m", Quota: 200, PromptTokens: 30, CompletionTokens: 40, SessionId: "bbb-222", SessionTitle: "spk-os 巡检"},
		{UserId: 1, CreatedAt: now - 30, Type: LogTypeConsume, ModelName: "m", Quota: 400, PromptTokens: 50, CompletionTokens: 60, SessionId: "ccc-333", SessionTitle: ""},
	}
	for i := range logs {
		require.NoError(t, DB.Create(&logs[i]).Error)
	}

	// An empty session behaves exactly as before: no extra condition.
	stat, err := SumUsedQuota(LogTypeConsume, 0, 0, "", "", "", 0, "", "")
	require.NoError(t, err)
	assert.Equal(t, 700, stat.Quota)
	assert.Equal(t, 3, stat.Rpm)
	assert.Equal(t, 210, stat.Tpm)

	cases := []struct {
		name    string
		session string
		quota   int
		rpm     int
		tpm     int
	}{
		{"title keyword", "upstream-merge", 100, 1, 30},
		{"session id keyword", "bbb-2", 200, 1, 70},
		{"Chinese title keyword", "巡检", 200, 1, 70},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stat, err := SumUsedQuota(LogTypeConsume, 0, 0, "", "", "", 0, "", tc.session)
			require.NoError(t, err)
			assert.Equal(t, tc.quota, stat.Quota)
			assert.Equal(t, tc.rpm, stat.Rpm)
			assert.Equal(t, tc.tpm, stat.Tpm)
		})
	}
}
