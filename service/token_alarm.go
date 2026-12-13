package service

// Token usage alarm: fires when a single request exceeds a token threshold
// or the rolling per-minute token total exceeds a threshold. Alarms go to the
// unified alarm center (spk-dashboard /api/alarms/events) first; only when the
// ingest fails (non-2xx / network error / timeout) do they fall back to the
// spk-os-alarm Feishu webhook (direct POST, no HMAC signature — the
// spk-os-alarm webhook is not configured with a secret).
//
// Two alarm kinds dedupe independently: after a kind fires it is suppressed
// for `Alarm.Interval` (default 10 min). State is in-memory only (no DB
// writes), per the user's "不用db" requirement — minute bucket + dedupe map.

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/gateway"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

// DefaultFeishuAlarmWebhook is the compiled-in spk-os-alarm Feishu webhook,
// used when gateway config alarm.feishu-webhook is empty. Keeping the URL here
// lets us rotate it without a code change only when the YAML override is set;
// when unset we fall back to this constant so alarms work out of the box.
const DefaultFeishuAlarmWebhook = "https://open.feishu.cn/open-apis/bot/v2/hook/de3f09c4-e7da-472d-b668-151ba44aa8ee"

var (
	// Per-minute token bucket. bucket = unix-seconds aligned to the minute
	// (ts - ts%60). When a new minute rolls in, sum resets to the incoming
	// request's tokens. Guarded by alarmMinuteMu.
	alarmMinuteBucket int64
	alarmMinuteSum    int64
	alarmMinuteMu     sync.Mutex

	// Dedupe map: kind ("one-req" / "per-minute") → next time the alarm of
	// that kind is allowed to fire. Guarded by alarmDedupeMu so the
	// check-and-set is race-free.
	alarmDedupeMap sync.Map
	alarmDedupeMu  sync.Mutex

	// alarmNowFunc is overridable in tests; production uses time.Now.
	alarmNowFunc = time.Now
)

// recordMinuteTokens accumulates tokens into the current-minute bucket and
// returns the running sum for that minute. A new minute boundary resets the
// sum.
func recordMinuteTokens(ts int64, tokens int64) int64 {
	bucket := ts - ts%60
	alarmMinuteMu.Lock()
	defer alarmMinuteMu.Unlock()
	if bucket != alarmMinuteBucket {
		alarmMinuteBucket = bucket
		alarmMinuteSum = 0
	}
	alarmMinuteSum += tokens
	return alarmMinuteSum
}

// shouldAlarm reports whether an alarm of the given kind may fire now, and if
// so records the next-allowed time (now+interval) so the same kind is
// suppressed for interval. Returns false (without updating) while suppressed.
func shouldAlarm(kind string, interval time.Duration) bool {
	now := alarmNowFunc()
	alarmDedupeMu.Lock()
	defer alarmDedupeMu.Unlock()
	if v, ok := alarmDedupeMap.Load(kind); ok {
		if next, ok := v.(time.Time); ok && now.Before(next) {
			return false
		}
	}
	alarmDedupeMap.Store(kind, now.Add(interval))
	return true
}

// checkTokenAlarm is the AfterRecordConsumeLogHook implementation. It runs on
// every recorded consume log (once per request — new-api now writes a single
// log per request regardless of retries, with retry detail in Content Log).
// Both checks are cheap; Feishu dispatch is async via gopool so the request
// path is never blocked.
func checkTokenAlarm(c *gin.Context, userId int, createdAt int64, params model.RecordConsumeLogParams) {
	cfg := gateway.GetConfig()
	if cfg == nil || cfg.Alarm == nil {
		return
	}
	alarm := cfg.Alarm
	interval := time.Duration(alarm.Interval) * time.Millisecond
	if interval <= 0 {
		interval = 10 * time.Minute
	}

	totalTokens := int64(params.PromptTokens) + int64(params.CompletionTokens) + int64(params.CacheTokens)

	// 1) single-request threshold
	if alarm.OneReqTokens > 0 && totalTokens >= alarm.OneReqTokens {
		if shouldAlarm(alarmKindOneReq, interval) {
			requestId := ""
			if c != nil {
				requestId = c.GetString(common.RequestIdKey)
			}
			detail := fmt.Sprintf(
				"类型: 单请求 token 超阈值\n阈值: %d tokens\n实际: %d tokens\n用户ID: %d\n模型: %s\n渠道ID: %d\nToken: %s\n请求ID: %s",
				alarm.OneReqTokens, totalTokens, userId, params.ModelName, params.ChannelId, params.TokenName, requestId,
			)
			tokenAlarmDispatch(alarm.FeishuWebhook, "Token 用量告警 - 单请求超阈值", detail, alarmEvent{
				Type:        "token_usage_one_request",
				Fingerprint: "new-api:token_usage_one_request:user" + strconv.Itoa(userId),
				Labels:      tokenAlarmLabels(userId, params),
				Details: map[string]any{
					"threshold_tokens": alarm.OneReqTokens,
					"actual_tokens":    totalTokens,
					"request_id":       requestId,
				},
			})
		}
	}

	// 2) per-minute rolling total threshold
	if alarm.TokensPerMinute > 0 {
		sum := recordMinuteTokens(createdAt, totalTokens)
		if sum >= alarm.TokensPerMinute {
			if shouldAlarm(alarmKindPerMinute, interval) {
				requestId := ""
				if c != nil {
					requestId = c.GetString(common.RequestIdKey)
				}
				detail := fmt.Sprintf(
					"类型: 分钟 token 总量超阈值\n阈值: %d tokens/分钟\n实际: %d tokens/分钟\n用户ID: %d\n模型: %s\n渠道ID: %d\nToken: %s\n请求ID: %s",
					alarm.TokensPerMinute, sum, userId, params.ModelName, params.ChannelId, params.TokenName, requestId,
				)
				tokenAlarmDispatch(alarm.FeishuWebhook, "Token 用量告警 - 分钟总量超阈值", detail, alarmEvent{
					Type:        "token_usage_per_minute",
					Fingerprint: "new-api:token_usage_per_minute:user" + strconv.Itoa(userId),
					Labels:      tokenAlarmLabels(userId, params),
					Details: map[string]any{
						"threshold_tokens": alarm.TokensPerMinute,
						"actual_tokens":    sum,
						"request_id":       requestId,
					},
				})
			}
		}
	}

	// 3) loop-call detection (learning + block/sleep). Shares this hook so no
	// second model→service hook is needed. The sleep in the block phase is
	// synchronous and will delay this request's response — that is the
	// intended penalty (see loop_detect.go).
	checkLoopCall(c, userId, createdAt, params)
}

const (
	alarmKindOneReq    = "one-req"
	alarmKindPerMinute = "per-minute"
)

// defaultAlarmCenterURL is the compiled-in address of the unified alarm center
// (spk-dashboard). The container runs on a bridge network, so the loopback
// address would be the container itself — the VM IP is required and has been
// verified reachable from inside the container.
const defaultAlarmCenterURL = "http://192.168.56.101:8090"

// alarmEvent is the structured payload carried by every alarm point when
// dispatching to the alarm center (and, on ingest failure, alongside the
// Feishu fallback text).
type alarmEvent struct {
	Type        string
	Fingerprint string
	Labels      map[string]string
	Details     map[string]any
}

// Overridable dispatch hooks — tests capture or replace these to observe the
// alarm payload without any network. Each alarm point gets its own variable
// so a test can override just one family.
var (
	tokenAlarmDispatch    = dispatchAlarm
	loopAlarmDispatch     = dispatchAlarm
	sendAlarmCenterFn     = sendAlarmCenterEvent
	sendFeishuAlarmFn     = sendFeishuAlarm
	alarmCenterHTTPClient = &http.Client{Timeout: 2 * time.Second}
)

// alarmCenterURL resolves the alarm-center ingest address. env
// ALARM_CENTER_URL unset → compiled-in default, enabled; explicitly empty →
// disabled (sendAlarmCenterEvent returns an error without any request so
// dispatch goes straight to the Feishu fallback).
func alarmCenterURL() (string, bool) {
	raw, ok := os.LookupEnv("ALARM_CENTER_URL")
	if !ok {
		return defaultAlarmCenterURL, true
	}
	if raw == "" {
		return "", false
	}
	return strings.TrimSuffix(raw, "/"), true
}

// sendAlarmCenterEvent POSTs one alarm event to the alarm center ingest
// endpoint and returns nil only on a 2xx response. It uses its own plain HTTP
// client (never the SSRF-protected helpers — the alarm center lives on the
// private network) and sends no Origin header so the machine call is accepted.
func sendAlarmCenterEvent(ev alarmEvent, title, detail string) error {
	baseURL, enabled := alarmCenterURL()
	if !enabled {
		return fmt.Errorf("alarm center disabled (ALARM_CENTER_URL empty)")
	}
	url := strings.TrimSuffix(baseURL, "/") + "/api/alarms/events"

	body := map[string]any{
		"source":           "new-api",
		"type":             ev.Type,
		"severity":         "warning",
		"status":           "firing",
		"title":            title,
		"message":          detail,
		"labels":           ev.Labels,
		"details":          ev.Details,
		"fingerprint":      ev.Fingerprint,
		"request_analysis": false,
	}
	payload, err := common.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal alarm center body: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create alarm center request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := alarmCenterHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("send alarm center request: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("alarm center status %d", resp.StatusCode)
	}
	return nil
}

// dispatchAlarm is the unified alarm entry: try the alarm center first; only
// on ingest failure fall back to the Feishu webhook. Async via gopool so the
// request path is never blocked.
func dispatchAlarm(webhookURL, title, detail string, ev alarmEvent) {
	if webhookURL == "" {
		webhookURL = DefaultFeishuAlarmWebhook
	}
	if ev.Labels == nil {
		ev.Labels = map[string]string{}
	}
	if ev.Details == nil {
		ev.Details = map[string]any{}
	}
	common.SysLog("alarm dispatched: " + title)
	// 快照 hook 到局部变量：goroutine 只捕获局部值，避免测试 Cleanup 写回
	// 包级 hook 时与协程读取构成数据竞争（DEF-R9）。生产环境这两个 hook
	// 从不被改写，行为不变。
	centerFn, feishuFn := sendAlarmCenterFn, sendFeishuAlarmFn
	gopool.Go(func() {
		if err := centerFn(ev, title, detail); err != nil {
			common.SysError(fmt.Sprintf("alarm center ingest failed, falling back to feishu: %v", err))
			if err := feishuFn(webhookURL, title, detail); err != nil {
				common.SysError(fmt.Sprintf("token alarm feishu send failed: %v", err))
			}
		}
	})
}

// tokenAlarmLabels builds the string label set shared by the token-usage and
// loop-detect alarm points. service_id is always present; other labels are
// omitted when their value is missing (zero / empty).
func tokenAlarmLabels(userId int, params model.RecordConsumeLogParams) map[string]string {
	labels := map[string]string{"service_id": "new-api", "user_id": strconv.Itoa(userId)}
	if params.ModelName != "" {
		labels["model"] = params.ModelName
	}
	if params.ChannelId != 0 {
		labels["channel_id"] = strconv.Itoa(params.ChannelId)
	}
	if params.TokenName != "" {
		labels["token_name"] = params.TokenName
	}
	return labels
}

// channelAlarmLabels builds the string label set for the credential-expiry
// alarm points (deveco / workbuddy), keyed by channel instead of user.
func channelAlarmLabels(channelId int, channelName string) map[string]string {
	labels := map[string]string{"service_id": "new-api"}
	if channelId != 0 {
		labels["channel_id"] = strconv.Itoa(channelId)
	}
	if channelName != "" {
		labels["channel_name"] = channelName
	}
	return labels
}

// dispatchFeishuAlarm sends the alarm async so it never blocks the request.
// Legacy Feishu-direct entry point — currently no callers; the live dispatch
// path is dispatchAlarm (alarm center first, Feishu only as fallback).
// Kept per the frozen contract; do not delete.
func dispatchFeishuAlarm(webhookURL, title, detail string) {
	if webhookURL == "" {
		webhookURL = DefaultFeishuAlarmWebhook
	}
	// Logged on the request goroutine (before async dispatch) so alarm events
	// are visible in container logs even when the Feishu POST itself succeeds
	// silently — operators can correlate "token alarm dispatched" with the
	// request that triggered it.
	common.SysLog("token alarm dispatched: " + title)
	gopool.Go(func() {
		if err := sendFeishuAlarm(webhookURL, title, detail); err != nil {
			common.SysError(fmt.Sprintf("token alarm feishu send failed: %v", err))
		}
	})
}

// sendFeishuAlarm posts a text message to a Feishu webhook. It reuses the
// SSRF-protected HTTP client and URL validation used by SendWebhookNotify.
// No HMAC signature — the spk-os-alarm webhook has no secret configured.
func sendFeishuAlarm(webhookURL, title, detail string) error {
	if err := ValidateSSRFProtectedFetchURL(webhookURL); err != nil {
		return fmt.Errorf("alarm webhook url rejected: %w", err)
	}

	body := map[string]interface{}{
		"msg_type": "text",
		"content": map[string]string{
			"text": title + "\n" + detail,
		},
	}
	payload, err := common.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal feishu body: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, webhookURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create feishu request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := GetSSRFProtectedHTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("send feishu request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("feishu webhook status %d", resp.StatusCode)
	}
	return nil
}

// init registers checkTokenAlarm as a post-consume-log hook. Defined in the
// model package as vars (model cannot import service without a cycle), set
// here where service→model is the natural direction.
func init() {
	model.RegisterAfterRecordConsumeLogHook(checkTokenAlarm)
}
