package gateway

// 时间窗模型条目（time-windowed model entry）。
//
// model_name_mapping 的 replacement 与 routing.modelCapabilities 的列表项
// 支持 "[HH-HH]model" 时间窗语法：当前小时落在窗内时该条目优先级最高，
// 裸条目（未配置时间窗的）次之，带窗但当前不命中的条目与裸条目同级、
// 按配置顺序参与排序。窗口按本地小时解释：[01-08] 覆盖 01:00:00–08:59:59；
// start > end 表示跨午夜（[22-06] 覆盖 22 点与次日 06 点前，含两端）。
// 一个模型可挂多个窗口（重复 "[HH-HH]" 前缀），任一窗口命中即生效。
//
// 示例（model_name_mapping）：
//
//	'agent-tester:[01-08]hy4-preview,[09-23]step-5-preview'
//	→ 1~8 点优先 hy4-preview，9~23 点优先 step-5-preview，其余小时
//	  无裸条目可退，按配置顺序取第一条（hy4-preview）。
//
//	'agent-reviewer:[01-08]hy4-preview, [18-08][12-14]deepseek-v4.1-flash'
//	→ 1~8 点优先 hy4-preview；18 点到次日 08 点与 12~14 点优先
//	  deepseek-v4.1-flash（两个窗口共享一个模型），其余小时无裸条目
//	  可退，按配置顺序取第一条（hy4-preview）。
//
// 模型名尾部可用一对括号声明推理档位（effort）："hw_glm-5.3(high)"。括号
// 只认 none/minimal/low/medium/high/xhigh/max，写错在配置保存时即报错；
// 档位是逐条目的，逗号后的 failover 目标各自独立，不写就是"不配置"。

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	kitreasoning "github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
)

// timeWindowNowFunc 是可替换时钟，测试用它驱动时间切换（与
// dailyTierNowFunc 同一模式）。
var timeWindowNowFunc = time.Now

// timeWindowEntry 是一条带可选时间窗的模型条目。Windows 为空表示裸条目；
// 非空时每个元素是一个 [start,end] 窗口（小时 0-23，含两端，start > end
// 表示跨午夜），任一窗口命中当前小时即视为条目命中。
type timeWindowEntry struct {
	Windows [][2]int
	Model   string
	// Effort 是模型名尾部括号里声明的推理档位（none/minimal/low/medium/
	// high/xhigh/max），空串表示条目没有配置档位。Model 已剥掉括号后缀，
	// 始终是可路由的纯模型名。
	Effort string
}

// effortSuffixRe 匹配模型名末尾的 "(档位)"；括号内不允许再嵌套括号。
var effortSuffixRe = regexp.MustCompile(`\(([^()]*)\)$`)

// splitEffortSuffix 从模型名尾部剥出括号档位，返回纯模型名与档位。模型名
// 不以括号结尾时原样返回、档位为空。括号里的值不是合法档位时报错，而不是
// 把它当作模型名的一部分——静默带着括号去路由只会得到一个查无此模型的 503。
func splitEffortSuffix(model string) (string, string, error) {
	m := effortSuffixRe.FindStringSubmatch(model)
	if m == nil {
		// 名字里有括号但结尾不是一个完整的 "(档位)"（如 "m(high"、"m)high("）：
		// 必然是笔误，报错而不是按字面模型名保存后在运行期 503。
		if strings.ContainsAny(model, "()") {
			return "", "", fmt.Errorf("malformed effort suffix in %q: expected a trailing \"(effort)\"", model)
		}
		return model, "", nil
	}
	effort, err := kitreasoning.ParseEffort(m[1])
	if err != nil || effort == "" {
		return "", "", fmt.Errorf("invalid effort %q in %q: must be one of none/minimal/low/medium/high/xhigh/max", m[1], model)
	}
	base := strings.TrimSpace(model[:len(model)-len(m[0])])
	if base == "" {
		return "", "", fmt.Errorf("missing model name before effort %q", model)
	}
	// 剥掉一个括号后名字里还剩括号，说明写了两个档位（如 "m(high)(low)"）：
	// 第二个必然是笔误，报错而不是把它当模型名的一部分去路由。
	if strings.ContainsAny(base, "()") {
		return "", "", fmt.Errorf("model name %q in %q must not contain parentheses", base, model)
	}
	return base, string(effort), nil
}

// hasWindow 报告条目是否携带时间窗。
func (e timeWindowEntry) hasWindow() bool {
	return len(e.Windows) > 0
}

// timeWindowRe 匹配单个 "[HH-HH]" 前缀；小时允许 1~2 位数字
// （[1-8] == [01-08]）。多窗口条目由 parseTimeWindowEntry 循环剥前缀解析。
var timeWindowRe = regexp.MustCompile(`^\[(\d{1,2})-(\d{1,2})\]`)

// parseTimeWindowEntry 解析单条 "…[HH-HH]model" 或裸 "model"：任意个
// "[HH-HH]" 前缀组成窗口列表，剩余部分是模型名。窗口间允许空白。模型名按
// 字面保留（capability/alias 列表用），不识别括号档位。
func parseTimeWindowEntry(s string) (timeWindowEntry, error) {
	return parseModelEntry(s, false)
}

// parseEffortEntry 与 parseTimeWindowEntry 同，但额外识别模型名尾部的
// "(档位)" 后缀，解析后存进 Effort，Model 只留纯模型名。model_name_mapping
// 的 replacement 用它；其余列表（modelCapabilities、modelAliases）不认档位，
// 模型名保持字面，避免悄悄改掉别人的路由目标。
func parseEffortEntry(s string) (timeWindowEntry, error) {
	return parseModelEntry(s, true)
}

func parseModelEntry(s string, withEffort bool) (timeWindowEntry, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return timeWindowEntry{}, fmt.Errorf("empty model entry")
	}
	var windows [][2]int
	rest := s
	for {
		rest = strings.TrimLeft(rest, " \t")
		m := timeWindowRe.FindStringSubmatch(rest)
		if m == nil {
			break
		}
		start, err1 := strconv.Atoi(m[1])
		end, err2 := strconv.Atoi(m[2])
		if err1 != nil || err2 != nil {
			return timeWindowEntry{}, fmt.Errorf("invalid hour in %q", s)
		}
		if start > 23 || end > 23 {
			return timeWindowEntry{}, fmt.Errorf("hour out of range [00-23] in %q", s)
		}
		windows = append(windows, [2]int{start, end})
		rest = rest[len(m[0]):]
	}
	if len(windows) > 0 {
		model := strings.TrimSpace(rest)
		if model == "" {
			return timeWindowEntry{}, fmt.Errorf("missing model name in %q", s)
		}
		if strings.HasPrefix(model, "[") {
			return timeWindowEntry{}, fmt.Errorf("malformed time window in %q", s)
		}
		base, effort, err := splitEntryModel(model, withEffort)
		if err != nil {
			return timeWindowEntry{}, err
		}
		return timeWindowEntry{Windows: windows, Model: base, Effort: effort}, nil
	}
	if strings.HasPrefix(s, "[") {
		return timeWindowEntry{}, fmt.Errorf("malformed time window in %q", s)
	}
	base, effort, err := splitEntryModel(s, withEffort)
	if err != nil {
		return timeWindowEntry{}, err
	}
	return timeWindowEntry{Model: base, Effort: effort}, nil
}

func splitEntryModel(model string, withEffort bool) (string, string, error) {
	if !withEffort {
		return model, "", nil
	}
	return splitEffortSuffix(model)
}

// parseTimeWindowEntries 解析逗号分隔的条目列表（model_name_mapping 的
// replacement）。空列表报错；任一条格式错误整体报错，调用方（validate）
// 在配置保存时拦截。
func parseTimeWindowEntries(s string) ([]timeWindowEntry, error) {
	return parseEntries(s, false)
}

// parseEffortEntries 与 parseTimeWindowEntries 同，但每个条目额外识别模型名
// 尾部的 "(档位)" 后缀。
func parseEffortEntries(s string) ([]timeWindowEntry, error) {
	return parseEntries(s, true)
}

func parseEntries(s string, withEffort bool) ([]timeWindowEntry, error) {
	parts := strings.Split(s, ",")
	entries := make([]timeWindowEntry, 0, len(parts))
	for _, p := range parts {
		e, err := parseModelEntry(p, withEffort)
		if err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no model entries in %q", s)
	}
	return entries, nil
}

// hourInTimeWindow 报告 hour（0-23）是否落在 [start,end] 窗内（含两端；
// start > end 表示跨午夜）。
func hourInTimeWindow(hour, start, end int) bool {
	if start <= end {
		return hour >= start && hour <= end
	}
	return hour >= start || hour <= end
}

// rank 返回条目在 now 时刻的优先级组：0 = 任一窗口命中（最高），
// 1 = 裸条目或全部窗口不命中（fallback，按配置顺序）。
func (e timeWindowEntry) rank(now time.Time) int {
	hour := now.Hour()
	for _, w := range e.Windows {
		if hourInTimeWindow(hour, w[0], w[1]) {
			return 0
		}
	}
	return 1
}

// pickTimeWindowModel 按时间优先级从条目列表选出目标模型：
//  1. 窗命中的条目，配置顺序取第一条（最高优先级）；
//  2. 无命中时取第一条裸条目（显式 fallback）；
//  3. 全部带窗且均不命中时取第一条（配置顺序当优先级）。
//
// entries 非空由调用方保证（validate 拒绝空列表）。
func pickTimeWindowModel(entries []timeWindowEntry, now time.Time) string {
	for _, e := range entries {
		if e.rank(now) == 0 {
			return e.Model
		}
	}
	for _, e := range entries {
		if !e.hasWindow() {
			return e.Model
		}
	}
	return entries[0].Model
}

// timeWindowChain 严格按时间构造 failover 链（管理员契约：时间窗约束整条
// 链，不只链首）：
//  1. 链首 = 当前时刻命中的窗条目（配置顺序第一条命中者）；
//  2. 其后 = 裸条目，按配置顺序（failover 目标）；
//  3. 带窗但当前不命中的条目被完全排除——它们有自己的服务时段，窗外
//     不得承接负载；
//  4. 全部带窗且均不命中 → 返回 nil（链空），调用方按"链上无可用模型"
//     处理，请求直接失败，不回落任何模型。
//
// 去重保序（首个出现的位置为准）。裸列表（无任何窗口）返回全部条目，
// 行为与配置顺序一致。
func timeWindowChain(entries []timeWindowEntry, now time.Time) []string {
	chain := timeWindowEntryChain(entries, now)
	models := make([]string, 0, len(chain))
	for _, e := range chain {
		models = append(models, e.Model)
	}
	return models
}

// timeWindowEntryChain 是 timeWindowChain 的条目版：排序规则与去重口径完全
// 相同（按模型名去重，首个出现的位置为准），但每个成员带着自己的档位，
// failover 切到下一个模型时用的是那个模型自己的档位。
func timeWindowEntryChain(entries []timeWindowEntry, now time.Time) []timeWindowEntry {
	var chain []timeWindowEntry
	seen := map[string]bool{}
	add := func(e timeWindowEntry) {
		if e.Model == "" || seen[e.Model] {
			return
		}
		seen[e.Model] = true
		chain = append(chain, e)
	}
	for _, e := range entries {
		if e.hasWindow() && e.rank(now) == 0 {
			add(e)
		}
	}
	for _, e := range entries {
		if !e.hasWindow() {
			add(e)
		}
	}
	return chain
}

// timeWindowChainActive 报告条目 m 在 now 时刻是否承接负载：裸条目始终
// 可用；带窗条目仅在其任一窗口命中当前小时时可用。带窗条目窗外一律
// 返回 false —— 时间窗是硬约束，不参与兜底。
func timeWindowEntryActive(e timeWindowEntry, now time.Time) bool {
	if !e.hasWindow() {
		return true
	}
	return e.rank(now) == 0
}
