package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useClaudeSessionTestRoot points the resolver at a temporary projects root
// and isolates the global cache state for the test.
func useClaudeSessionTestRoot(t *testing.T, root string) {
	t.Helper()
	previousRoot := claudeSessionProjectsRoot
	claudeSessionProjectsRoot = root
	previousCache := claudeSessionTitleCache
	claudeSessionTitleCache = map[string]claudeSessionTitleEntry{}
	t.Cleanup(func() {
		claudeSessionProjectsRoot = previousRoot
		claudeSessionTitleCache = previousCache
	})
}

func writeSessionFile(t *testing.T, projectsRoot string, projectDir string, sessionId string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(projectsRoot, projectDir)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, sessionId+".jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
	return path
}

func TestResolveClaudeSessionTitleScansProjectDirs(t *testing.T) {
	root := t.TempDir()
	useClaudeSessionTestRoot(t, root)
	// The munged cwd directory cannot be derived from the request, so both
	// sessions must be found by scanning every project directory.
	writeSessionFile(t, root, "-work-spk-os", "session-a",
		`{"type":"queue-operation","operation":"enqueue"}`,
		`{"type":"custom-title","customTitle":"old title"}`,
		`{"type":"custom-title","customTitle":"newapi-upstream-merge"}`,
	)
	writeSessionFile(t, root, "-root", "session-b",
		`{"type":"agent-name","agentName":"spk-insight"}`,
	)

	assert.Equal(t, "newapi-upstream-merge", resolveClaudeSessionTitle("session-a"))
	assert.Equal(t, "spk-insight", resolveClaudeSessionTitle("session-b"))
}

func TestResolveClaudeSessionTitlePrecedenceAndMissing(t *testing.T) {
	root := t.TempDir()
	useClaudeSessionTestRoot(t, root)
	// agentName is only a fallback: a later custom-title line wins, and a
	// session without any title line resolves empty.
	writeSessionFile(t, root, "-root", "session-both",
		`{"type":"agent-name","agentName":"fallback-name"}`,
		`{"type":"custom-title","customTitle":"real title"}`,
	)
	writeSessionFile(t, root, "-root", "session-plain",
		`{"type":"queue-operation","operation":"enqueue"}`,
	)

	assert.Equal(t, "real title", resolveClaudeSessionTitle("session-both"))
	assert.Equal(t, "", resolveClaudeSessionTitle("session-plain"))
	assert.Equal(t, "", resolveClaudeSessionTitle("missing-session"))
}

func TestClaudeTitleFromFileTailReadsTailOnly(t *testing.T) {
	root := t.TempDir()
	useClaudeSessionTestRoot(t, root)
	padding := strings.Repeat("x", 4096)
	path := writeSessionFile(t, root, "-root", "session-tail",
		padding,
		`{"type":"custom-title","customTitle":"early title"}`,
		padding,
		`{"type":"custom-title","customTitle":"late title"}`,
	)

	assert.Equal(t, "late title", claudeTitleFromFileTail(root, path))

	// A title far beyond the 64KB tail is not visible; that matches the
	// measured placement of title lines near the file end.
	bigPadding := strings.Repeat("x", claudeSessionTailBytes+1024)
	farPath := writeSessionFile(t, root, "-root", "session-far",
		`{"type":"custom-title","customTitle":"out of reach"}`,
		bigPadding,
	)
	assert.Equal(t, "", claudeTitleFromFileTail(root, farPath))

	// Defense in depth: a path outside the projects root is never opened,
	// even if the sanitization above it ever regresses.
	assert.Equal(t, "", claudeTitleFromFileTail(root, filepath.Join(root, "..", "escape.jsonl")))
}

func TestClaudeTitleFromFileTailToleratesFailures(t *testing.T) {
	root := t.TempDir()
	useClaudeSessionTestRoot(t, root)
	assert.Equal(t, "", claudeTitleFromFileTail(root, filepath.Join(root, "no-such-file.jsonl")))

	// Broken JSON lines are skipped instead of failing the whole tail.
	path := writeSessionFile(t, root, "-root", "session-broken",
		`{"type":"custom-title","customTitle":`,
		`{"type":"custom-title","customTitle":"good title"}`,
	)
	assert.Equal(t, "good title", claudeTitleFromFileTail(root, path))
}

func TestClaudeSessionTitleCachesResults(t *testing.T) {
	root := t.TempDir()
	useClaudeSessionTestRoot(t, root)
	path := writeSessionFile(t, root, "-root", "session-cache",
		`{"type":"custom-title","customTitle":"first"}`,
	)

	require.Equal(t, "first", claudeSessionTitle("session-cache"))

	// The cached value is served even after the file changes, until TTL.
	require.NoError(t, os.WriteFile(path, []byte(`{"type":"custom-title","customTitle":"second"}`+"\n"), 0o644))
	assert.Equal(t, "first", claudeSessionTitle("session-cache"))

	// A stale entry (expired TTL) is re-resolved from disk.
	claudeSessionTitleCacheMu.Lock()
	entry := claudeSessionTitleCache["session-cache"]
	entry.expiresAt = time.Now().Add(-time.Second)
	claudeSessionTitleCache["session-cache"] = entry
	claudeSessionTitleCacheMu.Unlock()
	assert.Equal(t, "second", claudeSessionTitle("session-cache"))

	// The negative (no title) result is cached too, so headless sessions do
	// not rescan the projects tree on every request.
	assert.Equal(t, "", claudeSessionTitle("headless-session"))
	claudeSessionTitleCacheMu.Lock()
	negative, cached := claudeSessionTitleCache["headless-session"]
	claudeSessionTitleCacheMu.Unlock()
	require.True(t, cached)
	assert.Equal(t, "", negative.title)

	claudeSessionTitleCacheMu.Lock()
	count := len(claudeSessionTitleCache)
	claudeSessionTitleCacheMu.Unlock()
	require.Equal(t, 2, count)
}

func TestClaudeSessionMiddlewareSetsContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	root := t.TempDir()
	useClaudeSessionTestRoot(t, root)
	writeSessionFile(t, root, "-work-spk-os-soft-basic-new-api", "sid-1",
		`{"type":"custom-title","customTitle":"newapi-session-title"}`,
	)

	handler := ClaudeSessionMiddleware()
	run := func(headers map[string]string) *gin.Context {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		for name, value := range headers {
			ctx.Request.Header.Set(name, value)
		}
		handler(ctx)
		return ctx
	}

	withTitle := run(map[string]string{"X-Claude-Code-Session-Id": "sid-1"})
	assert.Equal(t, "sid-1", withTitle.GetString("_claude_session_id"))
	assert.Equal(t, "newapi-session-title", withTitle.GetString("_claude_session_title"))

	// The X-Session-Id alias works and a missing title stays empty.
	aliased := run(map[string]string{"X-Session-Id": "sid-alias"})
	assert.Equal(t, "sid-alias", aliased.GetString("_claude_session_id"))
	assert.Equal(t, "", aliased.GetString("_claude_session_title"))

	// Without a session id the middleware does nothing.
	plain := run(nil)
	assert.Equal(t, "", plain.GetString("_claude_session_id"))
	assert.Equal(t, "", plain.GetString("_claude_session_title"))
}

func TestClaudeSessionMiddlewareTruncatesOversizedSessionId(t *testing.T) {
	gin.SetMode(gin.TestMode)
	root := t.TempDir()
	useClaudeSessionTestRoot(t, root)
	// The on-disk file is named by the truncated id, proving the middleware
	// looks up (and stores) the same value that gets persisted.
	truncated := strings.Repeat("s", 64)
	writeSessionFile(t, root, "-root", truncated,
		`{"type":"custom-title","customTitle":"truncated title"}`,
	)

	handler := ClaudeSessionMiddleware()
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx.Request.Header.Set("X-Claude-Code-Session-Id", truncated+"-overflow-200-bytes")
	handler(ctx)

	assert.Equal(t, truncated, ctx.GetString("_claude_session_id"))
	assert.Equal(t, "truncated title", ctx.GetString("_claude_session_title"))
}

func TestClaudeSessionMiddlewareConcurrentRequests(t *testing.T) {
	gin.SetMode(gin.TestMode)
	root := t.TempDir()
	useClaudeSessionTestRoot(t, root)
	writeSessionFile(t, root, "-root", "sid-cc",
		`{"type":"custom-title","customTitle":"cc title"}`,
	)
	writeSessionFile(t, root, "-root", "sid-headless",
		`{"type":"queue-operation","operation":"enqueue"}`,
	)

	handler := ClaudeSessionMiddleware()
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sessionId := "sid-cc"
			if i%2 == 0 {
				sessionId = "sid-headless"
			}
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			ctx.Request.Header.Set("X-Claude-Code-Session-Id", sessionId)
			handler(ctx)
			assert.Equal(t, sessionId, ctx.GetString("_claude_session_id"))
		}(i)
	}
	wg.Wait()
}

// TestResolveClaudeSessionTitleRejectsTraversalIds pins the R1-DEF-4 fix: any
// session id outside [A-Za-z0-9_-] (or longer than claudeSessionIdMaxLen)
// resolves as no-title without touching the filesystem.
func TestResolveClaudeSessionTitleRejectsTraversalIds(t *testing.T) {
	// The root does not exist: a lookup that tried to read a file would have
	// had to traverse out of it, and any hit proves the guard was skipped.
	useClaudeSessionTestRoot(t, filepath.Join(t.TempDir(), "does", "not", "exist"))

	malicious := []string{
		"../../../../etc/passwd",
		"../../../.claude/settings",
		"foo/bar",
		"foo..bar",
		"..",
		"a%2e%2e",
		"a b",
		"a\\b",
		"a\x00b",
		strings.Repeat("a", claudeSessionIdMaxLen+1),
	}
	for _, sessionId := range malicious {
		assert.Equal(t, "", resolveClaudeSessionTitle(sessionId), "session id %q", sessionId)
	}

	// A valid UUID-shaped id is unaffected (root missing => still empty, but
	// only after the guard passed it through to the lookup).
	assert.Equal(t, "", resolveClaudeSessionTitle("6f9c1b2e-4d3a-4c8f-9e21-0a7b3d5f8c11"))

	root := t.TempDir()
	useClaudeSessionTestRoot(t, root)
	writeSessionFile(t, root, "-root", "6f9c1b2e-4d3a-4c8f-9e21-0a7b3d5f8c11",
		`{"type":"custom-title","customTitle":"uuid title"}`,
	)
	assert.Equal(t, "uuid title", resolveClaudeSessionTitle("6f9c1b2e-4d3a-4c8f-9e21-0a7b3d5f8c11"))
}

// TestValidClaudeSessionId covers the traversal guard directly.
func TestValidClaudeSessionId(t *testing.T) {
	assert.True(t, validClaudeSessionId("abc-DEF_123"))
	assert.True(t, validClaudeSessionId(strings.Repeat("a", claudeSessionIdMaxLen)))
	assert.False(t, validClaudeSessionId(""))
	assert.False(t, validClaudeSessionId(strings.Repeat("a", claudeSessionIdMaxLen+1)))
	for _, id := range []string{"a/b", `a\b`, "..", "a.b", "a b", "a%b", "a\x00b", "会"} {
		assert.False(t, validClaudeSessionId(id), "id %q", id)
	}
}

// TestClaudeSessionTitleCacheEvictsExpiredFirst pins the R1-DEF-6 fix: a full
// cache drops expired entries instead of resetting wholesale, so live entries
// keep serving without a disk rescan.
func TestClaudeSessionTitleCacheEvictsExpiredFirst(t *testing.T) {
	root := t.TempDir()
	useClaudeSessionTestRoot(t, root)
	writeSessionFile(t, root, "-root", "live-session",
		`{"type":"custom-title","customTitle":"live title"}`,
	)
	writeSessionFile(t, root, "-root", "refresh-session",
		`{"type":"custom-title","customTitle":"refresh title"}`,
	)

	require.Equal(t, "live title", claudeSessionTitle("live-session"))
	require.Equal(t, "refresh title", claudeSessionTitle("refresh-session"))
	writeSessionFile(t, root, "-root", "third-session",
		`{"type":"custom-title","customTitle":"third title"}`,
	)

	claudeSessionTitleCacheMu.Lock()
	// Fill the cache to capacity with already-expired filler entries, so the
	// next insert triggers the eviction branch.
	now := time.Now()
	for len(claudeSessionTitleCache) < claudeSessionTitleCacheCapacity {
		claudeSessionTitleCache[fmt.Sprintf("expired-%d", len(claudeSessionTitleCache))] = claudeSessionTitleEntry{
			title:     "stale",
			expiresAt: now.Add(-time.Minute),
		}
	}
	require.Equal(t, claudeSessionTitleCacheCapacity, len(claudeSessionTitleCache))
	claudeSessionTitleCacheMu.Unlock()

	// The insert at capacity evicts the expired fillers, not the live entries.
	assert.Equal(t, "third title", claudeSessionTitle("third-session"))

	claudeSessionTitleCacheMu.Lock()
	count := len(claudeSessionTitleCache)
	_, liveCached := claudeSessionTitleCache["live-session"]
	claudeSessionTitleCacheMu.Unlock()
	assert.Less(t, count, claudeSessionTitleCacheCapacity, "expired entries must be dropped, not kept")
	assert.True(t, liveCached, "the live entry must survive the eviction pass")
	assert.Equal(t, "live title", claudeSessionTitle("live-session"))

	// A cache whose every entry is live still resets at capacity, keeping the
	// map bounded.
	claudeSessionTitleCacheMu.Lock()
	for key, entry := range claudeSessionTitleCache {
		entry.expiresAt = now.Add(time.Hour)
		claudeSessionTitleCache[key] = entry
	}
	for i := 0; len(claudeSessionTitleCache) < claudeSessionTitleCacheCapacity; i++ {
		claudeSessionTitleCache[fmt.Sprintf("live-filler-%d", i)] = claudeSessionTitleEntry{
			title:     "live filler",
			expiresAt: now.Add(time.Hour),
		}
	}
	require.Equal(t, claudeSessionTitleCacheCapacity, len(claudeSessionTitleCache))
	claudeSessionTitleCacheMu.Unlock()
	assert.Equal(t, "live title", claudeSessionTitle("live-session"))
}

func TestModelSessionIdFromGinFallbacksToHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	ctx.Request.Header.Set("X-Claude-Code-Session-Id", " header-sid ")

	// The middleware value wins over headers.
	assert.Equal(t, "header-sid", model.SessionIdFromGin(ctx))
	ctx.Set("_claude_session_id", "middleware-sid")
	assert.Equal(t, "middleware-sid", model.SessionIdFromGin(ctx))
}
