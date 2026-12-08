package gateway

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
)

// effectiveMappingRules resolves the rules to apply for the current request:
// the operator's model_name_mapping list and nothing else. An absent list
// means no rule applies — the gateway never rewrites a model name it was not
// configured to rewrite.
func effectiveMappingRules() []string {
	cfg := GetConfig()
	if cfg == nil {
		return nil
	}
	return cfg.ModelNameMapping
}

// splitMappingRule splits a "pattern: replacement" rule on the first colon
// and trims both halves. A rule without a colon yields an empty replacement,
// which validate() rejects at config-save time; this function stays
// defensive so a runtime-loaded bad rule is simply skipped.
func splitMappingRule(rule string) (pattern, replacement string) {
	idx := strings.Index(rule, ":")
	if idx < 0 {
		return strings.TrimSpace(rule), ""
	}
	return strings.TrimSpace(rule[:idx]), strings.TrimSpace(rule[idx+1:])
}

// matchPattern reports whether model matches pattern. A trailing `*` is a
// case-sensitive prefix match; any other pattern is an exact equality match.
func matchPattern(pattern, model string) bool {
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(model, strings.TrimSuffix(pattern, "*"))
	}
	return pattern == model
}

// matchMapping returns rule replacement resolution for model, preserving
// list order so operators can express precedence. Empty replacements are
// treated as no-match. The first matching rule wins and only its chain is
// returned.
func matchMapping(rules []string, model string) (replacement string, ok bool) {
	chain, ok := matchMappingChain(rules, model)
	if !ok || len(chain) == 0 {
		return "", false
	}
	return chain[0], true
}

// matchMappingChain resolves the ordered failover chain of the rule matching
// model. A replacement may be a comma-separated list of time-windowed entries
// ("[01-08]hy4-preview,[09-23]step-5-preview"). The time window is a hard
// constraint on the whole chain, not just its head:
//
//   - the chain starts with the entry whose window covers the current hour;
//   - the bare (windowless) entries follow in config order — they are the
//     failover targets;
//   - an entry whose window does not cover the current hour is excluded
//     entirely (it serves its own hours and must never take load outside
//     them);
//   - when every entry is windowed and none matches, the chain is empty:
//     the rule reports no match, the request is not rewritten, and it fails
//     with no fallback.
//
// Duplicate models are kept once. A plain single-model replacement yields a
// one-element chain.
func matchMappingChain(rules []string, model string) ([]string, bool) {
	for _, rule := range rules {
		pattern, repl := splitMappingRule(rule)
		if pattern == "" || repl == "" {
			continue
		}
		if !matchPattern(pattern, model) {
			continue
		}
		entries, err := parseTimeWindowEntries(repl)
		if err != nil || len(entries) == 0 {
			return []string{repl}, true
		}
		chain := timeWindowChain(entries, timeWindowNowFunc())
		if len(chain) == 0 {
			return nil, false
		}
		return chain, true
	}
	return nil, false
}

// mappingChainContextKey stores the ordered replacement chain in the gin
// context so the gateway strategy layer can expand a mapped request into a
// failover chain. It is a request-scoped value, not a constant.ContextKey.
const mappingChainContextKey = "_gateway_mapping_chain"

// mappingChainModels returns the chain recorded by ModelNameMappingMiddleware
// for this request, or nil.
func mappingChainModels(c *gin.Context) []string {
	if c == nil {
		return nil
	}
	v, ok := c.Get(mappingChainContextKey)
	if !ok {
		return nil
	}
	chain, _ := v.([]string)
	return chain
}

// ModelNameMappingMiddleware rewrites the request body `model` field per the
// configured mapping rules before gateway routing and channel selection. It
// is a new-api-global capability (not gated by GatewayRoutingEnabled) so
// that clients sending alias/prefix model names — e.g. Claude family
// Sonnet/Opus/Haiku — reach a routable model without per-channel
// model_mapping. The rewrite happens early so the downstream distributor
// parses, whitelists, and bills against the mapped name.
//
// Replacement values support the "[HH-HH]model" time-window syntax — the
// active window's model is resolved per request time (see time_window.go).
//
// Register this middleware on relay routes BEFORE GatewayStrategyMiddleware
// and Distribute, so the strategy layer and channel selection both see the
// mapped model. No-op when there is no body `model` field or no rule matches.
func ModelNameMappingMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		rules := effectiveMappingRules()
		if len(rules) == 0 {
			c.Next()
			return
		}
		model := requestedModelFrom(c)
		if model == "" {
			c.Next()
			return
		}
		chain, ok := matchMappingChain(rules, model)
		if !ok || len(chain) == 0 || chain[0] == model {
			c.Next()
			return
		}
		// The remaining models of the chain are the failover targets when the
		// first one fails; the gateway strategy layer turns them into an
		// ordered candidate chain.
		if len(chain) > 1 {
			c.Set(mappingChainContextKey, chain)
		}
		// Preserve the client-supplied source for traceability before
		// rewriting — downstream original_model will hold the mapped name.
		common.SetContextKey(c, constant.ContextKeyModelMappedFrom, model)
		common.SysLog(fmt.Sprintf("gateway: model_name_mapping %q -> %q", model, chain[0]))
		rewriteRequestBodyModel(c, chain[0])
		c.Next()
	}
}
