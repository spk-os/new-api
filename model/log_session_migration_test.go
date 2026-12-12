package model

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/glebarez/sqlite"
	sqlmysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// legacyLogSession is the released (HEAD) logs schema without the Claude
// session columns. It is a test-local copy so the upgrade path can be replayed
// without touching model.Log.
type legacyLogSession struct {
	Id                int    `json:"id" gorm:"index:idx_created_at_id,priority:2;index:idx_user_id_id,priority:2"`
	UserId            int    `json:"user_id" gorm:"index;index:idx_user_id_id,priority:1"`
	CreatedAt         int64  `json:"created_at" gorm:"bigint;index:idx_created_at_id,priority:1;index:idx_created_at_type"`
	Type              int    `json:"type" gorm:"index:idx_created_at_type"`
	Content           string `json:"content"`
	Username          string `json:"username" gorm:"index;index:index_username_model_name,priority:2;default:''"`
	TokenName         string `json:"token_name" gorm:"index;default:''"`
	ModelName         string `json:"model_name" gorm:"index;index:index_username_model_name,priority:1;default:''"`
	Quota             int    `json:"quota" gorm:"default:0"`
	PromptTokens      int    `json:"prompt_tokens" gorm:"default:0"`
	CompletionTokens  int    `json:"completion_tokens" gorm:"default:0"`
	UseTime           int    `json:"use_time" gorm:"default:0"`
	IsStream          bool   `json:"is_stream"`
	ChannelId         int    `json:"channel" gorm:"index"`
	ChannelName       string `json:"channel_name" gorm:"->"`
	TokenId           int    `json:"token_id" gorm:"default:0;index"`
	Group             string `json:"group" gorm:"index"`
	Ip                string `json:"ip" gorm:"index;default:''"`
	Client            string `json:"client" gorm:"index;type:varchar(128);default:''"`
	RequestId         string `json:"request_id,omitempty" gorm:"type:varchar(64);index:idx_logs_request_id;default:''"`
	UpstreamRequestId string `json:"upstream_request_id,omitempty" gorm:"type:varchar(128);index:idx_logs_upstream_request_id;default:''"`
	Other             string `json:"other"`
}

func (legacyLogSession) TableName() string { return "logs" }

// openSessionMatrixDatabase opens a disposable database for one scenario. The
// remote engines come from AUDIT_MYSQL_DSN / AUDIT_POSTGRES_DSN, must be
// loopback, and get a brand-new database that is dropped afterwards.
func openSessionMatrixDatabase(t *testing.T, kind string, recorder gormlogger.Interface) *gorm.DB {
	t.Helper()
	config := &gorm.Config{}
	if recorder != nil {
		config.Logger = recorder
	}
	if kind == "sqlite" {
		db, err := gorm.Open(sqlite.Open(t.TempDir()+"/logs-session.db"), config)
		require.NoError(t, err)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
		return db
	}

	env := "AUDIT_MYSQL_DSN"
	if kind == "postgres" {
		env = "AUDIT_POSTGRES_DSN"
	}
	dsn := strings.TrimSpace(os.Getenv(env))
	if dsn == "" {
		t.Skip(env + " is not configured")
	}
	name := fmt.Sprintf("newapi_session_%d", time.Now().UnixNano())

	if kind == "mysql" {
		parsed, err := sqlmysql.ParseDSN(dsn)
		require.NoError(t, err)
		require.Equal(t, "tcp", parsed.Net)
		host, port, err := net.SplitHostPort(parsed.Addr)
		require.NoError(t, err)
		require.True(t, net.ParseIP(host).IsLoopback(), "session matrix tests only permit loopback databases")
		require.NotContains(t, []string{"5435", "3501", "3502"}, port, "refusing to touch a production port")
		admin, err := gorm.Open(mysql.Open(dsn), config)
		require.NoError(t, err)
		require.NoError(t, admin.Exec("CREATE DATABASE "+name+" CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci").Error)
		adminSQL, err := admin.DB()
		require.NoError(t, err)
		require.NoError(t, adminSQL.Close())
		parsed.DBName = name
		db, err := gorm.Open(mysql.Open(parsed.FormatDSN()), config)
		require.NoError(t, err)
		sqlDB, err := db.DB()
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = sqlDB.Close()
			drop, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
			if err != nil {
				t.Logf("cleanup: cannot reopen %s: %v", name, err)
				return
			}
			require.NoError(t, drop.Exec("DROP DATABASE IF EXISTS "+name).Error)
			if dropSQL, err := drop.DB(); err == nil {
				_ = dropSQL.Close()
			}
		})
		return db
	}

	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	require.True(t, net.ParseIP(parsed.Hostname()).IsLoopback(), "session matrix tests only permit loopback databases")
	require.NotContains(t, []string{"5435", "3501", "3502"}, parsed.Port(), "refusing to touch a production port")
	admin, err := gorm.Open(postgres.Open(dsn), config)
	require.NoError(t, err)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	adminSQL, err := admin.DB()
	require.NoError(t, err)
	require.NoError(t, adminSQL.Close())
	isolated := *parsed
	isolated.Path = "/" + name
	db, err := gorm.Open(postgres.Open(isolated.String()), config)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = sqlDB.Close()
		drop, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
		if err != nil {
			t.Logf("cleanup: cannot reopen %s: %v", name, err)
			return
		}
		require.NoError(t, drop.Exec("DROP DATABASE IF EXISTS "+name+" WITH (FORCE)").Error)
		if dropSQL, err := drop.DB(); err == nil {
			_ = dropSQL.Close()
		}
	})
	return db
}

type sqliteLogColumn struct {
	Cid          int     `gorm:"column:cid"`
	Name         string  `gorm:"column:name"`
	Type         string  `gorm:"column:type"`
	NotNull      int     `gorm:"column:notnull"`
	DefaultValue *string `gorm:"column:dflt_value"`
	Pk           int     `gorm:"column:pk"`
}

func sessionLogColumnType(t *testing.T, db *gorm.DB, dialect, column string) (string, int) {
	t.Helper()
	switch dialect {
	case "sqlite":
		var columns []sqliteLogColumn
		require.NoError(t, db.Raw("PRAGMA table_info(logs)").Scan(&columns).Error)
		for _, c := range columns {
			if strings.EqualFold(c.Name, column) {
				return strings.ToLower(c.Type), 0
			}
		}
		return "", 0
	case "mysql":
		var columnType string
		require.NoError(t, db.Raw(
			"SELECT column_type FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'logs' AND column_name = ?", column,
		).Scan(&columnType).Error)
		return strings.ToLower(columnType), 0
	default:
		var row struct {
			DataType  string `gorm:"column:data_type"`
			MaxLength *int   `gorm:"column:character_maximum_length"`
		}
		require.NoError(t, db.Raw(
			"SELECT data_type, character_maximum_length FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'logs' AND column_name = ?", column,
		).Scan(&row).Error)
		length := 0
		if row.MaxLength != nil {
			length = *row.MaxLength
		}
		return strings.ToLower(row.DataType), length
	}
}

func sessionLogIndexExists(t *testing.T, db *gorm.DB, dialect, index string) bool {
	t.Helper()
	sql := map[string]string{
		"sqlite":   "SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?",
		"mysql":    "SELECT count(DISTINCT index_name) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = 'logs' AND index_name = ?",
		"postgres": "SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'logs' AND indexname = ?",
	}[dialect]
	var count int64
	require.NoError(t, db.Raw(sql, index).Scan(&count).Error)
	return count > 0
}

func sessionLogColumnCount(t *testing.T, db *gorm.DB, dialect string) int64 {
	t.Helper()
	sql := map[string]string{
		"sqlite":   "SELECT count(*) FROM pragma_table_info('logs')",
		"mysql":    "SELECT count(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = 'logs'",
		"postgres": "SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'logs'",
	}[dialect]
	var count int64
	require.NoError(t, db.Raw(sql).Scan(&count).Error)
	return count
}

func sessionLogIndexCount(t *testing.T, db *gorm.DB, dialect string) int64 {
	t.Helper()
	sql := map[string]string{
		"sqlite":   "SELECT count(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = 'logs' AND name NOT LIKE 'sqlite_autoindex%'",
		"mysql":    "SELECT count(DISTINCT index_name) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = 'logs'",
		"postgres": "SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'logs'",
	}[dialect]
	var count int64
	require.NoError(t, db.Raw(sql).Scan(&count).Error)
	return count
}

// requireSessionLogColumns asserts both columns exist with the declared widths
// the spec fixes: session_id varchar(64), session_title varchar(255).
func requireSessionLogColumns(t *testing.T, db *gorm.DB, dialect string) {
	t.Helper()
	require.True(t, db.Migrator().HasColumn(&Log{}, "SessionId"))
	require.True(t, db.Migrator().HasColumn(&Log{}, "SessionTitle"))

	columnType, length := sessionLogColumnType(t, db, dialect, "session_id")
	switch dialect {
	case "sqlite", "mysql":
		assert.Equal(t, "varchar(64)", columnType)
	default:
		assert.Equal(t, "character varying", columnType)
		assert.Equal(t, 64, length)
	}

	columnType, length = sessionLogColumnType(t, db, dialect, "session_title")
	switch dialect {
	case "sqlite", "mysql":
		assert.Equal(t, "varchar(255)", columnType)
	default:
		assert.Equal(t, "character varying", columnType)
		assert.Equal(t, 255, length)
	}

	require.True(t, db.Migrator().HasIndex(&Log{}, "idx_logs_session_id"))
	assert.True(t, sessionLogIndexExists(t, db, dialect, "idx_logs_session_id"))
}

// useSessionLogDatabase points model at the disposable database for the
// duration of the subtest and restores the package globals afterwards.
func useSessionLogDatabase(t *testing.T, db *gorm.DB, dbType common.DatabaseType) {
	t.Helper()
	previousDB, previousLogDB := DB, LOG_DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	previousMemory, previousRedis := common.MemoryCacheEnabled, common.RedisEnabled
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(dbType, dbType)
	common.MemoryCacheEnabled, common.RedisEnabled = false, false
	t.Cleanup(func() {
		DB, LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMain, previousLog)
		common.MemoryCacheEnabled, common.RedisEnabled = previousMemory, previousRedis
	})
}

func sessionLogDatabaseType(dialect string) common.DatabaseType {
	switch dialect {
	case "mysql":
		return common.DatabaseTypeMySQL
	case "postgres":
		return common.DatabaseTypePostgreSQL
	default:
		return common.DatabaseTypeSQLite
	}
}

func TestLogSessionSchemaMigrationSQLite(t *testing.T) { runLogSessionSchemaSuite(t, "sqlite") }

func TestLogSessionSchemaMigrationMySQL(t *testing.T) { runLogSessionSchemaSuite(t, "mysql") }

func TestLogSessionSchemaMigrationPostgres(t *testing.T) {
	runLogSessionSchemaSuite(t, "postgres")
}

func runLogSessionSchemaSuite(t *testing.T, dialect string) {
	t.Helper()
	t.Run("fresh database", func(t *testing.T) {
		db := openSessionMatrixDatabase(t, dialect, nil)
		require.NoError(t, db.AutoMigrate(&Log{}))
		versionSQL := "SELECT version()"
		if dialect == "sqlite" {
			versionSQL = "SELECT sqlite_version()"
		}
		var version string
		require.NoError(t, db.Raw(versionSQL).Scan(&version).Error)
		t.Logf("%s version: %s", dialect, version)
		requireSessionLogColumns(t, db, dialect)
		sessionIdType, sessionIdLen := sessionLogColumnType(t, db, dialect, "session_id")
		sessionTitleType, sessionTitleLen := sessionLogColumnType(t, db, dialect, "session_title")
		t.Logf("%s fresh schema: session_id=%s(len=%d) session_title=%s(len=%d) index idx_logs_session_id=%v columns=%d indexes=%d",
			dialect, sessionIdType, sessionIdLen, sessionTitleType, sessionTitleLen,
			sessionLogIndexExists(t, db, dialect, "idx_logs_session_id"),
			sessionLogColumnCount(t, db, dialect), sessionLogIndexCount(t, db, dialect))
	})

	t.Run("upgrade, idempotency and session filter", func(t *testing.T) {
		recorder := &migrationSQLRecorder{}
		db := openSessionMatrixDatabase(t, dialect, recorder)

		// Old released schema plus representative legacy rows.
		require.NoError(t, db.AutoMigrate(&legacyLogSession{}))
		assert.NotEmpty(t, recorder.schemaMutations(), "the SQL recorder must observe the fixture's CREATE TABLE, otherwise the idempotency check is vacuous")
		legacyRows := []legacyLogSession{
			{UserId: 1, CreatedAt: 100, Type: LogTypeConsume, ModelName: "m", RequestId: "legacy-1"},
			{UserId: 2, CreatedAt: 200, Type: LogTypeError, ModelName: "m", RequestId: "legacy-2"},
			{UserId: 1, CreatedAt: 300, Type: LogTypeConsume, ModelName: "m", RequestId: "legacy-3"},
		}
		for i := range legacyRows {
			require.NoError(t, db.Create(&legacyRows[i]).Error)
		}
		assert.False(t, db.Migrator().HasColumn(&legacyLogSession{}, "SessionId"), "fixture must start without the session columns")
		assert.False(t, sessionLogIndexExists(t, db, dialect, "idx_logs_session_id"))

		require.NoError(t, db.AutoMigrate(&Log{}))
		requireSessionLogColumns(t, db, dialect)
		sessionIdType, sessionIdLen := sessionLogColumnType(t, db, dialect, "session_id")
		sessionTitleType, sessionTitleLen := sessionLogColumnType(t, db, dialect, "session_title")
		t.Logf("%s upgraded schema: session_id=%s(len=%d) session_title=%s(len=%d) idx_logs_session_id=%v",
			dialect, sessionIdType, sessionIdLen, sessionTitleType, sessionTitleLen,
			sessionLogIndexExists(t, db, dialect, "idx_logs_session_id"))

		var legacyCount int64
		require.NoError(t, db.Model(&Log{}).Where("request_id LIKE ?", "legacy-%").Count(&legacyCount).Error)
		assert.EqualValues(t, 3, legacyCount, "upgrade must keep existing rows")
		var emptySessionCount int64
		require.NoError(t, db.Model(&Log{}).Where("request_id LIKE ? AND session_id = '' AND session_title = ''", "legacy-%").Count(&emptySessionCount).Error)
		assert.EqualValues(t, 3, emptySessionCount, "old rows must default both session columns to the empty string")

		// Two more migrations must be no-ops: same column/index counts and no
		// schema-mutating SQL at all.
		columnsAfterFirst := sessionLogColumnCount(t, db, dialect)
		indexesAfterFirst := sessionLogIndexCount(t, db, dialect)
		t.Logf("%s after first migration: legacy rows=%d with empty session=%d columns=%d indexes=%d",
			dialect, legacyCount, emptySessionCount, columnsAfterFirst, indexesAfterFirst)
		for i := range 2 {
			recorder.reset()
			require.NoError(t, db.AutoMigrate(&Log{}), "migration run %d", i+2)
			assert.Empty(t, recorder.schemaMutations(), "migration run %d must not alter the schema", i+2)
			assert.Equal(t, columnsAfterFirst, sessionLogColumnCount(t, db, dialect), "column count after run %d", i+2)
			assert.Equal(t, indexesAfterFirst, sessionLogIndexCount(t, db, dialect), "index count after run %d", i+2)
			t.Logf("%s migration run %d: ddl=%d columns=%d indexes=%d",
				dialect, i+2, len(recorder.schemaMutations()), sessionLogColumnCount(t, db, dialect), sessionLogIndexCount(t, db, dialect))
		}

		// End-to-end session filter through LogFilter on the migrated table.
		useSessionLogDatabase(t, db, sessionLogDatabaseType(dialect))
		seeded := []Log{
			{UserId: 1, CreatedAt: 500, Type: LogTypeConsume, ModelName: "m", SessionId: "sid-111", SessionTitle: "newapi-upstream-merge"},
			{UserId: 1, CreatedAt: 501, Type: LogTypeConsume, ModelName: "m", SessionId: "sid-222", SessionTitle: "spk-os 巡检 会话"},
			{UserId: 1, CreatedAt: 502, Type: LogTypeConsume, ModelName: "m", SessionId: "sid_333", SessionTitle: "进度 100% 覆盖"},
			{UserId: 1, CreatedAt: 503, Type: LogTypeConsume, ModelName: "m", SessionId: "sid-333", SessionTitle: "进度 100 完成"},
			{UserId: 1, CreatedAt: 504, Type: LogTypeConsume, ModelName: "m", SessionId: "sid-444", SessionTitle: "普通会话"},
		}
		for i := range seeded {
			require.NoError(t, db.Create(&seeded[i]).Error)
		}

		cases := []struct {
			name    string
			keyword string
			wantId  string
			reason  string
		}{
			{"title substring", "upstream-merge", "sid-111", "matches the title"},
			{"session id substring", "sid-11", "sid-111", "matches the id column too"},
			{"Chinese keyword", "巡检", "sid-222", "LIKE must work with multibyte text"},
			{"literal underscore", "sid_333", "sid_333", "underscore is escaped, not a wildcard (sid-333 must not match)"},
			{"literal percent", "100%", "sid_333", "percent is escaped, not a wildcard (row without % must not match)"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				found, total, err := GetAllLogs(LogFilter{Session: tc.keyword}, 0, 20)
				require.NoError(t, err)
				assert.EqualValues(t, 1, total, tc.reason)
				require.Len(t, found, 1)
				assert.Equal(t, tc.wantId, found[0].SessionId, tc.reason)
				t.Logf("%s filter %q: total=%d matched=%s", dialect, tc.keyword, total, found[0].SessionId)
			})
		}

		// 60-byte session ids keep the filter usable in the ordinary request path.
		longId := strings.Repeat("z", 60)
		require.NoError(t, db.Create(&Log{
			UserId: 1, CreatedAt: 600, Type: LogTypeConsume, ModelName: "m",
			SessionId: longId, SessionTitle: "边界会话",
		}).Error)
		found, total, err := GetAllLogs(LogFilter{Session: longId}, 0, 20)
		require.NoError(t, err)
		assert.EqualValues(t, 1, total)
		require.Len(t, found, 1)
		assert.Equal(t, longId, found[0].SessionId)
		t.Logf("%s filter with a 60-byte exact session id: total=%d", dialect, total)

		_, _, err = GetAllLogs(LogFilter{Session: "a"}, 0, 20)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Fuzzy search keywords must be at least 2 characters long")
	})
}
