package service

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	gwconfig "github.com/QuantumNous/new-api/service/gateway"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mkContentEntry(rid string) *ContentLogEntry {
	return &ContentLogEntry{RequestID: rid, ModelName: "m"}
}

// requireCmd skips the test when an external scan tool is missing from PATH.
// The production runtime image (debian:bookworm-slim) ships grep and zgrep via
// essential packages; alpine-based test containers may lack zgrep.
func requireCmd(t *testing.T, cmds ...string) {
	t.Helper()
	for _, c := range cmds {
		if _, err := exec.LookPath(c); err != nil {
			t.Skipf("%s not in PATH, skipping (production image ships it)", c)
		}
	}
}

func writeContentEntries(t *testing.T, path string, entries ...*ContentLogEntry) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	for _, e := range entries {
		data, err := common.Marshal(e)
		require.NoError(t, err)
		_, err = f.Write(append(data, '\n'))
		require.NoError(t, err)
	}
}

// parseContentLogEntry must pick the line whose request_id matches exactly,
// ignoring other matched lines (e.g. the prefix appearing in a response body).
func TestParseContentLogEntry_PicksExactRequestId(t *testing.T) {
	other, _ := common.Marshal(mkContentEntry("other"))
	target, _ := common.Marshal(mkContentEntry("target"))
	out := bytes.Join([][]byte{other, target}, []byte("\n"))

	got := parseContentLogEntry(out, "target")
	require.NotNil(t, got)
	assert.Equal(t, "target", got.RequestID)

	// No matching request_id among the lines.
	assert.Nil(t, parseContentLogEntry(out, "missing"))
}

// Regression for the "content log not found after a long wait" bug:
// a bufio.Scanner capped at 10MB aborted on the 11MB line and never reached
// the target entry later in the file. grep has no per-line limit, so it must
// skip the oversized line and find the target.
func TestScanFileForRequestID_FindsEntryAfterOversizedLine(t *testing.T) {
	requireCmd(t, "grep")
	big := mkContentEntry("other")
	big.UpstreamResponse = &HttpMessage{Body: strings.Repeat("x", 11*1024*1024)}
	target := mkContentEntry("target-rid")

	dir := t.TempDir()
	path := filepath.Join(dir, "20260807-080317.516.log")
	writeContentEntries(t, path, big, target)

	prefix := []byte(`"request_id":"target-rid"`)
	got := scanFileForRequestID(path, prefix, "target-rid")
	require.NotNil(t, got)
	assert.Equal(t, "target-rid", got.RequestID)
}

// queryByTimestamp must include gzip-archived .log.gz files as candidates
// Regression for the "content log not found" caused by a binary-poisoned log
// file: one entry corrupted with raw NUL bytes (a torn 4KB write on the
// vboxsf-backed log share) makes GNU grep classify the whole file as binary
// and print "binary file matches" instead of the matched lines. scan must use
// grep -a so entries in that file remain findable.
func TestScanFileForRequestID_FindsEntryInNulPoisonedFile(t *testing.T) {
	requireCmd(t, "grep")
	poisoned, err := common.Marshal(mkContentEntry("poisoned-rid"))
	require.NoError(t, err)
	// Inject raw NUL bytes so the file is classified as binary by grep.
	poisoned = append(poisoned[:len(poisoned)-1], append(make([]byte, 4096), '}', '\n')...)
	target := mkContentEntry("target-rid")

	dir := t.TempDir()
	path := filepath.Join(dir, "20261009-093524.536.log")
	targetData, err := common.Marshal(target)
	require.NoError(t, err)
	f, err := os.Create(path)
	require.NoError(t, err)
	_, err = f.Write(append(poisoned, append(targetData, '\n')...))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	prefix := []byte(`"request_id":"target-rid"`)
	got := scanFileForRequestID(path, prefix, "target-rid")
	require.NotNil(t, got)
	assert.Equal(t, "target-rid", got.RequestID)
}

// (they share the .log filename timestamp format) and locate an entry that
// has already been rotated and compressed — without scanning every archive.
func TestQueryByTimestamp_FindsEntryInGzArchive(t *testing.T) {
	requireCmd(t, "zgrep")
	const rid = "202608070833195763817808268d9d6rtok6IP2"

	dir := t.TempDir()
	// Archive file timestamped 08:03, request at 08:33 -> falls in the window.
	path := filepath.Join(dir, "20260807-080317.516.log.gz")
	data, err := common.Marshal(mkContentEntry(rid))
	require.NoError(t, err)

	f, err := os.Create(path)
	require.NoError(t, err)
	gw := gzip.NewWriter(f)
	_, err = gw.Write(append(data, '\n'))
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	require.NoError(t, f.Close())

	reqTs, ok := extractRequestIdTimestamp(rid)
	require.True(t, ok)

	cl := &ContentLogger{dir: dir}
	prefix := []byte(`"request_id":"` + rid + `"`)
	got := cl.queryByTimestamp(reqTs, prefix, rid)
	require.NotNil(t, got)
	assert.Equal(t, rid, got.RequestID)
}

// queryByTimestamp must include zstd-archived .log.zst files as candidates.
// Regression guard for the gzip→zstd archive switch: entries written before a
// rotation must stay findable in the new archive format, alongside legacy
// .log.gz files.
func TestQueryByTimestamp_FindsEntryInZstdArchive(t *testing.T) {
	const rid = "202608070833195763817808268d9d6rtok6IP2"

	dir := t.TempDir()
	// Archive file timestamped 08:03, request at 08:33 -> falls in the window.
	path := filepath.Join(dir, "20260807-080317.516.log.zst")
	data, err := common.Marshal(mkContentEntry(rid))
	require.NoError(t, err)

	f, err := os.Create(path)
	require.NoError(t, err)
	zw, err := zstd.NewWriter(f)
	require.NoError(t, err)
	_, err = zw.Write(append(data, '\n'))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())

	reqTs, ok := extractRequestIdTimestamp(rid)
	require.True(t, ok)

	cl := &ContentLogger{dir: dir}
	prefix := []byte(`"request_id":"` + rid + `"`)
	got := cl.queryByTimestamp(reqTs, prefix, rid)
	require.NotNil(t, got)
	assert.Equal(t, rid, got.RequestID)
}

// zstdCompressFile must produce an archive whose decompressed content matches
// the source byte-for-byte (the write-side counterpart of the scan tests).
func TestZstdCompressFile_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "20261009-051835.360.log")
	srcData := append(
		append(bytes.Repeat([]byte("system prompt repeated "), 5000), '\n'),
		append([]byte(`{"request_id":"202610091519453188774708268d9d6gDHqbxWc"}`), '\n')...,
	)
	require.NoError(t, os.WriteFile(srcPath, srcData, 0o644))

	dstPath := srcPath + ".zst"
	require.NoError(t, zstdCompressFile(srcPath, dstPath))

	raw, err := os.ReadFile(dstPath)
	require.NoError(t, err)
	dec, err := zstd.NewReader(bytes.NewReader(raw))
	require.NoError(t, err)
	defer dec.Close()
	out, err := io.ReadAll(dec)
	require.NoError(t, err)
	assert.Equal(t, srcData, out)
	// High-repetition content must compress far below the old gzip ratio.
	assert.Less(t, len(raw), len(srcData)/20)
}

// aggregateStreamBuffer must merge a raw OpenAI chat-completion SSE stream
// into a single aggregated JSON (content + reasoning_content + tool_call
// arguments + usage), never leaving the raw `data:` chunk stream intact. This
// is the regression guard for the oversized-log-line bug: a streaming response
// must be recorded as one merged body after completion.
func TestAggregateStreamBuffer_MergesOpenAIChunks(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{"role":"assistant","content":"Hel"}}]}`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{"content":"lo","reasoning_content":"think"}}]}`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":"}}]}}]}`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"deepseek-v4-flash","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`,
		`: keepalive comment`,
		`data: [DONE]`,
		"",
	}, "\n")

	out := aggregateStreamBuffer([]byte(stream))

	var got map[string]any
	require.NoError(t, common.Unmarshal([]byte(out), &got))
	assert.Equal(t, "chatcmpl-1", got["id"])
	assert.Equal(t, "chat.completion", got["object"])
	assert.Equal(t, "deepseek-v4-flash", got["model"])
	assert.Equal(t, true, got["_aggregated_from_stream"])
	assert.Equal(t, float64(1700000000), got["created"])

	choices := got["choices"].([]any)
	first := choices[0].(map[string]any)
	assert.Equal(t, "stop", first["finish_reason"])
	msg := first["message"].(map[string]any)
	assert.Equal(t, "Hello", msg["content"])

	assert.Equal(t, "think", got["reasoning_content"])
	assert.Equal(t, []any{`{"a":`, `1}`}, got["tool_call_arguments"].([]any))

	usage := got["usage"].(map[string]any)
	assert.Equal(t, float64(5), usage["prompt_tokens"])

	// Sanity: aggregated body must be far smaller than the raw stream.
	assert.Less(t, len(out), len(stream)*2)
}

// aggregateStreamBuffer must never reproduce the raw stream. When the buffer
// is not OpenAI chat-completion format (e.g. Claude `event:` frames), it
// collapses to a bounded summary so the log line stays small regardless of
// upstream format.
func TestAggregateStreamBuffer_NonOpenAISummary(t *testing.T) {
	stream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_1"}}`,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"Hi"}}`,
		"",
	}, "\n")

	out := aggregateStreamBuffer([]byte(stream))

	var got map[string]any
	require.NoError(t, common.Unmarshal([]byte(out), &got))
	assert.Equal(t, true, got["_stream_summary"])
	assert.Nil(t, got["choices"]) // no fake chat-completion shape
	// Summary stays bounded even if raw grew large.
	bigRaw := append([]byte(stream), bytes.Repeat([]byte("event: ping\ndata: {\"type\":\"ping\"}\n"), 1000)...)
	bigOut := aggregateStreamBuffer(bigRaw)
	assert.Less(t, len(bigOut), 2000)
}

// queryByTimestamp must return nil when the entry is outside the candidate
// window, instead of falling back to scan the whole archive.
// TestQueryByTimestamp_FindsEntryAcrossConcurrentWriters 锁定 HA 双写者场景：
// blue/green 共享日志目录、各自持有当前写文件时，请求所在文件的 tsKey 可能
// 比另一写者新开的文件更早（位于 idx-2）。回归根因：窗口曾只向前探 idx-1，
// 导致生产环境 Content Log 详情报 "content log not found"。
func TestQueryByTimestamp_FindsEntryAcrossConcurrentWriters(t *testing.T) {
	requireCmd(t, "grep")
	const rid = "202608070833195763817808268d9d6rtok6IP2"

	dir := t.TempDir()
	// 请求 ts=08:33。并发写者的文件 tsKey 更晚（08:40）且不包含该请求；
	// 真正的入口在 tsKey 更早的 08:20 文件里。
	writeContentEntries(t, filepath.Join(dir, "20260807-082000.000.log"), mkContentEntry(rid))
	writeContentEntries(t, filepath.Join(dir, "20260807-084000.000.log"), mkContentEntry("other-writer"))

	reqTs, ok := extractRequestIdTimestamp(rid)
	require.True(t, ok)

	cl := &ContentLogger{dir: dir}
	prefix := []byte(`"request_id":"` + rid + `"`)
	got := cl.queryByTimestamp(reqTs, prefix, rid)
	require.NotNil(t, got)
	assert.Equal(t, rid, got.RequestID)
}

func TestQueryByTimestamp_ReturnsNilOutsideWindow(t *testing.T) {
	requireCmd(t, "grep")
	const rid = "202608070833195763817808268d9d6rtok6IP2"

	dir := t.TempDir()
	// A file from a much earlier day holding an unrelated entry.
	writeContentEntries(t, filepath.Join(dir, "20260801-000000.000.log"), mkContentEntry("unrelated"))

	reqTs, ok := extractRequestIdTimestamp(rid)
	require.True(t, ok)

	cl := &ContentLogger{dir: dir}
	prefix := []byte(`"request_id":"` + rid + `"`)
	assert.Nil(t, cl.queryByTimestamp(reqTs, prefix, rid))
}

// --- 多目录路由（网关 yaml logs 段）-------------------------------------
//
// 测试注册表隔离：swapContentLoggerRegistry 把全局注册表/默认目录实例换成
// 测试私有副本，测试结束恢复，避免污染其他用例。

func swapContentLoggerRegistry(t *testing.T, defDir string) {
	t.Helper()
	contentLoggerMu.Lock()
	savedGlobal := globalContentLogger
	savedRegistry := contentLoggerRegistry
	require.NoError(t, os.MkdirAll(defDir, 0o755))
	globalContentLogger = &ContentLogger{dir: defDir, maxSize: int64(DefaultMaxSizeMB) * 1024 * 1024}
	contentLoggerRegistry = map[string]*ContentLogger{defDir: globalContentLogger}
	contentLoggerMu.Unlock()
	t.Cleanup(func() {
		contentLoggerMu.Lock()
		globalContentLogger = savedGlobal
		contentLoggerRegistry = savedRegistry
		contentLoggerMu.Unlock()
	})
}

// setGatewayContentLogRoutes 用 SetConfig 注入 logs 段配置（gateway 包测试
// 专用钩子，生产代码经 SaveConfig 热载）。
func setGatewayContentLogRoutes(t *testing.T, yamlText string) {
	t.Helper()
	cfg, err := gwconfig.ParseAndValidate(yamlText)
	require.NoError(t, err)
	gwconfig.SetConfig(cfg)
	t.Cleanup(func() { gwconfig.SetConfig(nil) })
}

// TestContentLoggerFor_RoutesByNameAndType 锁定路由优先级：先精确渠道名、
// 再渠道类型、未命中回落默认目录；命中目录惰性创建。
func TestContentLoggerFor_RoutesByNameAndType(t *testing.T) {
	defDir := filepath.Join(t.TempDir(), "default")
	routedDir := filepath.Join(t.TempDir(), "routed")
	typeDir := filepath.Join(t.TempDir(), "by-type")
	swapContentLoggerRegistry(t, defDir)
	setGatewayContentLogRoutes(t, `llm_gateway:
  default:
    version: "1.0"
    enabled: true
providers:
  zen:
    name: zen
    url: https://api.zen.example/v1
    key: sk-aaa
    order: 1
    models:
      - name: chat
        model: zen-large
        order: 1
logs:
  channel_dirs:
    - deveco=`+routedDir+`
    - type:60=`+typeDir+`
`)

	assert.Equal(t, routedDir, ContentLoggerFor("deveco", 1).dir, "名称精确匹配优先")
	assert.Equal(t, typeDir, ContentLoggerFor("other", 60).dir, "未命中名称时按类型匹配")
	assert.Equal(t, defDir, ContentLoggerFor("other", 1).dir, "全部未命中回落默认目录")
	for _, d := range []string{routedDir, typeDir} {
		info, err := os.Stat(d)
		require.NoError(t, err, "命中目录必须被惰性创建")
		assert.True(t, info.IsDir())
	}
}

// TestRecordContentLog_MultiDirWriteAndQuery 锁定端到端行为：按名称规则路由
// 的请求写入独立目录、未命中的写默认目录；QueryContentLog 在两个目录都能
// 查回各自条目。
func TestRecordContentLog_MultiDirWriteAndQuery(t *testing.T) {
	requireCmd(t, "grep")
	defDir := filepath.Join(t.TempDir(), "default")
	routedDir := filepath.Join(t.TempDir(), "routed")
	swapContentLoggerRegistry(t, defDir)
	setGatewayContentLogRoutes(t, `llm_gateway:
  default:
    version: "1.0"
    enabled: true
providers:
  zen:
    name: zen
    url: https://api.zen.example/v1
    key: sk-aaa
    order: 1
    models:
      - name: chat
        model: zen-large
        order: 1
logs:
  channel_dirs:
    - deveco=`+routedDir+`
`)

	savedEnabled := common.ContentLogEnabled
	common.ContentLogEnabled = true
	t.Cleanup(func() { common.ContentLogEnabled = savedEnabled })

	now := time.Now().UTC()
	// request_id 形如 YYYYMMDDHHmmSS + 9 位纳秒 + 尾巴（>=17 字符）。
	ridRouted := now.Format("20060102150405") + "000000001-routed"
	ridDefault := now.Format("20060102150405") + "000000002-default"

	RecordContentLog(mkContentEntry(ridRouted), "deveco", 60)
	RecordContentLog(mkContentEntry(ridDefault), "other", 1)

	// 路由目录与默认目录各恰好落一个新格式 .log 文件（文件名含毫秒时间戳，
	// 两次写入不要求同名，避免同毫秒竞争导致 flaky）。
	routedFiles := listContentLogFiles(t, routedDir)
	require.Len(t, routedFiles, 1, "路由目录恰好一个 .log 文件")
	defFiles := listContentLogFiles(t, defDir)
	require.Len(t, defFiles, 1, "默认目录恰好一个 .log 文件")

	got, err := QueryContentLog(ridRouted)
	require.NoError(t, err)
	require.NotNil(t, got, "路由目录条目必须能查回")
	assert.Equal(t, ridRouted, got.RequestID)

	got, err = QueryContentLog(ridDefault)
	require.NoError(t, err)
	require.NotNil(t, got, "默认目录条目必须能查回")
	assert.Equal(t, ridDefault, got.RequestID)
}

// listContentLogFiles 返回目录里所有新格式内容日志文件名。
func listContentLogFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		if !e.IsDir() && contentLogFileRe.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return names
}

// TestMigrateOldLogs_MovesFilesToCurrentDefault 锁定启动迁移契约：旧目录下
// 的文件搬到当前默认目录（globalContentLogger.dir，即 env/常量解析后的值），
// 已存在的同名文件不覆盖，子目录跳过。
func TestMigrateOldLogs_MovesFilesToCurrentDefault(t *testing.T) {
	defDir := t.TempDir()
	oldDir := t.TempDir()
	swapContentLoggerRegistry(t, defDir)

	name := "20260807-080317.516.log"
	require.NoError(t, os.WriteFile(filepath.Join(oldDir, name), []byte("old-content\n"), 0o644))
	// 已存在同名文件：必须跳过（不覆盖），旧文件原样保留。
	keptName := "20260807-090000.000.log"
	require.NoError(t, os.WriteFile(filepath.Join(oldDir, keptName), []byte("old\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(defDir, keptName), []byte("new\n"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(oldDir, "subdir"), 0o755))

	migrateOldLogs(oldDir)

	assert.FileExists(t, filepath.Join(defDir, name), "旧目录文件必须搬到当前默认目录")
	assert.NoFileExists(t, filepath.Join(oldDir, name))
	data, err := os.ReadFile(filepath.Join(defDir, keptName))
	require.NoError(t, err)
	assert.Equal(t, "new\n", string(data), "重名文件不覆盖")
	assert.NoFileExists(t, filepath.Join(defDir, "subdir"), "子目录跳过不迁移")

	// oldDir == newDir 时短路，无副作用。
	before, err := os.ReadDir(defDir)
	require.NoError(t, err)
	migrateOldLogs(defDir)
	after, err := os.ReadDir(defDir)
	require.NoError(t, err)
	assert.Len(t, after, len(before))
}
