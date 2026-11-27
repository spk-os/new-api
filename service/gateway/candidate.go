package gateway

import (
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

// capabilityModels resolves the capability list for capName from the
// profile's modelCapabilities map. Entries support the "[HH-HH]model"
// time-window syntax: returns (windowEntries, bareOrPlain, anyWindowed)
// where windowEntries holds the parsed list (with bare entries kept in
// order for fallback) and anyWindowed reports whether at least one entry
// carried a window. A plain list (no windows) returns the models as-is.
func capabilityModels(p *EffectiveProfile, capName string) (entries []timeWindowEntry, anyWindowed bool, configured bool) {
	if p == nil || p.Routing == nil || p.Routing.ModelCapabilities == nil {
		return nil, false, false
	}
	raw, ok := p.Routing.ModelCapabilities[capName]
	if !ok {
		return nil, false, false
	}
	for _, item := range raw {
		e, err := parseTimeWindowEntry(item)
		if err != nil {
			continue // save-time validate rejects bad entries; defensive here
		}
		if e.hasWindow() {
			anyWindowed = true
		}
		entries = append(entries, e)
	}
	return entries, anyWindowed, len(entries) > 0
}

// stampWindowRank sets WindowRank on candidates of an "auto" request whose
// capability list carried time windows: 0 for the active window's model,
// 1 for every other candidate. No-op for lists without windows (all
// candidates stay at the init value).
func stampWindowRank(out []*Candidate, entries []timeWindowEntry, now time.Time) {
	if len(entries) == 0 {
		return
	}
	active := pickTimeWindowModel(entries, now)
	for _, cand := range out {
		if cand == nil {
			continue
		}
		if cand.ActualModel == active {
			cand.WindowRank = 0
		} else {
			cand.WindowRank = 1
		}
	}
}

// orderedDispatchModels returns the model list an ordered dispatch request
// (auto/auto-free/auto-<capability> capability list, or a model alias list
// with more than one model) resolves to, or nil when the request has no
// ordered list. Bare models listed by tag fallback are not reported here.
func orderedDispatchModels(profile *EffectiveProfile, requestModel string) []string {
	if profile == nil || profile.Routing == nil {
		return nil
	}
	switch {
	case requestModel == "" || requestModel == "auto":
		if list := profile.Routing.ModelCapabilities["auto"]; len(list) > 0 {
			return list
		}
	case requestModel == "auto-free":
		if list := profile.Routing.ModelCapabilities["free"]; len(list) > 0 {
			return list
		}
	case strings.HasPrefix(requestModel, "auto-"):
		if list := profile.Routing.ModelCapabilities[strings.TrimPrefix(requestModel, "auto-")]; len(list) > 0 {
			return list
		}
	default:
		if list := aliasModels(profile.Routing.ModelAliases, requestModel); len(list) > 1 {
			return list
		}
	}
	return nil
}

// stampOrderedChain marks the candidates reachable through the ordered
// dispatch list with their failover position: GateRank 0 for the model the
// list currently selects (pickTimeWindowModel semantics), 1..n for the other
// listed models by config position (-1 for models not on the list). GateRank
// is stamped on every candidate of the dispatch model — an admin listing a
// model means that model first, whatever provider serves it — which is what
// puts the whole model ahead of the rest as the primary target. Every listed
// candidate is also marked OrderedChain so the retry layer may fail over
// along the list; no-op when there is no ordered list.
func stampOrderedChain(out []*Candidate, list []string, now time.Time) {
	if len(list) == 0 {
		return
	}
	entries := make([]timeWindowEntry, 0, len(list))
	for _, item := range list {
		if e, err := parseTimeWindowEntry(item); err == nil {
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		return
	}
	dispatch := pickTimeWindowModel(entries, now)
	rank := make(map[string]int, len(entries))
	rank[dispatch] = 0
	next := 1
	for _, e := range entries {
		if _, ok := rank[e.Model]; ok {
			continue
		}
		rank[e.Model] = next
		next++
	}
	for _, cand := range out {
		if cand == nil {
			continue
		}
		r, ok := rank[cand.ActualModel]
		if !ok {
			continue
		}
		cand.GateRank = r
		// Every listed model is a failover link; the retry layer walks them
		// in GateRank order so a failing head falls through to the tail.
		cand.OrderedChain = true
	}
}

// prependChainModel puts the list's dispatch model first when the provider
// order had already selected an equivalent model outside the list (e.g. an
// exact-match model on an earlier provider). This preserves the historical
// "exact model beats list" behavior, but only as a fallback — the dispatch
// model is tried first and the exact match remains in the chain behind it.
func prependChainModel(out []*Candidate, list []string, now time.Time) []*Candidate {
	if len(list) == 0 || len(out) == 0 {
		return out
	}
	// Only the dispatch model (GateRank 0) belongs at the front; other chain
	// links may already be present further back without making it a no-op.
	for _, cand := range out {
		if cand != nil && cand.OrderedChain && cand.GateRank == 0 {
			return out
		}
	}
	entries := make([]timeWindowEntry, 0, len(list))
	for _, item := range list {
		if e, err := parseTimeWindowEntry(item); err == nil {
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		return out
	}
	dispatch := pickTimeWindowModel(entries, now)
	for i, cand := range out {
		if cand != nil && cand.ActualModel == dispatch {
			reordered := make([]*Candidate, 0, len(out))
			reordered = append(reordered, cand)
			reordered = append(reordered, out[:i]...)
			return append(reordered, out[i+1:]...)
		}
	}
	return out
}

// mappingChainActive reports whether the request was rewritten by a
// model_name_mapping replacement list (the mapping middleware recorded the
// chain). The chain models carry no capability list — the mapped model is an
// explicit admin intent — but their order is still a failover priority.
// mappingChainActive reports whether ModelNameMappingMiddleware rewrote this
// request to the head of an ordered mapping chain (head plus failover
// targets).
func mappingChainActive(c *gin.Context) bool {
	return len(mappingChainModels(c)) > 1
}

func BuildCandidates(profile *EffectiveProfile, requestModel string, opts *GatewayOptions) []*Candidate {
	return buildCandidates(profile, requestModel, opts, nil)
}

// onMappingChain reports whether model is a member of the mapping chain, by
// name or through a configured model alias that expands to it.
func onMappingChain(chain []string, profile *EffectiveProfile, model string) bool {
	for _, member := range chain {
		if member == model {
			return true
		}
		if profile != nil && profile.Routing != nil && aliasMatch(profile.Routing.ModelAliases, member, model) {
			return true
		}
	}
	return false
}

func buildCandidates(profile *EffectiveProfile, requestModel string, opts *GatewayOptions, c *gin.Context) []*Candidate {
	cfg := GetConfig()
	if cfg == nil || cfg.Providers == nil {
		return nil
	}
	now := timeWindowNowFunc()

	pids := make([]string, 0, len(cfg.Providers))
	for pid := range cfg.Providers {
		pids = append(pids, pid)
	}
	sort.SliceStable(pids, func(i, j int) bool {
		pi, pj := cfg.Providers[pids[i]], cfg.Providers[pids[j]]
		oi, oj := 0, 0
		if pi != nil {
			oi = pi.Order
		}
		if pj != nil {
			oj = pj.Order
		}
		if oi != oj {
			return oi < oj
		}
		return pids[i] < pids[j]
	})

	var out []*Candidate
	for _, pid := range pids {
		p := cfg.Providers[pid]
		if p == nil || !p.Enabled {
			continue
		}
		// A provider in cooldown stays in the candidate set: excluding it
		// here emptied the whole set exactly when every provider was
		// rate-limited, and BuildGatewayPlan then returned no plan — the
		// request fell to the native zero-backoff retry path and hammered
		// the upstream that had just returned 429. The cooldown now only
		// demotes a provider's candidates in the sort (sortCandidates via
		// BuildGatewayPlan's pick) — it never removes the last option.
		if opts != nil && len(opts.PreferProviders) > 0 && !contains(opts.PreferProviders, pid) {
			continue
		}
		// A model_name_mapping chain request reaches this function with the body
		// already rewritten to the chain head. Providers usually list the chain
		// models under their real names, not the mapped head, so every chain
		// member reachable from this provider is expanded as a candidate of that
		// group; stampOrderedChain then gives them their list position and the
		// retry layer fails over along the list.
		chain := mappingChainModels(c)
		for _, mg := range sortByOrder(p.Models) {
			if mg == nil || !mg.Enabled {
				continue
			}
			for _, m := range splitCSV(mg.Model) {
				tierIdx := -1
				if isTierName(requestModel) {
					if idx, ok := tierCandidateModel(profile, requestModel, m); ok {
						tierIdx = idx
					} else {
						continue
					}
				}
				if !matchModel(m, mg, requestModel, profile) && (!mappingChainActive(c) || !onMappingChain(chain, profile, m)) {
					continue
				}
				cand := newCandidate(pid, p, mg, m)
				cand.TierIndex = tierIdx
				cand.WindowRank = -1
				out = append(out, cand)
			}
		}
	}

	// Ordered dispatch lists (capability list or alias list): stamp the
	// model's failover position so the list's config order wins over
	// provider order, then keep the list's current model first.
	list := orderedDispatchModels(profile, requestModel)
	if mappingChainActive(c) {
		list = mappingChainModels(c)
	}
	stampOrderedChain(out, list, now)
	out = prependChainModel(out, list, now)

	// "auto" requests whose capability list carries "[HH-HH]" time windows:
	// stamp the per-candidate window rank so sortCandidates can put the
	// active window's model ahead of provider order.
	if requestModel == "auto" {
		if entries, anyWindowed, configured := capabilityModels(profile, "auto"); anyWindowed && configured {
			stampWindowRank(out, entries, now)
		}
	}

	sortCandidates(out, profile, opts)
	return out
}

func newCandidate(pid string, p *Provider, mg *ModelGroup, actualModel string) *Candidate {
	return &Candidate{
		ProviderId:   pid,
		ProviderName: p.Name,
		ChannelId:    0,
		KeyIndex:     0,
		Keys:         splitCSV(p.Key),
		ModelGroup:   mg.Name,
		ActualModel:  actualModel,
		IsFree:       hasTag(mg, "free"),
		GateRank:     -1,
	}
}

// gateRankUnlisted sorts models that are reachable outside the ordered
// dispatch list (exact name or tag fallback) behind every listed model.
const gateRankUnlisted = 1 << 20

// allowedTierNames is the closed set of tier virtual-model names. Tiers live
// under routing.tiers; a name outside this set is rejected by validateTiers.
var allowedTierNames = map[string]bool{
	"auto_low":  true,
	"auto_mid":  true,
	"auto_high": true,
	"auto_max":  true,
}

// isTierName reports whether s is one of the four tier virtual-model names.
// Exact-match only — the "auto-" prefix branch below must keep handling
// capability names (auto-coding etc.) that are NOT tiers.
func isTierName(s string) bool {
	return allowedTierNames[s]
}

// tierModelIndex returns the position of model m inside tier's Models array
// (0-based), resolving through modelAliases exactly like matchModel's exact
// path: first a direct name match, then aliases whose expansion contains m.
// -1 = m is not a member of the tier.
func tierModelIndex(p *EffectiveProfile, tier *TierConfig, m string) int {
	if tier == nil {
		return -1
	}
	for i, name := range tier.Models {
		if name == m {
			return i
		}
	}
	// Alias resolution: a tier entry may name an alias ("gpt-4") whose
	// expansion lists concrete models. Use matchModel's exact/alias semantics
	// against the alias entry so tier membership follows the same rules the
	// default matchModel path enforces.
	for i, name := range tier.Models {
		if matchModel(m, nil, name, p) {
			return i
		}
	}
	return -1
}

// tierCandidateModel reports whether provider model m belongs to the tier
// named by tierName, and returns its Models-array index.
func tierCandidateModel(p *EffectiveProfile, tierName, m string) (int, bool) {
	if p == nil || p.Routing == nil || p.Routing.Tiers == nil {
		return -1, false
	}
	tier := p.Routing.Tiers[tierName]
	if tier == nil || len(tier.Models) == 0 {
		return -1, false
	}
	if idx := tierModelIndex(p, tier, m); idx >= 0 {
		return idx, true
	}
	// matchModel's default branch already covers aliases against the profile;
	// tierModelIndex above covers the alias-inside-tier case. Nothing else.
	return -1, false
}

// matchCapabilityEntry reports whether model m is reachable through the
// modelCapabilities list at now. The list may mix plain names and
// "[HH-HH]model" time-windowed entries. The time window is a hard constraint
// on the whole list: a plain name always matches (non-windowed lists keep
// their historical behavior), while a windowed entry matches only inside its
// window — an out-of-window windowed model never takes load, not even as a
// fallback. A list whose windowed entries all miss the current hour yields no
// match at all.
func matchCapabilityEntry(list []string, m string, now time.Time) bool {
	entries := make([]timeWindowEntry, 0, len(list))
	anyWindowed := false
	for _, item := range list {
		e, err := parseTimeWindowEntry(item)
		if err != nil {
			continue // save-time validate rejects bad entries; defensive here
		}
		if e.hasWindow() {
			anyWindowed = true
		}
		entries = append(entries, e)
		if !e.hasWindow() && e.Model == m {
			return true
		}
	}
	if !anyWindowed {
		return false
	}
	// The chain the list resolves to at this moment (active window's entries
	// plus bare entries) is the set of models that may take load now.
	for _, e := range entries {
		if e.hasWindow() && timeWindowEntryActive(e, now) && e.Model == m {
			return true
		}
	}
	return false
}

func matchModel(m string, mg *ModelGroup, req string, p *EffectiveProfile) bool {
	switch {
	case isTierName(req):
		// Tier virtual model: only the tier's member models match. The
		// tier index is stamped on the candidate by BuildCandidates so the
		// sort layer can put the admin's model order first.
		_, ok := tierCandidateModel(p, req, m)
		return ok
	case req == "" || req == "auto":
		return true
	case req == "auto-free":
		// "free" is a real capability key too: honor a configured
		// modelCapabilities.free list (with "[HH-HH]" time windows) before
		// falling back to the historical free-tag match.
		if p != nil && p.Routing != nil && p.Routing.ModelCapabilities != nil {
			if list, ok := p.Routing.ModelCapabilities["free"]; ok {
				if matchCapabilityEntry(list, m, timeWindowNowFunc()) {
					return true
				}
			}
		}
		return hasTag(mg, "free")
	case strings.HasPrefix(req, "auto-"):
		capName := strings.TrimPrefix(req, "auto-")
		if p != nil && p.Routing != nil && p.Routing.ModelCapabilities != nil {
			if list, ok := p.Routing.ModelCapabilities[capName]; ok {
				if matchCapabilityEntry(list, m, timeWindowNowFunc()) {
					return true
				}
			}
		}
		return hasTag(mg, capName)
	default:
		if m == req {
			return true
		}
		if p != nil && p.Routing != nil {
			return aliasMatch(p.Routing.ModelAliases, req, m)
		}
		return false
	}
}

func sortCandidates(cs []*Candidate, p *EffectiveProfile, opts *GatewayOptions) {
	costFirst := false
	if p != nil && p.Routing != nil && p.Routing.ModelSelection != nil &&
		p.Routing.ModelSelection.Strategy == "cost" {
		costFirst = true
	}
	if opts != nil && opts.PreferFree {
		costFirst = true
	}
	// A tier's own strategy can force cost-first ordering for its candidates
	// (tier strategy outranks the group-level ModelSelection).
	tierCostFirst := false
	if p != nil && p.Routing != nil && len(p.Routing.Tiers) > 0 {
		for _, tier := range p.Routing.Tiers {
			if tier != nil && tier.Strategy == "cost" {
				costFirst = true
				tierCostFirst = true
				break
			}
		}
	}
	sort.SliceStable(cs, func(i, j int) bool {
		// Tier requests: the tier Models-array order (TierIndex) is the
		// admin's model priority and outranks everything else — except a
		// tier-level cost strategy, which puts free models first inside that
		// tier. costFirst here also covers the group-level cost strategy and
		// the prefer_free request option, both of which rank free models
		// above the tier model order as well.
		if cs[i].TierIndex >= 0 && cs[j].TierIndex >= 0 && cs[i].TierIndex != cs[j].TierIndex && !tierCostFirst {
			return cs[i].TierIndex < cs[j].TierIndex
		}
		// Ordered dispatch lists (alias / capability list): the list's config
		// order is the admin's failover priority and outranks provider order.
		// The list's current model (GateRank 0) and its other models (1..n)
		// share the same rank whatever provider serves them; models absent
		// from the list (-1) rank behind every listed one, which keeps the
		// historical "exact model beats list" as a fallback only.
		if cs[i].GateRank != cs[j].GateRank {
			gi, gj := cs[i].GateRank, cs[j].GateRank
			if gi < 0 {
				gi = gateRankUnlisted
			}
			if gj < 0 {
				gj = gateRankUnlisted
			}
			if gi != gj {
				return gi < gj
			}
		}
		// Time-windowed "auto" capability lists: the active window's model
		// (WindowRank 0) ranks above the rest (1) but below tiers and the
		// cost strategies — an admin declaring windows wants time-based
		// dispatch to win over provider order, not over an explicit
		// cost-first intent.
		if !costFirst && cs[i].WindowRank != cs[j].WindowRank &&
			cs[i].WindowRank >= 0 && cs[j].WindowRank >= 0 {
			return cs[i].WindowRank < cs[j].WindowRank
		}
		if costFirst && cs[i].IsFree != cs[j].IsFree {
			return cs[i].IsFree
		}
		oi := effectiveProviderOrder(cs[i].ProviderId, p)
		oj := effectiveProviderOrder(cs[j].ProviderId, p)
		if oi != oj {
			return oi < oj
		}
		return false
	})
}

func effectiveProviderOrder(providerId string, profile *EffectiveProfile) int {
	if profile != nil && profile.ProviderOrderOverride != nil {
		if o, ok := profile.ProviderOrderOverride[providerId]; ok {
			return o
		}
	}
	cfg := GetConfig()
	if cfg == nil || cfg.Providers == nil {
		return 0
	}
	if p, ok := cfg.Providers[providerId]; ok && p != nil {
		return p.Order
	}
	return 0
}

func aliasMatch(aliases map[string]interface{}, requested, actual string) bool {
	if aliases == nil {
		return false
	}
	if _, ok := aliases[requested]; !ok {
		return false
	}
	return contains(aliasModels(aliases, requested), actual)
}

// aliasModels returns the alias list for requested in config order (the
// failover priority), or nil when the alias is not configured.
func aliasModels(aliases map[string]interface{}, requested string) []string {
	if aliases == nil {
		return nil
	}
	v, ok := aliases[requested]
	if !ok {
		return nil
	}
	switch t := v.(type) {
	case string:
		if t == "" {
			return nil
		}
		return []string{t}
	case []string:
		return t
	case []interface{}:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func hasTag(mg *ModelGroup, tag string) bool {
	if mg == nil {
		return false
	}
	for _, t := range mg.Tags {
		if t == tag {
			return true
		}
	}
	return false
}

// splitCSV splits a comma-separated field (provider key, model list) into
// segments. Segments containing commas or quotes (e.g. credential JSON keys
// synced back into the YAML by the gateway reverse sync) are wrapped in
// double quotes with inner quotes escaped as ""; quoted segments are
// unescaped here so callers always see the raw value. Unquoted input parses
// exactly like a plain comma split with whitespace trimming.
func splitCSV(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []string
	var cur strings.Builder
	inQuotes := false
	quoteStarted := false
	flush := func() {
		seg := cur.String()
		if !quoteStarted {
			seg = strings.TrimSpace(seg)
		}
		if seg != "" {
			out = append(out, seg)
		}
		cur.Reset()
		quoteStarted = false
	}
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == '"' && (i == 0 || runes[i-1] == ',' || strings.TrimSpace(cur.String()) == "") && !inQuotes && !quoteStarted:
			// segment opens with a quote
			inQuotes = true
			quoteStarted = true
		case r == '"' && inQuotes:
			if i+1 < len(runes) && runes[i+1] == '"' {
				cur.WriteRune('"')
				i++
			} else {
				inQuotes = false
			}
		case r == ',' && !inQuotes:
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

func sortByOrder(groups []*ModelGroup) []*ModelGroup {
	out := make([]*ModelGroup, len(groups))
	copy(out, groups)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i] == nil || out[j] == nil {
			return out[j] == nil
		}
		return out[i].Order < out[j].Order
	})
	return out
}

// VirtualModelNames returns the virtual model names the gateway can route —
// derived from modelAliases keys and modelCapabilities keys (prefixed with
// "auto-"), plus the hardcoded "auto" and "auto-free". These are not real
// channel models; the strategy middleware rewrites them to a real model at
// request time (see matchModel). Exposing them in GET /v1/models lets agents
// discover and use the gateway's auto-routing entry points.
//
// The set is the union across every enabled strategy group (each merged with
// the default group via ResolveEffectiveProfile, so default capabilities also
// apply to non-default groups). Returns nil when gateway routing is disabled
// or no config is loaded, so callers can treat the slice as optional.
func VirtualModelNames() []string {
	if !common.GatewayRoutingEnabled {
		return nil
	}
	cfg := GetConfig()
	if cfg == nil || len(cfg.LLMGateway) == 0 {
		return nil
	}

	set := make(map[string]struct{})
	// matchModel routes these two unconditionally (case req == "auto" / "auto-free"),
	// so they are always callable virtual models when the gateway is on.
	set["auto"] = struct{}{}
	set["auto-free"] = struct{}{}

	for name, group := range cfg.LLMGateway {
		if group == nil {
			continue
		}
		if group.Enabled != nil && !*group.Enabled {
			continue
		}
		// ResolveEffectiveProfile merges default into this group, so default's
		// capabilities/aliases are captured once per group; the map dedups.
		prof := ResolveEffectiveProfile(name, "", "", "")
		if prof == nil || prof.Routing == nil {
			continue
		}
		for capName := range prof.Routing.ModelCapabilities {
			if capName == "" {
				continue
			}
			set["auto-"+capName] = struct{}{}
		}
		for alias := range prof.Routing.ModelAliases {
			if alias == "" {
				continue
			}
			set[alias] = struct{}{}
		}
		// Configured tiers are callable virtual models exactly like aliases;
		// only the four whitelisted names are exposed (validateTiers enforces
		// the set, the guard here keeps /v1/models clean even if a bad config
		// somehow reached memory).
		for tierName := range prof.Routing.Tiers {
			if allowedTierNames[tierName] {
				set[tierName] = struct{}{}
			}
		}
	}

	// Drop the two hardcoded entries if no group declared any routing content —
	// otherwise we'd advertise auto/auto-free even when the gateway has no
	// aliases/capabilities configured at all.
	if len(set) <= 2 {
		// keep them only when at least one alias/capability/tier was collected
		_, hasAliasOrCap := peekRouting(cfg)
		if !hasAliasOrCap {
			return nil
		}
	}

	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// peekRouting reports whether any enabled strategy group (merged with default)
// declares modelAliases, modelCapabilities or tiers. Used by VirtualModelNames
// to decide whether the hardcoded "auto"/"auto-free" entries should be
// advertised.
func peekRouting(cfg *GatewayYaml) (string, bool) {
	for name, group := range cfg.LLMGateway {
		if group == nil {
			continue
		}
		if group.Enabled != nil && !*group.Enabled {
			continue
		}
		prof := ResolveEffectiveProfile(name, "", "", "")
		if prof == nil || prof.Routing == nil {
			continue
		}
		if len(prof.Routing.ModelCapabilities) > 0 || len(prof.Routing.ModelAliases) > 0 ||
			len(prof.Routing.Tiers) > 0 {
			return name, true
		}
	}
	return "", false
}

func contains(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}
