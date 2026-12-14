package gateway

import (
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// sessionAvoidStore remembers session -> provider+model pairs where a probe
// proved the channel healthy but the session kept failing. Selection paths
// treat these as a soft preference: avoided
// candidates are demoted, never removed outright, so a session still has a
// fallback when every candidate is avoided.
type sessionAvoidStore struct {
	mu      sync.RWMutex
	entries map[string]time.Time
}

var sessionAvoid = &sessionAvoidStore{entries: map[string]time.Time{}}

func sessionAvoidKey(sessionId, providerId, model string) string {
	return sessionId + "\x00" + providerId + "\x00" + model
}

// SetSessionAvoid marks (sessionId, providerId, model) as avoided until now+ttl.
// No-op for an empty session id.
func SetSessionAvoid(sessionId, providerId, model string, ttl time.Duration) {
	if sessionId == "" {
		return
	}
	if ttl <= 0 {
		ttl = time.Duration(defaultSessionAvoidTTL) * time.Second
	}
	key := sessionAvoidKey(sessionId, providerId, model)
	sessionAvoid.mu.Lock()
	sessionAvoid.entries[key] = nowFunc().Add(ttl)
	sessionAvoid.mu.Unlock()
}

// IsSessionAvoided reports whether the session should prefer another
// provider+model. Expired entries are deleted lazily.
func IsSessionAvoided(sessionId, providerId, model string) bool {
	if sessionId == "" {
		return false
	}
	key := sessionAvoidKey(sessionId, providerId, model)
	sessionAvoid.mu.RLock()
	until, ok := sessionAvoid.entries[key]
	sessionAvoid.mu.RUnlock()
	if !ok {
		return false
	}
	if nowFunc().After(until) {
		sessionAvoid.mu.Lock()
		if cur, exists := sessionAvoid.entries[key]; exists && nowFunc().After(cur) {
			delete(sessionAvoid.entries, key)
		}
		sessionAvoid.mu.Unlock()
		return false
	}
	return true
}

// ClearSessionAvoid removes the avoidance entry for one pair.
func ClearSessionAvoid(sessionId, providerId, model string) {
	if sessionId == "" {
		return
	}
	sessionAvoid.mu.Lock()
	delete(sessionAvoid.entries, sessionAvoidKey(sessionId, providerId, model))
	sessionAvoid.mu.Unlock()
}

// ClearSessionAvoidStore resets all entries, intended for tests.
func ClearSessionAvoidStore() {
	sessionAvoid.mu.Lock()
	sessionAvoid.entries = map[string]time.Time{}
	sessionAvoid.mu.Unlock()
}

// contextSessionId returns ExtractSessionId(c) when the context carries a
// request; bare test contexts without a request yield "".
func contextSessionId(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	return ExtractSessionId(c)
}
