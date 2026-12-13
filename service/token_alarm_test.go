package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resetAlarmState clears the minute bucket and dedupe map so tests are
// independent of execution order.
func resetAlarmState() {
	alarmMinuteMu.Lock()
	alarmMinuteBucket = 0
	alarmMinuteSum = 0
	alarmMinuteMu.Unlock()
	alarmDedupeMap = sync.Map{} // zero-value sync.Map is valid
}

func TestRecordMinuteTokensAccumulatesWithinMinute(t *testing.T) {
	resetAlarmState()

	// ts=60 and ts=90 fall in the same minute bucket [60,120).
	assert.Equal(t, int64(100), recordMinuteTokens(60, 100))
	assert.Equal(t, int64(300), recordMinuteTokens(90, 200))
}

func TestRecordMinuteTokensResetsOnNewMinute(t *testing.T) {
	resetAlarmState()

	assert.Equal(t, int64(100), recordMinuteTokens(60, 100))
	// ts=120 starts a new minute bucket → sum resets, then adds the incoming tokens.
	assert.Equal(t, int64(50), recordMinuteTokens(120, 50))
}

func TestShouldAlarmDedupesWithinWindow(t *testing.T) {
	resetAlarmState()
	base := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	alarmNowFunc = func() time.Time { return base }
	defer func() { alarmNowFunc = time.Now }()

	// First fire of a kind is allowed and records the next-allowed time.
	assert.True(t, shouldAlarm("one-req", 10*time.Minute))
	// Same kind within the window is suppressed.
	assert.False(t, shouldAlarm("one-req", 10*time.Minute))

	// Different kind is independent of the first.
	assert.True(t, shouldAlarm("per-minute", 10*time.Minute))
	assert.False(t, shouldAlarm("per-minute", 10*time.Minute))
}

func TestShouldAlarmAllowsAfterWindowExpires(t *testing.T) {
	resetAlarmState()
	base := time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	now := base
	alarmNowFunc = func() time.Time { return now }
	defer func() { alarmNowFunc = time.Now }()

	assert.True(t, shouldAlarm("one-req", 10*time.Minute))
	assert.False(t, shouldAlarm("one-req", 10*time.Minute))

	// Advance past the dedupe window → allowed again.
	now = base.Add(11 * time.Minute)
	assert.True(t, shouldAlarm("one-req", 10*time.Minute))
}

// alarmCenterRequest captures what the alarm-center ingest endpoint received.
type alarmCenterRequest struct {
	path       string
	method     string
	contentTyp string
	origin     string
	body       []byte
}

func TestSendAlarmCenterEventSuccessPayload(t *testing.T) {
	var got alarmCenterRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path = r.URL.Path
		got.method = r.Method
		got.contentTyp = r.Header.Get("Content-Type")
		got.origin = r.Header.Get("Origin")
		got.body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	t.Setenv("ALARM_CENTER_URL", srv.URL)

	ev := alarmEvent{
		Type:        "token_usage_one_request",
		Fingerprint: "new-api:token_usage_one_request:user7",
		Labels:      map[string]string{"service_id": "new-api", "user_id": "7"},
		Details:     map[string]any{"threshold_tokens": 100},
	}
	require.NoError(t, sendAlarmCenterEvent(ev, "title-x", "detail-x"))

	assert.Equal(t, "/api/alarms/events", got.path)
	assert.Equal(t, http.MethodPost, got.method)
	assert.Equal(t, "application/json", got.contentTyp)
	assert.Empty(t, got.origin, "ingest 不得发送 Origin 头")

	var body map[string]any
	require.NoError(t, common.Unmarshal(got.body, &body))
	assert.Equal(t, "new-api", body["source"])
	assert.Equal(t, "token_usage_one_request", body["type"])
	assert.Equal(t, "warning", body["severity"])
	assert.Equal(t, "firing", body["status"])
	assert.Equal(t, "new-api:token_usage_one_request:user7", body["fingerprint"])
	assert.Equal(t, "title-x", body["title"])
	assert.Equal(t, "detail-x", body["message"])
	assert.Equal(t, false, body["request_analysis"])
	labels, ok := body["labels"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "new-api", labels["service_id"])
	assert.Equal(t, "7", labels["user_id"])
}

func TestSendAlarmCenterEventNon2xxFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	t.Setenv("ALARM_CENTER_URL", srv.URL)

	err := sendAlarmCenterEvent(alarmEvent{Type: "t"}, "title", "detail")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "500")
}

func TestSendAlarmCenterEventTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() {
		close(release)
		srv.Close()
	}()
	t.Setenv("ALARM_CENTER_URL", srv.URL)

	start := time.Now()
	err := sendAlarmCenterEvent(alarmEvent{Type: "t"}, "title", "detail")
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.Less(t, elapsed, 3*time.Second, "2s 客户端超时必须先于服务端 3s 挂起返回")
}

func TestSendAlarmCenterEventDisabledWhenEnvEmpty(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
	}))
	defer srv.Close()

	t.Setenv("ALARM_CENTER_URL", "")
	err := sendAlarmCenterEvent(alarmEvent{Type: "t"}, "title", "detail")
	require.Error(t, err)
	assert.Zero(t, requests, "ALARM_CENTER_URL 显式置空时不得发出任何请求")
}

func TestAlarmCenterURLDefaultsAndTrimming(t *testing.T) {
	t.Setenv("ALARM_CENTER_URL", "")
	url, enabled := alarmCenterURL()
	assert.False(t, enabled)
	assert.Empty(t, url)

	t.Setenv("ALARM_CENTER_URL", "http://192.168.56.101:8090/")
	url, enabled = alarmCenterURL()
	assert.True(t, enabled)
	assert.Equal(t, "http://192.168.56.101:8090", url)
}

// TestAlarmCenterURLDefaultsWhenEnvUnset covers the compiled-in default
// branch: with ALARM_CENTER_URL removed from the environment entirely, the
// ingest address must fall back to defaultAlarmCenterURL and stay enabled.
// t.Setenv cannot unset, so save/restore the original value manually.
func TestAlarmCenterURLDefaultsWhenEnvUnset(t *testing.T) {
	orig, wasSet := os.LookupEnv("ALARM_CENTER_URL")
	if wasSet {
		require.NoError(t, os.Unsetenv("ALARM_CENTER_URL"))
		t.Cleanup(func() {
			os.Setenv("ALARM_CENTER_URL", orig)
		})
	} else {
		require.NoError(t, os.Unsetenv("ALARM_CENTER_URL")) // no-op, keeps the branch symmetric
	}

	url, enabled := alarmCenterURL()
	assert.True(t, enabled, "env 未设置时必须用编译期默认地址且保持启用")
	assert.Equal(t, defaultAlarmCenterURL, url)
}

func TestDispatchAlarmFallsBackToFeishuOnIngestFailure(t *testing.T) {
	prevCenter, prevFeishu := sendAlarmCenterFn, sendFeishuAlarmFn
	t.Cleanup(func() {
		sendAlarmCenterFn, sendFeishuAlarmFn = prevCenter, prevFeishu
	})

	feishuCalled := make(chan string, 1)
	sendAlarmCenterFn = func(ev alarmEvent, title, detail string) error {
		return assert.AnError
	}
	sendFeishuAlarmFn = func(webhookURL, title, detail string) error {
		feishuCalled <- webhookURL + "|" + title
		return nil
	}

	dispatchAlarm("https://feishu.example/hook", "title-fb", "detail-fb", alarmEvent{Type: "t"})
	select {
	case got := <-feishuCalled:
		assert.Equal(t, "https://feishu.example/hook|title-fb", got)
	case <-time.After(5 * time.Second):
		t.Fatal("ingest 失败时必须调用飞书兜底")
	}
}

func TestDispatchAlarmSkipsFeishuWhenIngestSucceeds(t *testing.T) {
	prevCenter, prevFeishu := sendAlarmCenterFn, sendFeishuAlarmFn
	t.Cleanup(func() {
		sendAlarmCenterFn, sendFeishuAlarmFn = prevCenter, prevFeishu
	})

	feishuCalled := make(chan string, 1)
	ingestDone := make(chan struct{}, 1)
	sendAlarmCenterFn = func(ev alarmEvent, title, detail string) error {
		defer func() { ingestDone <- struct{}{} }()
		return nil
	}
	sendFeishuAlarmFn = func(webhookURL, title, detail string) error {
		feishuCalled <- title
		return nil
	}

	dispatchAlarm("https://feishu.example/hook", "title-ok", "detail-ok", alarmEvent{Type: "t"})
	// 先确定性地等 ingest stub 跑完，再进入负向观察窗口；超时仅作挂死保护。
	select {
	case <-ingestDone:
	case <-time.After(5 * time.Second):
		t.Fatal("告警中心 ingest stub 未在超时内执行，测试挂死")
	}
	select {
	case got := <-feishuCalled:
		t.Fatalf("ingest 成功时不得调用飞书兜底，实际收到: %s", got)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestDispatchAlarmEmptyWebhookFallsBackToDefaultFeishu proves the Feishu
// fallback itself cannot be silently lost: when the alarm point passes an
// empty webhook (the live yaml alarm.feishu-webhook is empty), dispatchAlarm
// must substitute DefaultFeishuAlarmWebhook before invoking the fallback.
func TestDispatchAlarmEmptyWebhookFallsBackToDefaultFeishu(t *testing.T) {
	prevCenter, prevFeishu := sendAlarmCenterFn, sendFeishuAlarmFn
	t.Cleanup(func() {
		sendAlarmCenterFn, sendFeishuAlarmFn = prevCenter, prevFeishu
	})

	feishuCalled := make(chan string, 1)
	sendAlarmCenterFn = func(ev alarmEvent, title, detail string) error {
		return assert.AnError
	}
	sendFeishuAlarmFn = func(webhookURL, title, detail string) error {
		feishuCalled <- webhookURL
		return nil
	}

	dispatchAlarm("", "title-empty", "detail-empty", alarmEvent{Type: "t"})
	select {
	case got := <-feishuCalled:
		assert.Equal(t, DefaultFeishuAlarmWebhook, got, "空 webhook 必须回落到编译期默认飞书地址")
	case <-time.After(5 * time.Second):
		t.Fatal("空 webhook 时飞书兜底仍必须被调用")
	}

	// Non-empty webhook must pass through unchanged.
	select {
	case got := <-feishuCalled:
		t.Fatalf("不应有第二次飞书调用: %s", got)
	case <-time.After(300 * time.Millisecond):
	}
	dispatchAlarm("https://feishu.example/hook", "title-pass", "detail-pass", alarmEvent{Type: "t"})
	select {
	case got := <-feishuCalled:
		assert.Equal(t, "https://feishu.example/hook", got, "非空 webhook 必须原样透传")
	case <-time.After(5 * time.Second):
		t.Fatal("ingest 失败时飞书兜底必须被调用")
	}
}

// TestDispatchAlarmNilMapsSerializeAsEmptyObjects guards the ingest body
// against pydantic rejecting null labels/details: dispatchAlarm must replace
// nil Labels/Details with empty maps so the request body carries {} not null.
func TestDispatchAlarmNilMapsSerializeAsEmptyObjects(t *testing.T) {
	var gotBody []byte
	requested := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		requested <- struct{}{}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	t.Setenv("ALARM_CENTER_URL", srv.URL)

	dispatchAlarm("https://feishu.example/hook", "title-nil", "detail-nil", alarmEvent{
		Type:        "t",
		Fingerprint: "fp",
		Labels:      nil,
		Details:     nil,
	})
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("告警中心 ingest 请求未被发出")
	}

	rawLabels := string(extractRawJSONField(t, gotBody, "labels"))
	assert.JSONEq(t, "{}", rawLabels, "nil Labels 归一化后请求体必须是 {} 而非 null（pydantic dict 会拒绝）")
	rawDetails := string(extractRawJSONField(t, gotBody, "details"))
	assert.JSONEq(t, "{}", rawDetails, "nil Details 归一化后请求体必须是 {} 而非 null（pydantic dict 会拒绝）")
}

// extractRawJSONField pulls the raw JSON value of a top-level field so tests
// can distinguish null from {}.
func extractRawJSONField(t *testing.T, data []byte, field string) []byte {
	t.Helper()
	var raw map[string]common.RawMessage
	require.NoError(t, common.Unmarshal(data, &raw))
	v, ok := raw[field]
	require.True(t, ok, "字段 %s 必须存在", field)
	return v
}
