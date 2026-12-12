package service

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
)

// Claude Code session title resolution.
//
// Claude Code stores each session as <sessionId>.jsonl under
// ~/.claude/projects/<munged-cwd>/. The munged directory name cannot be
// derived from the request, so the session file is located by scanning all
// project directories. Title lines are standalone JSON lines of the form
// {"type":"custom-title","customTitle":"..."} or {"type":"agent-name",
// "agentName":"..."}; the last occurrence wins, and customTitle takes
// precedence over agentName. All failures (missing root, missing file, read
// or parse errors) silently yield an empty title: this is enrichment, never
// a request-blocking step.

const (
	// claudeSessionTailBytes is how much of the session file is read. The last
	// title line observed in real session files sits well within 64KB of the
	// end, so the tail is enough without loading multi-MB transcripts.
	claudeSessionTailBytes = 64 * 1024

	// claudeSessionTitleMaxRunes caps the stored title. 实测 189 个有标题会话
	// 最大 46 rune；255 只是 varchar(255) 列宽上限的守卫。The cap is in
	// runes, not bytes: MySQL varchar(255) and PostgreSQL character
	// varying(255) both count characters (not bytes), so 255 runes always fit;
	// SQLite has no width limit at all. utf8mb4 is byte-level storage,
	// irrelevant to the character-count limit.
	claudeSessionTitleMaxRunes = 255

	// claudeSessionTitleCacheTTL is how long a resolved title (or the
	// negative "no title" result) is reused, so a /rename shows up without
	// per-request disk scans.
	claudeSessionTitleCacheTTL = 60 * time.Second

	// claudeSessionTitleCacheCapacity bounds the cache; when reached, expired
	// entries are dropped first and only an all-live full cache resets the
	// map, so active sessions are not periodically rescanned from disk.
	claudeSessionTitleCacheCapacity = 4096

	// claudeSessionIdMaxLen caps the session id accepted for file lookup.
	// Real Claude Code session ids are UUID-shaped; longer ids cannot exist
	// on disk, so they resolve as no-title without touching the filesystem.
	claudeSessionIdMaxLen = 64
)

var (
	// claudeSessionProjectsRoot is the Claude projects directory to scan.
	// Swapped in tests; resolved from the home directory on first use.
	claudeSessionProjectsRoot     string
	claudeSessionProjectsRootOnce sync.Once

	claudeSessionTitleCacheMu sync.Mutex
	claudeSessionTitleCache   = map[string]claudeSessionTitleEntry{}
)

type claudeSessionTitleEntry struct {
	title     string
	expiresAt time.Time
}

func claudeProjectsRoot() string {
	claudeSessionProjectsRootOnce.Do(func() {
		if claudeSessionProjectsRoot != "" {
			return
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return
		}
		claudeSessionProjectsRoot = filepath.Join(home, ".claude", "projects")
	})
	return claudeSessionProjectsRoot
}

// ClaudeSessionMiddleware resolves the Claude Code session title for relay
// requests and stores both the session id and the title in the gin context so
// the consume/error log writers persist them. It only runs when the request
// carries a session id header, and every failure leaves the context values
// empty — it never aborts or delays the request beyond one cached lookup.
//
// The session id comes from model.SessionIdFromGin, which truncates it to the
// varchar(64) column width. The same truncated value is stored in the context,
// used for the file/cache lookups, and later persisted, so the file lookup and
// the stored id can never disagree.
func ClaudeSessionMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		sessionId := model.SessionIdFromGin(c)
		if sessionId == "" {
			c.Next()
			return
		}
		c.Set("_claude_session_id", sessionId)
		if title := claudeSessionTitle(sessionId); title != "" {
			c.Set("_claude_session_title", truncateRunes(title, claudeSessionTitleMaxRunes))
		}
		c.Next()
	}
}

// claudeSessionTitle returns the cached title for sessionId, resolving and
// caching it (including the negative no-title result) when absent or stale.
func claudeSessionTitle(sessionId string) string {
	now := time.Now()
	claudeSessionTitleCacheMu.Lock()
	if entry, ok := claudeSessionTitleCache[sessionId]; ok && now.Before(entry.expiresAt) {
		claudeSessionTitleCacheMu.Unlock()
		return entry.title
	}
	claudeSessionTitleCacheMu.Unlock()

	title := resolveClaudeSessionTitle(sessionId)

	claudeSessionTitleCacheMu.Lock()
	if len(claudeSessionTitleCache) >= claudeSessionTitleCacheCapacity {
		// Drop expired entries first so a busy but mostly-stale cache does not
		// reset the whole map; only an all-live full cache resets, trading a
		// one-time full rescan for a bounded map (no LRU dependency).
		for key, entry := range claudeSessionTitleCache {
			if !now.Before(entry.expiresAt) {
				delete(claudeSessionTitleCache, key)
			}
		}
		if len(claudeSessionTitleCache) >= claudeSessionTitleCacheCapacity {
			claudeSessionTitleCache = map[string]claudeSessionTitleEntry{}
		}
	}
	claudeSessionTitleCache[sessionId] = claudeSessionTitleEntry{
		title:     title,
		expiresAt: now.Add(claudeSessionTitleCacheTTL),
	}
	claudeSessionTitleCacheMu.Unlock()
	return title
}

// validClaudeSessionId reports whether sessionId is safe to use as a file
// name under the projects root: only [A-Za-z0-9_-] and at most
// claudeSessionIdMaxLen bytes. The check is a hand-written loop (not a
// regexp): the id is short ASCII, so a per-byte scan avoids both the regexp
// compile and per-request match overhead. This is the primary path-traversal
// guard (R1-DEF-4): anything containing '/', '\', '..', '%', whitespace,
// control characters, NUL, or an oversized value resolves as no-title without
// reading any file.
func validClaudeSessionId(sessionId string) bool {
	if sessionId == "" || len(sessionId) > claudeSessionIdMaxLen {
		return false
	}
	for i := range len(sessionId) {
		b := sessionId[i]
		switch {
		case b >= 'a' && b <= 'z':
		case b >= 'A' && b <= 'Z':
		case b >= '0' && b <= '9':
		case b == '-' || b == '_':
		default:
			return false
		}
	}
	return true
}

// resolveClaudeSessionTitle scans the Claude project directories for
// <sessionId>.jsonl and extracts the last title from its tail.
func resolveClaudeSessionTitle(sessionId string) string {
	if !validClaudeSessionId(sessionId) {
		return ""
	}
	root := claudeProjectsRoot()
	if root == "" {
		return ""
	}
	dirs, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	for _, dir := range dirs {
		if !dir.IsDir() {
			continue
		}
		path := filepath.Join(root, dir.Name(), sessionId+".jsonl")
		if title := claudeTitleFromFileTail(root, path); title != "" {
			return title
		}
	}
	return ""
}

// claudeTitleFromFileTail reads the file tail and returns the last
// customTitle, falling back to the last agentName. Empty when the file does
// not exist or holds neither line.
//
// root is the projects root the path must stay inside: a defense-in-depth
// check on top of validClaudeSessionId, in case the join ever regresses and
// the cleaned path escapes root again.
func claudeTitleFromFileTail(root string, path string) string {
	if root != "" && !strings.HasPrefix(path, root+string(os.PathSeparator)) {
		return ""
	}
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()

	tail := make([]byte, claudeSessionTailBytes)
	read, err := file.ReadAt(tail, claudeTailOffset(path))
	if read <= 0 && err != nil {
		return ""
	}
	return lastClaudeTitle(tail[:read])
}

// claudeTailOffset returns the ReadAt offset that keeps the last
// claudeSessionTailBytes bytes of the file, or 0 for smaller files.
func claudeTailOffset(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return max(info.Size()-claudeSessionTailBytes, 0)
}

// lastClaudeTitle extracts the last title line from a raw session tail.
// Lines cut at the tail boundary are ignored: the title lines are short, so a
// full title never straddles the boundary in practice.
func lastClaudeTitle(tail []byte) string {
	customTitle, agentName := "", ""
	for line := range strings.SplitSeq(string(tail), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var parsed struct {
			Type        string `json:"type"`
			CustomTitle string `json:"customTitle"`
			AgentName   string `json:"agentName"`
		}
		if err := common.Unmarshal([]byte(line), &parsed); err != nil {
			continue
		}
		switch parsed.Type {
		case "custom-title":
			customTitle = parsed.CustomTitle
		case "agent-name":
			agentName = parsed.AgentName
		}
	}
	if customTitle != "" {
		return customTitle
	}
	return agentName
}

// truncateRunes keeps the first max runes of value.
func truncateRunes(value string, max int) string {
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}
