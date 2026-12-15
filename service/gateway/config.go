package gateway

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gopkg.in/yaml.v3"
)

const (
	OptGatewayRoutingEnabled    = "GatewayRoutingEnabled"
	OptGatewayRoutingConfigPath = "GatewayRoutingConfigPath"
	OptGatewayRoutingConfigYaml = "GatewayRoutingConfigYaml"
	OptGatewayAffinityEnabled   = "GatewayAffinityEnabled"
	OptGatewayChannelAutoSync   = "GatewayChannelAutoSync"
	OptGatewayCostSyncEnabled   = "GatewayCostSyncEnabled"
)

const defaultConfigPath = "/data/gateway-routing.yaml"

var (
	allowedOverLimitStrategy = map[string]bool{"queue": true, "downgrade": true, "reject": true}
	allowedFailoverPriority  = map[string]bool{"sameModel": true, "sameProvider": true}
	allowedRoutingStrategy   = map[string]bool{"priority": true, "cost": true}
	allowedTierStrategy      = map[string]bool{"priority": true, "session-balance": true, "cost": true}
)

var (
	dbReadOption  func(key string) (string, bool)
	dbWriteOption func(key, value string) error
	syncChannels  func(cfg *GatewayYaml) (*SyncResult, error)
	syncCost      func(cfg *GatewayYaml) (*CostSyncResult, error)
)

var (
	globalConfig atomic.Pointer[GatewayYaml]
	configPath   = defaultConfigPath
	configMu     sync.RWMutex
	watcherStop  chan struct{}
	watcherWG    sync.WaitGroup
	lastFileMod  time.Time
)

func SetConfigPath(p string) {
	configMu.Lock()
	defer configMu.Unlock()
	if p != "" {
		configPath = p
	}
}

func GetConfigPath() string {
	configMu.RLock()
	defer configMu.RUnlock()
	return configPath
}

func SetDBHooks(read func(string) (string, bool), write func(string, string) error) {
	dbReadOption = read
	dbWriteOption = write
}

func SetSyncHooks(channels func(*GatewayYaml) (*SyncResult, error), cost func(*GatewayYaml) (*CostSyncResult, error)) {
	syncChannels = channels
	syncCost = cost
}

func GetConfig() *GatewayYaml {
	return globalConfig.Load()
}

func swapGlobalConfig(cfg *GatewayYaml) {
	globalConfig.Store(cfg)
	if OnConfigSwap != nil {
		OnConfigSwap()
	}
}

// OnConfigSwap, when set, is invoked after every config swap (SaveConfig,
// PersistYamlText, HotReloadConfig, HandleGatewayOptionUpdate, watcher).
// main.go injects service-side re-registration here; gateway cannot import
// service (import cycle).
var OnConfigSwap func()

func SetConfig(cfg *GatewayYaml) {
	globalConfig.Store(cfg)
}

func ParseAndValidate(yamlText string) (*GatewayYaml, error) {
	if strings.TrimSpace(yamlText) == "" {
		return nil, errors.New("gateway config: empty YAML")
	}

	normalized := normalizeYAMLText(yamlText)

	var cfg GatewayYaml
	if err := yaml.Unmarshal([]byte(normalized), &cfg); err != nil {
		return nil, fmt.Errorf("gateway config: yaml parse: %w", err)
	}

	normalizeConfig(&cfg)

	if err := validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func normalizeYAMLText(s string) string {
	r := strings.NewReplacer(
		"payed", "paid",
		"samepPovider", "sameProvider",
		"sameprovider", "sameProvider",
	)
	return r.Replace(s)
}

func normalizeConfig(cfg *GatewayYaml) {
	for _, group := range cfg.LLMGateway {
		if group == nil {
			continue
		}
		if group.Affinity != nil && group.Affinity.Failover != nil {
			switch strings.ToLower(group.Affinity.Failover.Priority) {
			case "sameprovider":
				group.Affinity.Failover.Priority = "sameProvider"
			case "samemodel":
				group.Affinity.Failover.Priority = "sameModel"
			}
		}
	}
	for _, prov := range cfg.Providers {
		if prov == nil {
			continue
		}
		for _, mg := range prov.Models {
			if mg == nil {
				continue
			}
			mg.Name = strings.ReplaceAll(mg.Name, "payed", "paid")
			for i, t := range mg.Tags {
				mg.Tags[i] = strings.ReplaceAll(t, "payed", "paid")
			}
		}
	}

	// alarm defaults — fill zero values so operators can omit the whole
	// block. FeishuWebhook is intentionally NOT filled here: an empty value
	// falls back to the compiled-in spk-os-alarm default at runtime, which
	// lets us rotate the webhook URL without rebuilding.
	if cfg.Alarm == nil {
		cfg.Alarm = &AlarmConfig{}
	}
	if cfg.Alarm.OneReqTokens == 0 {
		cfg.Alarm.OneReqTokens = defaultAlarmOneReqTokens
	}
	if cfg.Alarm.TokensPerMinute == 0 {
		cfg.Alarm.TokensPerMinute = defaultAlarmTokensPerMinute
	}
	if cfg.Alarm.Interval == 0 {
		cfg.Alarm.Interval = defaultAlarmIntervalMs
	}
	// loop-call detection defaults — all four operator-tunable thresholds
	// can be omitted from the YAML; zero values fall back to the rule's
	// spec defaults (5W tokens, 1% size diff, 5s response, 3 min sleep).
	if cfg.Alarm.LoopMinTokens == 0 {
		cfg.Alarm.LoopMinTokens = defaultAlarmLoopMinTokens
	}
	if cfg.Alarm.LoopSizeDiffPct <= 0 {
		cfg.Alarm.LoopSizeDiffPct = defaultAlarmLoopSizeDiffPct
	}
	if cfg.Alarm.LoopMaxRespMs == 0 {
		cfg.Alarm.LoopMaxRespMs = defaultAlarmLoopMaxRespMs
	}
	if cfg.Alarm.LoopSleepMs == 0 {
		cfg.Alarm.LoopSleepMs = defaultAlarmLoopSleepMs
	}
	if cfg.Alarm.LoopWindowMs == 0 {
		cfg.Alarm.LoopWindowMs = defaultAlarmLoopWindowMs
	}
	if cfg.Alarm.LoopMinHits == 0 {
		cfg.Alarm.LoopMinHits = defaultAlarmLoopMinHits
	}
}

// Compiled-in alarm defaults. Interval unit is milliseconds; 600000ms = 10 min,
// matching the "no repeat within 10 min" requirement.
const (
	defaultAlarmOneReqTokens    = 200000
	defaultAlarmTokensPerMinute = 1200000
	defaultAlarmIntervalMs      = 600000

	// Loop-call detection defaults (see AlarmConfig doc).
	defaultAlarmLoopMinTokens   int64 = 50000
	defaultAlarmLoopSizeDiffPct       = 1.0
	defaultAlarmLoopMaxRespMs   int64 = 5000
	defaultAlarmLoopSleepMs     int64 = 180000
	defaultAlarmLoopWindowMs    int64 = 60000
	defaultAlarmLoopMinHits           = 5
)

// validateDailyTokenTiers checks a daily_token_tiers / dailyTokenTiers list:
// every tier must be a positive W value (0 and negatives would make the tier
// boundary meaningless). Ordering is not enforced here — effectiveTierTokens
// sorts and dedups at use time. An empty/nil list is valid (feature off).
func validateDailyTokenTiers(field string, tiers []float64) error {
	for i, t := range tiers {
		if t <= 0 {
			return fmt.Errorf("gateway config: %s[%d] must be a positive number (got %v)", field, i, t)
		}
	}
	return nil
}

func validate(cfg *GatewayYaml) error {
	if len(cfg.LLMGateway) == 0 {
		return errors.New("gateway config: llm_gateway is required")
	}
	def, ok := cfg.LLMGateway["default"]
	if !ok || def == nil {
		return errors.New("gateway config: llm_gateway.default group is required")
	}
	if strings.TrimSpace(def.Version) == "" {
		return errors.New("gateway config: llm_gateway.default.version is required")
	}
	if def.Enabled == nil {
		return errors.New("gateway config: llm_gateway.default.enabled is required")
	}

	for name, group := range cfg.LLMGateway {
		if group == nil {
			return fmt.Errorf("gateway config: llm_gateway.%s is null", name)
		}
		if err := validateGroup(name, group, cfg); err != nil {
			return err
		}
	}

	if len(cfg.Providers) == 0 {
		return errors.New("gateway config: providers is required")
	}
	if err := validateDailyTokenTiers("daily_token_tiers", cfg.DailyTokenTiers); err != nil {
		return err
	}
	for id, prov := range cfg.Providers {
		if prov == nil {
			return fmt.Errorf("gateway config: providers.%s is null", id)
		}
		if err := validateDailyTokenTiers(fmt.Sprintf("providers.%s.dailyTokenTiers", id), prov.DailyTokenTiers); err != nil {
			return err
		}
		if prov.DailyTokenMax < 0 {
			return fmt.Errorf("gateway config: providers.%s.daily_token_max must be >= 0 (W units, 0 = off)", id)
		}
		if strings.TrimSpace(prov.Name) == "" {
			return fmt.Errorf("gateway config: providers.%s.name is required", id)
		}
		if strings.TrimSpace(prov.URL) == "" {
			return fmt.Errorf("gateway config: providers.%s.url is required", id)
		}
		if strings.TrimSpace(prov.Key) == "" {
			return fmt.Errorf("gateway config: providers.%s.key is required", id)
		}
		if prov.RateLimiting != nil {
			if err := validateRateLimiting(fmt.Sprintf("providers.%s", id), prov.RateLimiting); err != nil {
				return err
			}
		}
		for i, mg := range prov.Models {
			if mg == nil {
				return fmt.Errorf("gateway config: providers.%s.models[%d] is null", id, i)
			}
			if strings.TrimSpace(mg.Name) == "" {
				return fmt.Errorf("gateway config: providers.%s.models[%d].name is required", id, i)
			}
			if strings.TrimSpace(mg.Model) == "" {
				return fmt.Errorf("gateway config: providers.%s.models[%s].model is required", id, mg.Name)
			}
			if mg.Order <= 0 {
				return fmt.Errorf("gateway config: providers.%s.models[%s].order must be a positive integer", id, mg.Name)
			}
			if mg.RateLimiting != nil {
				if err := validateRateLimiting(fmt.Sprintf("providers.%s.models[%s]", id, mg.Name), mg.RateLimiting); err != nil {
					return err
				}
			}
		}
	}

	// model_name_mapping rules — each must be "pattern: replacement" with
	// both halves non-empty. A replacement may be a comma-separated list of
	// time-windowed entries ("[01-08]hy4-preview,bare-model"); every entry
	// must parse (window hours in [00,23], model name non-empty, optional
	// "(effort)" suffix one of none/minimal/low/medium/high/xhigh/max). An
	// empty list is allowed (disables mapping); nil (absent) is also valid and
	// means no rule applies at request time.
	for i, rule := range cfg.ModelNameMapping {
		pat, repl := splitMappingRule(rule)
		if strings.TrimSpace(pat) == "" || strings.TrimSpace(repl) == "" {
			return fmt.Errorf("gateway config: model_name_mapping[%d] must be \"pattern: replacement\" with both halves non-empty, got %q", i, rule)
		}
		if _, err := parseEffortEntries(repl); err != nil {
			return fmt.Errorf("gateway config: model_name_mapping[%d] replacement: %v", i, err)
		}
	}

	// logs.channel_dirs rules — each must be exactly "match=dir" with a
	// non-empty match and an absolute directory. The match is either an
	// exact channel name or "type:<number>" (>0). An absent/nil logs
	// section is valid (no routing). logs.content_dir, when set, must be an
	// absolute path (same rule as the rule dirs).
	if cfg.ContentLog != nil {
		if cd := strings.TrimSpace(cfg.ContentLog.ContentDir); cd != "" {
			if !strings.HasPrefix(cd, "/") || cd == "/" {
				return fmt.Errorf("gateway config: logs.content_dir must be an absolute path, got %q", cfg.ContentLog.ContentDir)
			}
		}
		for i, rule := range cfg.ContentLog.ChannelDirs {
			match, dir, ok := strings.Cut(rule, "=")
			if !ok {
				return fmt.Errorf("gateway config: logs.channel_dirs[%d] must be \"match=dir\", got %q", i, rule)
			}
			if strings.TrimSpace(match) == "" {
				return fmt.Errorf("gateway config: logs.channel_dirs[%d] match must be non-empty, got %q", i, rule)
			}
			if !strings.HasPrefix(dir, "/") || dir == "/" {
				return fmt.Errorf("gateway config: logs.channel_dirs[%d] dir must be an absolute path, got %q", i, rule)
			}
			if t, isType := strings.CutPrefix(match, "type:"); isType {
				n, err := strconv.Atoi(t)
				if err != nil {
					return fmt.Errorf("gateway config: logs.channel_dirs[%d] type match must be an integer, got %q", i, rule)
				}
				// type:0 恒不匹配（0 是“无 type 规则”哨兵），进来即静默失效，
				// 保存时就拒绝。
				if n <= 0 {
					return fmt.Errorf("gateway config: logs.channel_dirs[%d] type match must be > 0, got %q", i, rule)
				}
			}
		}
	}
	return nil
}

// ContentLogRoute is one resolved channel_dirs rule from the gateway yaml
// logs section. Name non-empty means an exact channel-name match;
// ChannelType non-zero means a channel-type match.
type ContentLogRoute struct {
	Name        string
	ChannelType int
	Dir         string
}

// ResolveContentLogRoutes returns the content log directory routing resolved
// from the current gateway config: the default directory plus the channel
// rules. defaultDir is "" and routes is empty when there is no config or no
// logs section — callers then keep the startup default (CONTENT_LOG_DIR env
// or the compiled-in constant). Resolve order is priority: name rules first,
// then type rules.
func ResolveContentLogRoutes() (defaultDir string, routes []ContentLogRoute) {
	cfg := GetConfig()
	if cfg == nil || cfg.ContentLog == nil {
		return "", nil
	}
	defaultDir = strings.TrimSpace(cfg.ContentLog.ContentDir)
	for _, rule := range cfg.ContentLog.ChannelDirs {
		match, dir, ok := strings.Cut(rule, "=")
		if !ok || !strings.HasPrefix(dir, "/") || dir == "/" {
			continue // validate already rejects this at save time
		}
		if t, isType := strings.CutPrefix(match, "type:"); isType {
			n, err := strconv.Atoi(t)
			if err != nil {
				continue
			}
			routes = append(routes, ContentLogRoute{ChannelType: n, Dir: dir})
		} else {
			routes = append(routes, ContentLogRoute{Name: match, Dir: dir})
		}
	}
	return defaultDir, routes
}

func validateGroup(name string, g *StrategyGroup, cfg *GatewayYaml) error {
	if g.LLMCommon != nil && g.LLMCommon.RateLimiting != nil {
		if err := validateRateLimiting(fmt.Sprintf("llm_gateway.%s.llmCommon.rateLimiting", name), g.LLMCommon.RateLimiting); err != nil {
			return err
		}
	}
	if g.LLMCommon != nil && g.LLMCommon.ProviderRetry != nil && g.LLMCommon.ProviderRetry.Enabled {
		mr := g.LLMCommon.ProviderRetry.Model
		if mr == nil || len(mr.BackoffIntervals) == 0 {
			return fmt.Errorf("gateway config: llm_gateway.%s.llmCommon.providerRetry.model.backoffIntervals must be non-empty when retry is enabled", name)
		}
	}
	if g.Affinity != nil {
		if g.Affinity.Enabled {
			if g.Affinity.Binding == nil || g.Affinity.Binding.TTL <= 0 {
				return fmt.Errorf("gateway config: llm_gateway.%s.affinity.binding.ttl must be > 0 when affinity is enabled", name)
			}
		}
		if g.Affinity.Failover != nil && strings.TrimSpace(g.Affinity.Failover.Priority) != "" {
			if !allowedFailoverPriority[g.Affinity.Failover.Priority] {
				return fmt.Errorf("gateway config: llm_gateway.%s.affinity.failover.priority must be one of [sameModel, sameProvider], got %q", name, g.Affinity.Failover.Priority)
			}
		}
	}
	if g.Routing != nil && g.Routing.ModelSelection != nil && strings.TrimSpace(g.Routing.ModelSelection.Strategy) != "" {
		if !allowedRoutingStrategy[g.Routing.ModelSelection.Strategy] {
			return fmt.Errorf("gateway config: llm_gateway.%s.routing.modelSelection.strategy must be one of [priority, cost], got %q", name, g.Routing.ModelSelection.Strategy)
		}
	}
	if g.Routing != nil && len(g.Routing.Tiers) > 0 {
		if err := validateTiers(name, g.Routing.Tiers); err != nil {
			return err
		}
		if err := validateTierCrossField(name, g, cfg); err != nil {
			return err
		}
	}
	return nil
}

// validateTiers enforces the tiers contract for one strategy group:
//   - tier names are limited to the four whitelisted virtual-model names
//     (auto_low/auto_mid/auto_high/auto_max) — typos like auto_medium must
//     fail the save, not silently create an unroutable model;
//   - each tier has a non-empty, non-blank Models list;
//   - strategy, when set, is one of the three intra-tier ordering modes;
//   - fallbackTier, when set, must reference another defined tier and must
//     not form a self-reference or a cycle (bounded walk: at most as many
//     hops as there are tiers).
//
// Duplicate model entries inside a tier are allowed (the same name may map
// to several providers), so no dedup error here.
func validateTiers(group string, tiers map[string]*TierConfig) error {
	for tierName, tier := range tiers {
		if !allowedTierNames[tierName] {
			return fmt.Errorf("gateway config: llm_gateway.%s.routing.tiers.%s: tier name must be one of [auto_low, auto_mid, auto_high, auto_max]", group, tierName)
		}
		if tier == nil {
			return fmt.Errorf("gateway config: llm_gateway.%s.routing.tiers.%s is null", group, tierName)
		}
		if len(tier.Models) == 0 {
			return fmt.Errorf("gateway config: llm_gateway.%s.routing.tiers.%s.models must be a non-empty list", group, tierName)
		}
		for i, m := range tier.Models {
			if strings.TrimSpace(m) == "" {
				return fmt.Errorf("gateway config: llm_gateway.%s.routing.tiers.%s.models[%d] must not be blank", group, tierName, i)
			}
		}
		if strings.TrimSpace(tier.Strategy) != "" && !allowedTierStrategy[tier.Strategy] {
			return fmt.Errorf("gateway config: llm_gateway.%s.routing.tiers.%s.strategy must be one of [priority, session-balance, cost], got %q", group, tierName, tier.Strategy)
		}
		if ft := strings.TrimSpace(tier.FallbackTier); ft != "" {
			if ft == tierName {
				return fmt.Errorf("gateway config: llm_gateway.%s.routing.tiers.%s.fallbackTier must not reference itself", group, tierName)
			}
			target, ok := tiers[ft]
			if !ok || target == nil {
				return fmt.Errorf("gateway config: llm_gateway.%s.routing.tiers.%s.fallbackTier references undefined tier %q", group, tierName, ft)
			}
		}
	}
	// Cycle detection along fallbackTier chains: walk each chain at most
	// len(tiers) hops; exceeding means a cycle (a self-reference was already
	// rejected above, so any cycle here involves >= 2 tiers).
	for tierName := range tiers {
		seen := map[string]bool{tierName: true}
		cur := tiers[tierName]
		for hops := 0; cur != nil && hops < len(tiers); hops++ {
			next := strings.TrimSpace(cur.FallbackTier)
			if next == "" {
				break
			}
			if seen[next] {
				return fmt.Errorf("gateway config: llm_gateway.%s.routing.tiers fallbackTier chain from %s forms a cycle at %s", group, tierName, next)
			}
			seen[next] = true
			cur = tiers[next]
		}
	}
	return nil
}

// validateTierCrossField guards the boundaries between tiers and the other
// model-name namespaces of the same group:
//   - a tier name must not collide with a modelAliases key or a
//     modelCapabilities key — matchModel resolves tiers first, so a collision
//     would silently shadow the alias/capability;
//   - a model_name_mapping pattern must not rewrite a tier name away (the
//     mapping middleware runs before the gateway; rewriting "auto_high" to a
//     concrete model would silently defeat the tier semantics).
//
// Pattern semantics mirror ModelNameMappingMiddleware: a trailing `*` means
// prefix match, anything else is an exact match. The mapping rules come from
// cfg (the YAML being validated), NOT GetConfig(): ParseAndValidate runs
// before the in-memory swap, so the global config still holds the previous
// YAML at this point.
func validateTierCrossField(group string, g *StrategyGroup, cfg *GatewayYaml) error {
	if g.Routing == nil {
		return nil
	}
	for tierName := range g.Routing.Tiers {
		if _, ok := g.Routing.ModelAliases[tierName]; ok {
			return fmt.Errorf("gateway config: llm_gateway.%s: tier name %q collides with a modelAliases key of the same name", group, tierName)
		}
		if _, ok := g.Routing.ModelCapabilities[tierName]; ok {
			return fmt.Errorf("gateway config: llm_gateway.%s: tier name %q collides with a modelCapabilities key of the same name", group, tierName)
		}
	}
	if cfg == nil || len(cfg.ModelNameMapping) == 0 {
		return nil
	}
	for _, rule := range cfg.ModelNameMapping {
		pat, _ := splitMappingRule(rule)
		if pat == "" {
			continue
		}
		hit := false
		for tierName := range g.Routing.Tiers {
			if matchPattern(pat, tierName) {
				hit = true
				break
			}
		}
		if hit {
			return fmt.Errorf("gateway config: llm_gateway.%s: model_name_mapping rule %q would rewrite tier name(s) away; remove or narrow the rule", group, rule)
		}
	}
	return nil
}

func validateRateLimiting(scope string, rl *RateLimiting) error {
	if !rl.Enabled {
		return nil
	}
	if strings.TrimSpace(rl.OverLimitStrategy) != "" && !allowedOverLimitStrategy[rl.OverLimitStrategy] {
		return fmt.Errorf("gateway config: %s.overLimitStrategy must be one of [queue, downgrade, reject], got %q", scope, rl.OverLimitStrategy)
	}
	return nil
}

func LoadConfig() (*GatewayYaml, error) {
	if dbReadOption != nil {
		if val, ok := dbReadOption(OptGatewayRoutingConfigYaml); ok && strings.TrimSpace(val) != "" {
			cfg, err := ParseAndValidate(val)
			if err != nil {
				return nil, fmt.Errorf("gateway config from DB: %w", err)
			}
			return cfg, nil
		}
		if val, ok := dbReadOption(OptGatewayRoutingConfigPath); ok && strings.TrimSpace(val) != "" {
			SetConfigPath(val)
		}
	}

	path := GetConfigPath()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("gateway config: read %s: %w", path, err)
	}
	cfg, err := ParseAndValidate(string(data))
	if err != nil {
		return nil, fmt.Errorf("gateway config from %s: %w", path, err)
	}
	if fi, statErr := os.Stat(path); statErr == nil {
		configMu.Lock()
		lastFileMod = fi.ModTime()
		configMu.Unlock()
	}
	return cfg, nil
}

func SaveConfig(yamlText string) (*ApplyResult, error) {
	cfg, err := ParseAndValidate(yamlText)
	if err != nil {
		return nil, err
	}

	if dbWriteOption != nil {
		if err := dbWriteOption(OptGatewayRoutingConfigYaml, yamlText); err != nil {
			return nil, fmt.Errorf("gateway config: persist to DB: %w", err)
		}
	}

	path := GetConfigPath()
	if path != "" {
		if err := writeFileAtomic(path, []byte(yamlText)); err != nil {
			return nil, fmt.Errorf("gateway config: write %s: %w", path, err)
		}
		if fi, statErr := os.Stat(path); statErr == nil {
			configMu.Lock()
			lastFileMod = fi.ModTime()
			configMu.Unlock()
		}
	}

	swapGlobalConfig(cfg)

	result := &ApplyResult{
		Applied:     true,
		EffectiveAt: time.Now().UTC().Format(time.RFC3339),
	}

	if syncChannels != nil {
		if sr, err := syncChannels(cfg); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("channel sync: %v", err))
		} else if sr != nil {
			result.ChannelsCreated = sr.Created
			result.ChannelsUpdated = sr.Updated
			result.ChannelsDisabled = sr.Disabled
		}
	}
	if syncCost != nil {
		if cr, err := syncCost(cfg); err != nil {
			result.Errors = append(result.Errors, fmt.Sprintf("cost sync: %v", err))
		} else if cr != nil {
			result.PricingUpdated = cr.Updated
		}
	}
	return result, nil
}

// currentYamlText returns the effective gateway YAML text: the DB option
// first (same precedence as LoadConfig), else the config file. ok is false
// when no config exists anywhere.
func currentYamlText() (string, bool) {
	if dbReadOption != nil {
		if val, ok := dbReadOption(OptGatewayRoutingConfigYaml); ok && strings.TrimSpace(val) != "" {
			return val, true
		}
	}
	path := GetConfigPath()
	if path == "" {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(data), true
}

// PersistYamlText validates and persists yamlText through the same path as
// SaveConfig (DB option + atomic file write + in-memory swap) but WITHOUT
// running the config→DB channel/cost sync hooks. It backs the reverse
// channel→YAML sync, where re-running the forward hooks would immediately
// overwrite the very channel change being synced.
func PersistYamlText(yamlText string) error {
	cfg, err := ParseAndValidate(yamlText)
	if err != nil {
		return err
	}

	if dbWriteOption != nil {
		if err := dbWriteOption(OptGatewayRoutingConfigYaml, yamlText); err != nil {
			return fmt.Errorf("gateway config: persist to DB: %w", err)
		}
	}

	path := GetConfigPath()
	if path != "" {
		if err := writeFileAtomic(path, []byte(yamlText)); err != nil {
			return fmt.Errorf("gateway config: write %s: %w", path, err)
		}
		if fi, statErr := os.Stat(path); statErr == nil {
			configMu.Lock()
			lastFileMod = fi.ModTime()
			configMu.Unlock()
		}
	}

	swapGlobalConfig(cfg)
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".gateway-*.yaml.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

func HotReloadConfig() error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	if cfg == nil {
		return nil
	}
	swapGlobalConfig(cfg)
	return nil
}

func InitGatewayConfig() {
	if common.GatewayConfigReloadHook == nil {
		common.GatewayConfigReloadHook = func(yamlText string) error {
			cfg, err := ParseAndValidate(yamlText)
			if err != nil {
				return err
			}
			swapGlobalConfig(cfg)
			return nil
		}
	}
	// Wire up the client ID resolver so model/log.go can map User-Agent
	// strings to friendly client names without importing gateway directly.
	if common.ClientIDResolver == nil {
		common.ClientIDResolver = ResolveClientID
	}
	cfg, err := LoadConfig()
	if err != nil {
		common.SysError("gateway config init: " + err.Error())
		return
	}
	if cfg != nil {
		swapGlobalConfig(cfg)
	}
	startFileWatcher()
}

func StopGatewayConfigWatcher() {
	configMu.Lock()
	if watcherStop != nil {
		close(watcherStop)
		watcherStop = nil
	}
	configMu.Unlock()
	watcherWG.Wait()
}

func startFileWatcher() {
	configMu.Lock()
	if watcherStop != nil {
		configMu.Unlock()
		return
	}
	stop := make(chan struct{})
	watcherStop = stop
	configMu.Unlock()

	watcherWG.Add(1)
	go func() {
		defer watcherWG.Done()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				path := GetConfigPath()
				if path == "" {
					continue
				}
				fi, err := os.Stat(path)
				if err != nil {
					continue
				}
				configMu.RLock()
				prev := lastFileMod
				configMu.RUnlock()
				if !fi.ModTime().After(prev) {
					continue
				}
				if err := HotReloadConfig(); err != nil {
					common.SysError("gateway config hot reload: " + err.Error())
					continue
				}
				configMu.Lock()
				lastFileMod = fi.ModTime()
				configMu.Unlock()
			}
		}
	}()
}

func HandleGatewayOption(key, value string) bool {
	switch key {
	case OptGatewayRoutingConfigPath:
		SetConfigPath(value)
		return true
	case OptGatewayRoutingConfigYaml:
		if strings.TrimSpace(value) == "" {
			return true
		}
		cfg, err := ParseAndValidate(value)
		if err != nil {
			common.SysError("gateway config option update: " + err.Error())
			return true
		}
		swapGlobalConfig(cfg)
		return true
	case OptGatewayRoutingEnabled,
		OptGatewayAffinityEnabled,
		OptGatewayChannelAutoSync,
		OptGatewayCostSyncEnabled:
		return true
	}
	return false
}

func RegisterGatewayOptionHooks() {}

func HandleGatewayOptionUpdate(yamlText string) error {
	if strings.TrimSpace(yamlText) == "" {
		return nil
	}
	cfg, err := ParseAndValidate(yamlText)
	if err != nil {
		return err
	}
	swapGlobalConfig(cfg)
	return nil
}
