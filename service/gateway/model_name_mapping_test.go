package gateway

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMatchPattern_PrefixAndExact(t *testing.T) {
	assert.True(t, matchPattern("Sonnet*", "Sonnet-4"), "trailing * is prefix match")
	assert.True(t, matchPattern("Sonnet*", "Sonnet"), "prefix matches bare prefix")
	assert.False(t, matchPattern("Sonnet*", "claude-sonnet-4"), "prefix match is case-sensitive, not contains")
	assert.False(t, matchPattern("Sonnet*", "Opus-4"))
	assert.True(t, matchPattern("gpt-4", "gpt-4"), "no wildcard is exact match")
	assert.False(t, matchPattern("gpt-4", "gpt-4-turbo"))
}

func TestSplitMappingRule(t *testing.T) {
	p, r := splitMappingRule("Sonnet*: glm-5.2")
	assert.Equal(t, "Sonnet*", p)
	assert.Equal(t, "glm-5.2", r)

	// inline no-space form (the user's example syntax)
	p, r = splitMappingRule("Sonnet*:auto-coding")
	assert.Equal(t, "Sonnet*", p)
	assert.Equal(t, "auto-coding", r)

	p, r = splitMappingRule("no-colon")
	assert.Equal(t, "no-colon", p)
	assert.Equal(t, "", r, "no colon -> empty replacement")
}

func TestMatchMapping_FirstWins(t *testing.T) {
	rules := []string{
		"Sonnet-4*: glm-5.3", // more specific first
		"Sonnet*: glm-5.2",
	}
	repl, ok := matchMapping(rules, "Sonnet-4.5")
	require.True(t, ok)
	assert.Equal(t, "glm-5.3", repl, "first matching rule wins")

	repl, ok = matchMapping(rules, "Sonnet-9")
	require.True(t, ok)
	assert.Equal(t, "glm-5.2", repl)

	_, ok = matchMapping(rules, "Opus-4")
	assert.False(t, ok)
}

func TestMatchMapping_SkipsMalformed(t *testing.T) {
	rules := []string{
		"badrule-no-colon", // skipped: empty replacement
		"Sonnet*: glm-5.2",
	}
	repl, ok := matchMapping(rules, "Sonnet-4")
	require.True(t, ok)
	assert.Equal(t, "glm-5.2", repl)
}

func TestEffectiveMappingRules_NoCompiledInDefaults(t *testing.T) {
	// cfg nil -> no rule at all: nothing is compiled into the binary.
	setTestConfig(t, nil)
	assert.Empty(t, effectiveMappingRules())

	// cfg present but field absent (nil) -> still no rule: the gateway must
	// never rewrite a model name it was not configured to rewrite.
	cfg := twoProviderConfig() // has no ModelNameMapping
	setTestConfig(t, cfg)
	assert.Empty(t, effectiveMappingRules())
}

func TestEffectiveMappingRules_OperatorRulesAreAuthoritative(t *testing.T) {
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{"Foo*: bar"}
	setTestConfig(t, cfg)
	rules := effectiveMappingRules()
	assert.Equal(t, []string{"Foo*: bar"}, rules, "operator rules are used verbatim")

	// explicit empty list -> disabled
	cfg.ModelNameMapping = []string{}
	setTestConfig(t, cfg)
	rules = effectiveMappingRules()
	assert.Empty(t, rules)
}

// newMappingContext builds a gin context with the given JSON body and body
// storage initialized, matching what the real middleware chain provides.
func newMappingContext(t *testing.T, body string) *gin.Context {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	storage, err := common.CreateBodyStorage([]byte(body))
	require.NoError(t, err, "CreateBodyStorage")
	c.Set(common.KeyBodyStorage, storage)
	c.Request.Body = io.NopCloser(storage)
	return c
}

func bodyModel(t *testing.T, c *gin.Context) string {
	t.Helper()
	storage, err := common.GetBodyStorage(c)
	require.NoError(t, err, "GetBodyStorage")
	bs, err := storage.Bytes()
	require.NoError(t, err, "Bytes")
	return gjson.GetBytes(bs, "model").String()
}

func TestModelNameMappingMiddleware_RewritesBody(t *testing.T) {
	// Only configured rules rewrite; nothing is compiled in.
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{"Sonnet*: mapped-sonnet"}
	setTestConfig(t, cfg)
	c := newMappingContext(t, `{"model":"Sonnet-4.5","messages":[{"role":"user","content":"hi"}]}`)

	ModelNameMappingMiddleware()(c)

	assert.Equal(t, "mapped-sonnet", bodyModel(t, c), "configured prefix rule should rewrite")
	assert.Equal(t, "Sonnet-4.5", common.GetContextKeyString(c, constant.ContextKeyModelMappedFrom),
		"original name preserved in trace key")

	// messages preserved
	storage, _ := common.GetBodyStorage(c)
	bs, _ := storage.Bytes()
	assert.Equal(t, "hi", gjson.GetBytes(bs, "messages.0.content").String())
}

func TestModelNameMappingMiddleware_UnconfiguredNameUntouched(t *testing.T) {
	// No model_name_mapping configured: a client family name must pass
	// through untouched instead of being routed to a compiled-in model.
	setTestConfig(t, twoProviderConfig())
	c := newMappingContext(t, `{"model":"Haiku-flash","messages":[]}`)
	ModelNameMappingMiddleware()(c)
	assert.Equal(t, "Haiku-flash", bodyModel(t, c))
	_, set := common.GetContextKey(c, constant.ContextKeyModelMappedFrom)
	assert.False(t, set, "trace key must not be set when no rule matched")
}

func TestModelNameMappingMiddleware_MapsToVirtualModel(t *testing.T) {
	// A configured rule may target a capability virtual model.
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{"Haiku*: auto-free-height"}
	setTestConfig(t, cfg)
	c := newMappingContext(t, `{"model":"Haiku-flash","messages":[]}`)
	ModelNameMappingMiddleware()(c)
	assert.Equal(t, "auto-free-height", bodyModel(t, c))
}

func TestModelNameMappingMiddleware_NoMatchNoRewrite(t *testing.T) {
	setTestConfig(t, twoProviderConfig())
	original := `{"model":"deepseek-v4-pro","messages":[]}`
	c := newMappingContext(t, original)
	ModelNameMappingMiddleware()(c)
	assert.Equal(t, "deepseek-v4-pro", bodyModel(t, c))
	_, set := common.GetContextKey(c, constant.ContextKeyModelMappedFrom)
	assert.False(t, set, "trace key must not be set when no rule matched")
}

func TestModelNameMappingMiddleware_DisabledByEmptyList(t *testing.T) {
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{} // operator disabled
	setTestConfig(t, cfg)
	c := newMappingContext(t, `{"model":"Sonnet-4","messages":[]}`)
	ModelNameMappingMiddleware()(c)
	assert.Equal(t, "Sonnet-4", bodyModel(t, c), "empty list disables mapping")
}

func TestModelNameMappingMiddleware_NoModelFieldIsNoop(t *testing.T) {
	setTestConfig(t, twoProviderConfig())
	original := `{"messages":[{"role":"user","content":"hi"}]}`
	c := newMappingContext(t, original)
	ModelNameMappingMiddleware()(c)
	storage, _ := common.GetBodyStorage(c)
	bs, _ := storage.Bytes()
	assert.JSONEq(t, original, string(bs), "body unchanged without a model field")
}

// 档位（effort）支持：model_name_mapping 的条目可带 "(档位)" 后缀，逐条目
// 生效；不写括号即不配置，保持 agent 自己的默认。

func TestParseEffortEntry_StripsSuffixAndKeepsModel(t *testing.T) {
	e, err := parseEffortEntry("hw_glm-5.3(high)")
	require.NoError(t, err)
	assert.Equal(t, "hw_glm-5.3", e.Model, "括号后缀必须从模型名里剥掉，否则路由查无此模型")
	assert.Equal(t, "high", e.Effort)
	assert.False(t, e.hasWindow())

	// 时间窗 + 档位可以组合，窗口仍然解析正确。
	e, err = parseEffortEntry("[01-08]deepseek-v4.1-flash(max)")
	require.NoError(t, err)
	assert.Equal(t, [][2]int{{1, 8}}, e.Windows)
	assert.Equal(t, "deepseek-v4.1-flash", e.Model)
	assert.Equal(t, "max", e.Effort)

	// 大小写与空白容忍，档位归一化为小写。
	e, err = parseEffortEntry("glm-5.3-flash ( XHigh )")
	require.NoError(t, err)
	assert.Equal(t, "glm-5.3-flash", e.Model)
	assert.Equal(t, "xhigh", e.Effort)

	// 全部合法档位。
	for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"} {
		e, err = parseEffortEntry("m(" + effort + ")")
		require.NoError(t, err, effort)
		assert.Equal(t, effort, e.Effort)
	}

	// 没有括号：档位为空，模型名原样。
	e, err = parseEffortEntry("glm-5.3-flash")
	require.NoError(t, err)
	assert.Equal(t, "glm-5.3-flash", e.Model)
	assert.Empty(t, e.Effort)
}

func TestParseEffortEntry_RejectsInvalid(t *testing.T) {
	// 写错的档位必须报错，而不是连括号一起当成模型名去路由。
	for _, bad := range []string{
		"hw_glm-5.3(higher)",
		"hw_glm-5.3()",
		"hw_glm-5.3(1)",
		"(high)", // 缺模型名
		"hw_glm-5.3(high)(low)",
		"hw_glm-5.3(high(2))", // 括号没闭合成一个档位
		"hw_glm-5.3((high))",
		"hw_glm-5.3(high", // 缺右括号
		"hw_glm-5.3)high",
	} {
		_, err := parseEffortEntry(bad)
		assert.Error(t, err, bad)
	}
}

func TestParseTimeWindowEntry_KeepsLiteralModelName(t *testing.T) {
	// capability/alias 列表不认档位：模型名保持字面，不悄悄改掉路由目标。
	e, err := parseTimeWindowEntry("vendor/model(v2)")
	require.NoError(t, err)
	assert.Equal(t, "vendor/model(v2)", e.Model)
	assert.Empty(t, e.Effort)
}

func TestMatchMappingChain_StripsEffortFromModels(t *testing.T) {
	setHour(t, 12)
	chain, ok := matchMappingChain([]string{"agent-coder:hw_glm-5.3(high),glm-5.3-flash"}, "agent-coder")
	require.True(t, ok)
	assert.Equal(t, []string{"hw_glm-5.3", "glm-5.3-flash"}, chain,
		"链上的成员是纯模型名，括号档位不参与路由与去重")
}

func TestMatchMappingEntries_PerEntryEffort(t *testing.T) {
	setHour(t, 12)
	entries, ok := matchMappingEntries([]string{"agent-coder:hw_glm-5.3(high),glm-5.3-flash"}, "agent-coder")
	require.True(t, ok)
	require.Len(t, entries, 2)
	assert.Equal(t, "hw_glm-5.3", entries[0].Model)
	assert.Equal(t, "high", entries[0].Effort)
	assert.Equal(t, "glm-5.3-flash", entries[1].Model)
	assert.Empty(t, entries[1].Effort, "没写括号的 failover 目标不配置档位")
}

func TestMatchMappingEntries_TimeWindowKeepsEffort(t *testing.T) {
	rules := []string{"agent-x:[01-07]night-model(low),day-model(high)"}

	setHour(t, 3)
	entries, ok := matchMappingEntries(rules, "agent-x")
	require.True(t, ok)
	require.Len(t, entries, 2)
	assert.Equal(t, "night-model", entries[0].Model)
	assert.Equal(t, "low", entries[0].Effort)
	assert.Equal(t, "day-model", entries[1].Model)
	assert.Equal(t, "high", entries[1].Effort, "failover 目标带自己的档位")

	// 窗外：带窗条目整条排除，链只剩裸条目及其档位。
	setHour(t, 12)
	entries, ok = matchMappingEntries(rules, "agent-x")
	require.True(t, ok)
	require.Len(t, entries, 1)
	assert.Equal(t, "day-model", entries[0].Model)
	assert.Equal(t, "high", entries[0].Effort)
}

func TestMatchMappingEntries_DedupeByModelName(t *testing.T) {
	setHour(t, 12)
	// 同一模型出现两次（一次带档位一次不带）：按模型名去重，首个位置为准。
	entries, ok := matchMappingEntries([]string{"agent-x:a(low),b,a"}, "agent-x")
	require.True(t, ok)
	require.Len(t, entries, 2)
	assert.Equal(t, "a", entries[0].Model)
	assert.Equal(t, "low", entries[0].Effort)
	assert.Equal(t, "b", entries[1].Model)
}

func TestModelNameMappingMiddleware_WritesEffortContext(t *testing.T) {
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{"agent-coder:hw_glm-5.3(high),glm-5.3-flash"}
	setTestConfig(t, cfg)
	c := newMappingContext(t, `{"model":"agent-coder","messages":[]}`)

	ModelNameMappingMiddleware()(c)

	assert.Equal(t, "hw_glm-5.3", bodyModel(t, c), "body 里是纯模型名")
	assert.Equal(t, "high", common.GetContextKeyString(c, constant.ContextKeyGatewayModelEffort))
	assert.Equal(t, []string{"hw_glm-5.3", "glm-5.3-flash"}, mappingChainModels(c))
	assert.Equal(t, "high", mappingEffort(c, "hw_glm-5.3"))
	assert.Empty(t, mappingEffort(c, "glm-5.3-flash"))
}

func TestModelNameMappingMiddleware_EffortFollowsChainAdvance(t *testing.T) {
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{"agent-coder:hw_glm-5.3(high),glm-5.3-flash(low)"}
	setTestConfig(t, cfg)
	c := newMappingContext(t, `{"model":"agent-coder","messages":[]}`)
	ModelNameMappingMiddleware()(c)
	require.Equal(t, "high", common.GetContextKeyString(c, constant.ContextKeyGatewayModelEffort))

	// 链式 failover 改写 body 模型时，档位必须跟着切到新模型自己的档位。
	rewriteRequestBodyModel(c, "glm-5.3-flash")

	assert.Equal(t, "glm-5.3-flash", bodyModel(t, c))
	assert.Equal(t, "low", common.GetContextKeyString(c, constant.ContextKeyGatewayModelEffort))
}

func TestModelNameMappingMiddleware_EffortClearedForUnconfiguredModel(t *testing.T) {
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{"agent-coder:hw_glm-5.3(high),glm-5.3-flash"}
	setTestConfig(t, cfg)
	c := newMappingContext(t, `{"model":"agent-coder","messages":[]}`)
	ModelNameMappingMiddleware()(c)
	require.Equal(t, "high", common.GetContextKeyString(c, constant.ContextKeyGatewayModelEffort))

	// 切到没配档位的模型：不能留着上一个模型的档位。
	rewriteRequestBodyModel(c, "glm-5.3-flash")
	assert.Empty(t, common.GetContextKeyString(c, constant.ContextKeyGatewayModelEffort))
}

func TestModelNameMappingMiddleware_DefaultEffortForDeepSeekFlash(t *testing.T) {
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{"agent-coder:deepseek-v4.1-flash,hw_glm-5.3"}
	setTestConfig(t, cfg)
	c := newMappingContext(t, `{"model":"agent-coder","messages":[]}`)

	ModelNameMappingMiddleware()(c)

	assert.Equal(t, "deepseek-v4.1-flash", bodyModel(t, c))
	assert.Equal(t, "max", common.GetContextKeyString(c, constant.ContextKeyGatewayModelEffort),
		"条目没写括号时 deepseek-v4.1-flash 用内置默认 max")
}

func TestModelNameMappingMiddleware_ExplicitEffortBeatsDefault(t *testing.T) {
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{"agent-coder:deepseek-v4.1-flash(low)"}
	setTestConfig(t, cfg)
	c := newMappingContext(t, `{"model":"agent-coder","messages":[]}`)

	ModelNameMappingMiddleware()(c)

	assert.Equal(t, "low", common.GetContextKeyString(c, constant.ContextKeyGatewayModelEffort),
		"条目显式档位优先于内置默认")
}

func TestModelNameMappingMiddleware_DefaultEffortWithoutMappingHit(t *testing.T) {
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{"other:hw_glm-5.3"}
	setTestConfig(t, cfg)
	c := newMappingContext(t, `{"model":"deepseek-v4.1-flash","messages":[]}`)

	ModelNameMappingMiddleware()(c)

	assert.Equal(t, "deepseek-v4.1-flash", bodyModel(t, c), "未命中规则不改写模型")
	assert.Equal(t, "max", common.GetContextKeyString(c, constant.ContextKeyGatewayModelEffort),
		"内置默认档位对直接请求该模型的请求同样生效")
}

func TestModelNameMappingMiddleware_NoDefaultForOtherModels(t *testing.T) {
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{"agent-tester:hw_glm-5.3"}
	setTestConfig(t, cfg)
	c := newMappingContext(t, `{"model":"agent-tester","messages":[]}`)

	ModelNameMappingMiddleware()(c)

	assert.Empty(t, common.GetContextKeyString(c, constant.ContextKeyGatewayModelEffort),
		"不配置就保持 agent 自己的默认：网关不下发任何档位")
}

func TestRewriteRequestBodyModel_FailedRewriteKeepsPreviousEffort(t *testing.T) {
	// body 改写失败（不是合法 JSON）时模型没变，档位也不能先切到新模型。
	c := newMappingContext(t, `not-json`)
	common.SetContextKey(c, constant.ContextKeyGatewayModelEffort, "high")
	c.Set(mappingEffortContextKey, map[string]string{"hw_glm-5.3": "high", "glm-5.3-flash": "low"})

	rewriteRequestBodyModel(c, "glm-5.3-flash")

	assert.Equal(t, "high", common.GetContextKeyString(c, constant.ContextKeyGatewayModelEffort))
}

func TestModelNameMappingMiddleware_SelfMappingKeepsExplicitEffort(t *testing.T) {
	// "m:m(low)" 不改写 body，但条目声明的档位要生效（覆盖内置默认）。
	cfg := twoProviderConfig()
	cfg.ModelNameMapping = []string{"deepseek-v4.1-flash:deepseek-v4.1-flash(low)"}
	setTestConfig(t, cfg)
	c := newMappingContext(t, `{"model":"deepseek-v4.1-flash","messages":[]}`)

	ModelNameMappingMiddleware()(c)

	assert.Equal(t, "deepseek-v4.1-flash", bodyModel(t, c))
	assert.Equal(t, "low", common.GetContextKeyString(c, constant.ContextKeyGatewayModelEffort))
	assert.Empty(t, common.GetContextKeyString(c, constant.ContextKeyModelMappedFrom),
		"映射到自身不算映射，不记来源")
}

// effortMappingYaml 是一份最小可校验的网关 YAML，附带一条 model_name_mapping
// 规则，让档位校验走 ParseAndValidate（与 SaveConfig 同一个入口）。
func effortMappingYaml(rule string) string {
	return `
llm_gateway:
  default:
    version: "1.0"
    enabled: true
    routing:
      modelSelection: { strategy: priority }
model_name_mapping:
  - '` + rule + `'
providers:
  ali:
    name: ali
    url: https://ali.example
    key: "test-key"
    order: 1
    enabled: true
    models:
      - name: main
        model: hw_glm-5.3,glm-5.3-flash,deepseek-v4.1-flash
        order: 1
        enabled: true
`
}

func TestValidate_RejectsInvalidEffortInMapping(t *testing.T) {
	_, err := ParseAndValidate(effortMappingYaml("agent-coder:hw_glm-5.3(higher)"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "model_name_mapping[0]")
}

func TestValidate_AcceptsEffortInMapping(t *testing.T) {
	for _, rule := range []string{
		"agent-coder:hw_glm-5.3(high),glm-5.3-flash",
		"agent-x:[01-08]night(low),[09-23]day(max)",
		"agent-y:deepseek-v4.1-flash",
	} {
		_, err := ParseAndValidate(effortMappingYaml(rule))
		require.NoError(t, err, rule)
	}
}
