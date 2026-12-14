package gateway

// Gateway Routing types. Based on: SPKOS-LLM 统一网关方案.md Part 1

import "time"

// GatewayYaml is the top-level configuration structure.
type GatewayYaml struct {
	LLMGateway map[string]*StrategyGroup `yaml:"llm_gateway"` // key=group name (default, quality, efficient)
	Providers  map[string]*Provider      `yaml:"providers"`   // key=providerId (zen, ali, nvidia_edu, etc.)
	Cost       *CostConfig               `yaml:"cost"`
	Alarm      *AlarmConfig              `yaml:"alarm"`

	// ModelNameMapping is a global, ordered list of "pattern: replacement"
	// rules. Before gateway routing and channel selection, the request's
	// body `model` field is matched against each pattern in order; the first
	// hit replaces the model name for the rest of the pipeline. A pattern
	// ending in `*` matches by prefix (case-sensitive, e.g. `Sonnet*` matches
	// `Sonnet-4`); any other pattern is an exact match. This runs regardless
	// of GatewayRoutingEnabled — it is a new-api-global capability, not
	// channel-scoped model_mapping. See ModelNameMappingMiddleware.
	//
	// A replacement may hold a comma-separated list of time-windowed entries:
	// "[01-08]hy4-preview,[09-23]step-5-preview" — the entry whose
	// [start-end] hour window covers the current hour wins (first matching
	// window in list order); without a window hit, the first bare entry
	// applies; when every entry is windowed and none matches, the first
	// entry applies (config order as priority). A plain single-model
	// replacement behaves as before. See time_window.go.
	//
	// Absent or nil means no rule at all: the gateway never rewrites a model
	// name it was not configured to rewrite.
	ModelNameMapping []string `yaml:"model_name_mapping"`

	// DailyTokenTiers is the global default daily token usage ladder, in W
	// (10k tokens) units, e.g. [5000, 10000, 15000, 20000] = 5000W..20000W.
	// Providers exceeding a tier are demoted below providers still inside a
	// lower tier (tier scheduling outranks the static order); providers
	// reaching the highest tier are circuit-broken. Provider-level
	// dailyTokenTiers replaces this global default entirely (empty list `[]`
	// = explicitly disabled for that provider; absent = inherit global).
	// Empty/nil globally = feature off, zero behavior change.
	DailyTokenTiers []float64 `yaml:"daily_token_tiers"`

	// ContentLog routes content logs to per-channel directories. Absent/nil
	// means no routing: all content logs go to the directory resolved at
	// startup (CONTENT_LOG_DIR env or the compiled-in default).
	ContentLog *ContentLogConfig `yaml:"logs"`
}

// ContentLogConfig configures content log directory routing. Top-level
// `logs:` section; takes effect after every SaveConfig/hot-reload (no
// restart needed).
type ContentLogConfig struct {
	// ContentDir is the default directory: requests that match no
	// channel_dirs rule are written here. Empty string = keep the default
	// resolved by InitContentLogger (CONTENT_LOG_DIR env or the compiled-in
	// ContentLogDir constant).
	ContentDir string `yaml:"content_dir"`
	// ChannelDirs routes content logs to a dedicated directory per channel,
	// one "match=dir" rule per line. Two match forms are supported:
	//   "win_local=/data/security/ops/logs/new-api"  exact channel-name match
	//   "type:60=/data/deveco-logs"                  channel type number
	// Parse order is priority: exact-name rules first, then type: rules
	// (each group in config order; first match wins). Directories must
	// start with /.
	ChannelDirs []string `yaml:"channel_dirs"`
}

// AlarmConfig - token usage alarm thresholds and notification channel.
// Lives at the top level of the gateway YAML (sibling of llm_gateway),
// not nested under llm_gateway (which is a map of strategy groups).
//
// interval is the dedupe window in milliseconds: after an alarm of a given
// kind fires, the same kind is suppressed for interval ms. Defaults to
// 600000 (10 minutes) when unset, matching the "no repeat within 10 min"
// requirement. FeishuWebhook, when empty, falls back to the compiled-in
// spk-os-alarm default at runtime so the URL can be upgraded without
// rebuilding.
type AlarmConfig struct {
	FeishuWebhook   string `yaml:"feishu-webhook"`
	OneReqTokens    int64  `yaml:"one-req-tokens"`
	TokensPerMinute int64  `yaml:"tokens-per-minute"`
	Interval        int64  `yaml:"interval"`

	// Loop-call detection — guards against a misbehaving client (e.g. a tool
	// stuck in a retry loop) hammering the same model with near-identical
	// large requests. The four operator-tunable thresholds below back the
	// rule: within LoopWindowMs, LoopMinHits hits from the same client+model
	// where each hit has tokens >= LoopMinTokens, response time <
	// LoopMaxRespMs, and mutual request-size difference < LoopSizeDiffPct%
	// mark the source as anomalous; subsequent hits from the same
	// client+model meeting the token + size-diff criteria are penalised by
	// sleeping LoopSleepMs before the response returns, and an alarm fires.
	LoopMinTokens   int64   `yaml:"loop-min-tokens"`    // default 50000 (5W)
	LoopSizeDiffPct float64 `yaml:"loop-size-diff-pct"` // default 1.0 (%)
	LoopMaxRespMs   int64   `yaml:"loop-max-resp-ms"`   // default 5000 (5s)
	LoopSleepMs     int64   `yaml:"loop-sleep-ms"`      // default 180000 (3 min)
	LoopWindowMs    int64   `yaml:"loop-window-ms"`     // default 60000 (1 min)
	LoopMinHits     int     `yaml:"loop-min-hits"`      // default 5
}

// StrategyGroup represents a named strategy group (default/quality/efficient).
type StrategyGroup struct {
	Version   string                   `yaml:"version"`
	Enabled   *bool                    `yaml:"enabled"`
	LLMCommon *LLMCommon               `yaml:"llmCommon"`
	Affinity  *AffinityConfig          `yaml:"affinity"`
	Routing   *RoutingConfig           `yaml:"routing"`
	Log       *LogConfig               `yaml:"log"`
	Client    map[string]*ClientPolicy `yaml:"client"` // key=clientId
}

// LLMCommon contains global defaults for timeout, rate limiting, and retry.
type LLMCommon struct {
	Timeout       *Timeout       `yaml:"timeout"`
	RateLimiting  *RateLimiting  `yaml:"rateLimiting"`
	ProviderRetry *ProviderRetry `yaml:"providerRetry"`
}

// Timeout configuration.
type Timeout struct {
	ConnectTimeout    int `yaml:"connectTimeout"`    // seconds
	ReadTimeout       int `yaml:"readTimeout"`       // seconds
	StreamIdleTimeout int `yaml:"streamIdleTimeout"` // seconds
}

// RateLimiting configuration.
type RateLimiting struct {
	Enabled           bool   `yaml:"enabled"`
	Concurrency       int    `yaml:"concurrency"`
	WindowRate        string `yaml:"windowRate"`        // e.g. "1h-100"
	OverLimitStrategy string `yaml:"overLimitStrategy"` // queue | downgrade | reject
	QueueTimeout      int    `yaml:"queueTimeout"`      // seconds
}

// ProviderRetry contains retry and failover configuration.
type ProviderRetry struct {
	Enabled  bool            `yaml:"enabled"`
	Model    *ModelRetry     `yaml:"model"`
	Provider *ProviderSwitch `yaml:"provider"`
	Global   *GlobalRetry    `yaml:"global"`
}

// ModelRetry - per-model retry configuration.
type ModelRetry struct {
	MaxRetries              int   `yaml:"maxRetries"`
	BackoffIntervals        []int `yaml:"backoffIntervals"`
	RetryableStatusCodes    []int `yaml:"retryableStatusCodes"`
	NonRetryableStatusCodes []int `yaml:"nonRetryableStatusCodes"`
	RetryOnTimeout          bool  `yaml:"retryOnTimeout"`
	RetryByKey              bool  `yaml:"retryByKey"`
}

// ProviderSwitch - cross-provider switching rules.
type ProviderSwitch struct {
	SwitchDelay      int `yaml:"switchDelay"`    // seconds
	CooldownPeriod   int `yaml:"cooldownPeriod"` // seconds
	FailureThreshold int `yaml:"failureThreshold"`
	FailureWindow    int `yaml:"failureWindow"` // seconds
	// ProbeOnCooldown enables the active probe gate: reaching the failure
	// threshold parks the provider in a pending probe state instead of a fixed
	// cooldown, and an asynchronous probe decides success (reset) or failure
	// (real cooldown). nil defaults to true.
	ProbeOnCooldown *bool `yaml:"probeOnCooldown"`
	// ProbeTimeoutSec bounds how long a pending probe may stay unresolved
	// before it converts to a real cooldown. <=0 defaults to 10.
	ProbeTimeoutSec int `yaml:"probeTimeoutSec"`
	// SessionAvoidTTLSeconds is how long a session avoids a provider+model
	// pair after a successful probe proves the channel healthy while the
	// session kept failing. <=0 defaults to 300.
	SessionAvoidTTLSeconds int `yaml:"sessionAvoidTtlSeconds"`
}

// GlobalRetry - global retry limits.
type GlobalRetry struct {
	MaxTotalRetries int `yaml:"maxTotalRetries"`
	MaxTotalTimeout int `yaml:"maxTotalTimeout"` // seconds
}

// AffinityConfig - session affinity configuration.
type AffinityConfig struct {
	Enabled              bool              `yaml:"enabled"`
	ClientIdentification []ClientIdentRule `yaml:"clientIdentification"`
	TaskIdentification   []TaskIdentRule   `yaml:"taskIdentification"`
	Binding              *AffinityBinding  `yaml:"binding"`
	Failover             *AffinityFailover `yaml:"failover"`
}

// ClientIdentRule - how to identify the client.
type ClientIdentRule struct {
	Source   string      `yaml:"source"` // header | userAgent | token
	Key      string      `yaml:"key"`    // header name (for source=header)
	Priority int         `yaml:"priority"`
	Patterns []UAPattern `yaml:"patterns"` // for source=userAgent
}

// UAPattern - user-agent pattern matching.
type UAPattern struct {
	Pattern  string `yaml:"pattern"`
	ClientId string `yaml:"clientId"`
}

// TaskIdentRule - how to identify the task/session.
type TaskIdentRule struct {
	Source   string   `yaml:"source"` // header | body
	Key      string   `yaml:"key"`    // header name
	Fields   []string `yaml:"fields"` // body field names
	Priority int      `yaml:"priority"`
}

// AffinityBinding - binding storage configuration.
type AffinityBinding struct {
	TTL            int64  `yaml:"ttl"`    // seconds
	MaxTTL         int64  `yaml:"maxTTL"` // seconds
	ExtendOnAccess bool   `yaml:"extendOnAccess"`
	Storage        string `yaml:"storage"` // redis | memory
	KeyPattern     string `yaml:"keyPattern"`
}

// AffinityFailover - what to do when affinity-bound model fails.
type AffinityFailover struct {
	Enable            bool   `yaml:"enable"`
	BreakAfterTimeout int    `yaml:"breakAfterTimeout"` // seconds
	Priority          string `yaml:"priority"`          // sameModel | sameProvider
	NotifyClient      bool   `yaml:"notifyClient"`
	NotifyHeader      string `yaml:"notifyHeader"`
}

// RoutingConfig - routing and model selection configuration.
type RoutingConfig struct {
	ModelSelection    *ModelSelection        `yaml:"modelSelection"`
	ModelAliases      map[string]interface{} `yaml:"modelAliases"` // string or []string
	ModelCapabilities map[string][]string    `yaml:"modelCapabilities"`

	// Tiers maps an effect-tier virtual model name (auto_low / auto_mid /
	// auto_high / auto_max — enforced by validateTiers) to its ordered model
	// pool. A tier request ("model": "auto_high") expands to one candidate
	// per provider×model whose model is listed in the tier; the array order
	// of Models is the priority order (front = preferred), outranking the
	// provider order. Tier names are exposed in /v1/models (VirtualModelNames)
	// and rewritten to a concrete model before relay.
	Tiers map[string]*TierConfig `yaml:"tiers"`
}

// TierConfig - one effect tier (virtual model). Lives under
// llm_gateway.<group>.routing.tiers.<tier-name>.
type TierConfig struct {
	// Models is the ordered model pool of the tier (front = preferred).
	// Entries resolve across providers: a name matches a provider model-group
	// model (exact or via modelAliases), so the same name may expand to
	// several providers.
	Models []string `yaml:"models"`

	// Strategy selects the intra-tier ordering: priority (default) | cost
	// (free models first) | session-balance (spread sessions across the
	// first equal-priority block). session-balance needs no extra code —
	// SessionBalanceCandidates already reorders the first equal-priority block.
	Strategy string `yaml:"strategy"`

	// FallbackTier names another tier to fall back to when every candidate
	// of this tier is exhausted. Optional; reserved for a later phase (the
	// failover layer currently stops at the tier boundary).
	FallbackTier string `yaml:"fallbackTier"`
}

// ModelSelection - strategy for choosing models.
type ModelSelection struct {
	Strategy string `yaml:"strategy"` // priority | cost
}

// LogConfig - log-related configuration (per strategy group).
type LogConfig struct {
	// ClientIDMap maps a friendly client name to a wildcard pattern.
	// The pattern supports `*` wildcards and is matched as a substring
	// (contains) against the request's User-Agent / X-Agent-Name.
	// Example: "Claude-Desktop": "Claude/*Chrome" matches any UA
	// containing "Claude/<anything>Chrome".
	ClientIDMap map[string]string `yaml:"client_id"`
}

// ClientPolicy - client-specific overrides.
type ClientPolicy struct {
	Affinity       *AffinityConfig `yaml:"affinity"`
	ProviderOrders map[string]int  `yaml:"-"` // providerId → order override (parsed from YAML sub-keys like "zen.order")
}

// Provider - a single upstream provider.
type Provider struct {
	Name         string        `yaml:"name"`
	URL          string        `yaml:"url"`
	Key          string        `yaml:"key"`         // comma-separated multi-key
	ChannelType  int           `yaml:"channelType"` // New API channel type constant (1=OpenAI, 17=Ali, 26=Zhipu_v4, 45=VolcEngine etc.)
	Order        int           `yaml:"order"`
	Enabled      bool          `yaml:"enabled"`
	Tags         []string      `yaml:"tags"`
	RateLimiting *RateLimiting `yaml:"rateLimiting"`
	Timeout      *Timeout      `yaml:"timeout"`
	Models       []*ModelGroup `yaml:"models"`

	// DailyTokenTiers overrides the global daily_token_tiers for this
	// provider (unit: W). Non-nil replaces the global list entirely; an
	// empty non-nil list (`dailyTokenTiers: []`) explicitly disables daily
	// tier scheduling/circuit-breaking for this provider; nil inherits the
	// global default. See GatewayYaml.DailyTokenTiers.
	DailyTokenTiers []float64 `yaml:"dailyTokenTiers"`

	// DailyTokenMax is the provider's daily token hard cap (unit: W, 1 W =
	// 10000 tokens; 0/omitted = off). Once today's usage of the provider's
	// channel (prompt+completion+cache, the same counter dailyTokenTiers
	// uses) has reached the cap, the provider is excluded from all
	// new-request routing (candidate filtering, affinity sticky, chain
	// failover, retry executor) for the rest of the local day; the counter
	// resets at local midnight (00:00).
	DailyTokenMax float64 `yaml:"daily_token_max"`
}

// ModelGroup - a group of models within a provider.
type ModelGroup struct {
	Name         string        `yaml:"name"`
	Model        string        `yaml:"model"` // CSV, front = higher priority
	Order        int           `yaml:"order"`
	Enabled      bool          `yaml:"enabled"`
	Tags         []string      `yaml:"tags"`
	RateLimiting *RateLimiting `yaml:"rateLimiting"`
}

// CostConfig - model pricing configuration.
type CostConfig struct {
	Currency string                `yaml:"currency"`
	Default  *ModelCost            `yaml:"default"`
	Models   map[string]*ModelCost `yaml:"models"`
}

// ModelCost - per-model pricing.
type ModelCost struct {
	InputPer1kTokens  float64 `yaml:"inputPer1kTokens"`
	OutputPer1kTokens float64 `yaml:"outputPer1kTokens"`
}

// ============================================================
// Runtime types (not in YAML, used during request processing)
// ============================================================

// EffectiveProfile is the merged result of five-layer strategy resolution.
type EffectiveProfile struct {
	Timeout               *Timeout
	RateLimiting          *RateLimiting
	ProviderRetry         *ProviderRetry
	Affinity              *AffinityConfig
	Routing               *RoutingConfig
	ProviderOrderOverride map[string]int // client overrides for provider order
}

// GatewayOptions parsed from request body "gateway_options" field.
type GatewayOptions struct {
	PreferFree      bool     `json:"prefer_free"`
	PreferProviders []string `json:"prefer_providers"`
	Sticky          *bool    `json:"sticky"` // nil means use config default
}

// Candidate represents a single routing candidate (provider+key+model).
type Candidate struct {
	ProviderId   string   // "zen"
	ProviderName string   // = channel name
	ChannelId    int      // synced New API channel id
	KeyIndex     int      // which key in multi-key array
	Keys         []string // comma-split key list
	ModelGroup   string   // "free"
	ActualModel  string   // "minimax-m3-free"
	IsFree       bool     // modelGroup.Tags contains "free"
	DailyTier    int      // today's token-usage tier (0 = first tier or feature off)

	// TierIndex is the position of the candidate's model inside the requested
	// tier's Models array (-1 = the request is not a tier request). Tier
	// requests sort by TierIndex FIRST (admin intent: the array order is the
	// model priority), then by daily tier / provider order within one model.
	TierIndex int

	// WindowRank is the time-window priority group of the candidate for
	// "auto" requests routed via a time-windowed modelCapabilities list
	// ("[01-08]hy4-preview,[09-23]step-5-preview"): 0 = the active window's
	// entry (highest), 1 = bare/unhit entries (config order). Sorting puts
	// WindowRank ahead of provider order but behind TierIndex and
	// costFirst. -1 = not applicable (non-auto request or plain list).
	WindowRank int

	// GateRank is the model's priority position inside its ordered dispatch
	// list (modelAliases list, modelCapabilities list for auto/auto-free/
	// auto-<capability>): 0 = the model the list currently selects (the
	// active time window's entry, else the first bare entry, else the first
	// entry), then every other list model by its config position. Sorting
	// puts GateRank right behind TierIndex and ahead of WindowRank/provider
	// order, and daily-tier scheduling / session balancing never reorder
	// candidates across different GateRank values — the list order is the
	// admin's failover priority. -1 = the request has no ordered list (plain
	// model, tier request or no matching list).
	GateRank int

	// OrderedChain marks a candidate that is a member of the request's
	// ordered dispatch list (alias/capability list or mapping chain), the
	// head included. The head is GateRank 0; the retry layer walks every
	// member in GateRank order so a failed head falls over to the next
	// listed model. Models reached through tag fallback are not members.
	OrderedChain bool

	// FailoverChannelId is the channel used when the candidate's own channel
	// cannot serve the failover attempt: the group-level fallback of the
	// candidate's provider (the provider's other groups that serve the same
	// model), e.g. the free group's model served by the provider's paid
	// channel. Filled by the strategy pass when the request ends up on the
	// candidate; 0 = the candidate's own channel only.
	FailoverChannelId int
}

// ChainKey identifies the candidate's provider+model pair. Models of one
// provider share a channel, so this identity (not the channel id) is what
// tells two failover links of the same provider apart.
func (c *Candidate) ChainKey() string {
	if c == nil {
		return ""
	}
	return c.ProviderId + "\x00" + c.ActualModel
}

// GatewayPlan holds the execution plan for a request.
type GatewayPlan struct {
	Profile     *EffectiveProfile
	Retry       *ProviderRetry
	Candidates  []*Candidate
	AffinityHit bool // true if affinity binding was found and prepended
	Affinity    *AffinityConfig

	// TierRequest is the tier virtual-model name ("auto_high") when the
	// request targeted a configured tier, "" otherwise. The retry layer uses
	// it to fail over across the tier's candidates (cross-model failover);
	// non-tier plans keep the pre-existing retry semantics untouched.
	TierRequest string

	// ChainRequest is the dispatch model the request resolved to through an
	// ordered list (capability list, alias list or model_name_mapping chain),
	// "" when the request was not a chain dispatch. Like TierRequest it
	// enables cross-model failover, but only across candidates marked
	// OrderedChain — tag-fallback candidates keep the pre-existing retry
	// semantics.
	ChainRequest string

	// ReloadModel is the concrete body model this plan was last applied to
	// (set by the strategy pass after each plan-level body rewrite), and
	// ReloadOptions are the client options that pass parsed. Together they let
	// the retry loop resume the chain when it re-enters the route chain with
	// the body already relaid to another model (see
	// ReuseGatewayPlanAfterModelRelaid).
	ReloadModel   string
	ReloadOptions *GatewayOptions
}

// AffinityBindingRecord is a stored affinity binding.
type AffinityBindingRecord struct {
	ClientId     string
	TaskId       string
	ProviderId   string
	ProviderName string
	ChannelId    int
	KeyIndex     int
	ActualModel  string
	ModelGroup   string
	BoundAt      time.Time
	ExpiresAt    time.Time
	Broken       bool
	OrigProvider string // before failover
	OrigModel    string // before failover
}

// ProviderHealth tracks provider failure state.
type ProviderHealth struct {
	FailureCount       int
	CooldownUntil      time.Time
	FailureWindowStart time.Time
	// ProbePending marks a provider parked by the probe gate while an async
	// probe is in flight. It counts as cooling down until resolved or expired.
	ProbePending      bool
	ProbePendingUntil time.Time
	// Epoch is bumped on every state transition (reset, probe resolve, pending
	// expiry). A probe result is accepted only when its captured epoch still
	// matches, so a late result cannot undo a newer reset or cooldown.
	Epoch uint64
}

// ApplyResult from SaveConfig.
type ApplyResult struct {
	Applied          bool     `json:"applied"`
	ChannelsCreated  []string `json:"channels_created"`
	ChannelsUpdated  []string `json:"channels_updated"`
	ChannelsDisabled []string `json:"channels_disabled"`
	PricingUpdated   int      `json:"pricing_updated"`
	EffectiveAt      string   `json:"effective_at"`
	Errors           []string `json:"errors,omitempty"`
}

// SyncResult from channel sync.
type SyncResult struct {
	Created  []string
	Updated  []string
	Disabled []string
}

// CostSyncResult from cost sync.
type CostSyncResult struct {
	Updated int
}

// RoutePreviewResult from route preview API.
type RoutePreviewResult struct {
	Group           string                 `json:"group"`
	ClientId        string                 `json:"client_id"`
	Model           string                 `json:"model"`
	Strategy        string                 `json:"strategy"`
	Candidates      []*Candidate           `json:"candidates"`
	AffinityHit     bool                   `json:"affinity_hit"`
	AffinityBinding *AffinityBindingRecord `json:"affinity_binding,omitempty"`
	// DailyTierScheduling reflects the daily token-tier pass: allBroken=true
	// means every candidate reached its highest tier and live traffic would
	// answer 403 GATEWAY_DAILY_TIER_CIRCUIT_BROKEN.
	DailyTierScheduling *RoutePreviewDailyTier `json:"daily_tier_scheduling,omitempty"`
	// DailyTokenMaxAllBroken means every candidate hit its provider's
	// daily_token_max hard cap and live traffic would answer 403
	// GATEWAY_DAILY_TOKEN_MAX_EXCEEDED.
	DailyTokenMaxAllBroken bool `json:"daily_token_max_all_broken,omitempty"`
}

// RoutePreviewDailyTier summarises the daily-tier pass for the preview API.
type RoutePreviewDailyTier struct {
	AllBroken bool `json:"all_broken"`
}

// GatewayStats for stats API.
type GatewayStats struct {
	TotalRequests    int64            `json:"total_requests"`
	AffinityHits     int64            `json:"affinity_hits"`
	AffinityMisses   int64            `json:"affinity_misses"`
	ModelSwitches    int64            `json:"model_switches"`
	ProviderRequests map[string]int64 `json:"provider_requests"`
	ModelRequests    map[string]int64 `json:"model_requests"`
	RetryCounts      map[string]int64 `json:"retry_counts"`
}
