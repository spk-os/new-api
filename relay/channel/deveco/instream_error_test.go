package deveco

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

const devecoBusy403Stream = "id: 1\n" +
	"event: error\n" +
	"data: {\"error\":{\"message\":\"The server is busy. Please retry later or set up a custom model.\",\"type\":\"ModelServiceRateLimit\",\"code\":\"403\"}}\n" +
	"\n"

const devecoNormalStream = "data: {\"id\":\"chatcmpl-x\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"GLM-5.3\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hi\"},\"finish_reason\":null}]}\n" +
	"\n" +
	"data: {\"id\":\"chatcmpl-x\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"GLM-5.3\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"!\"},\"finish_reason\":\"stop\"}]}\n" +
	"\n" +
	"data: [DONE]\n" +
	"\n"

const devecoNonStreamNormal = "{\"id\":\"chatcmpl-y\",\"object\":\"chat.completion\",\"created\":1,\"model\":\"GLM_5_3\"," +
	"\"choices\":[{\"index\":0,\"message\":{\"role\":\"assistant\",\"content\":\"Hello\"},\"finish_reason\":\"stop\"}]," +
	"\"usage\":{\"completion_tokens\":3,\"prompt_tokens\":18,\"total_tokens\":21}}"

// devecoPeekTestResponse 构造 HTTP 200 响应（deveco 流内错误族的关键前提就是
// 状态码为 200），closer 计数用于断言错误路径确实关闭了 body。
func devecoPeekTestResponse(t *testing.T, body, contentType string) (*http.Response, *int) {
	t.Helper()
	closed := 0
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       &devecoCountingCloser{Reader: strings.NewReader(body), count: &closed},
	}
	return resp, &closed
}

type devecoCountingCloser struct {
	io.Reader
	count *int
}

func (c *devecoCountingCloser) Close() error {
	*c.count++
	return nil
}

func devecoPeekTestContext(t *testing.T) *gin.Context {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	return c
}

func TestPeekInStreamErrorBareJSON4016(t *testing.T) {
	// 真实形态：105 字节裸 JSON，无 data: 前缀（2026-10-29 ch23 故障原样回放）
	body := "{\"errorCode\":4016,\"errorMsg\":\"invalid accessToken.\",\"session\":{},\"id\":\"d4d0fde7927948468f230e9a178f8990\"}"
	resp, closed := devecoPeekTestResponse(t, body, "text/event-stream")

	apiErr := peekDevecoInStreamError(devecoPeekTestContext(t), resp)

	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
	assert.Contains(t, apiErr.Error(), "4016")
	assert.Contains(t, apiErr.Error(), "invalid accessToken")
	assert.Equal(t, 1, *closed, "error path must close the upstream body")
}

func TestPeekInStreamErrorSSEErrorEvent403(t *testing.T) {
	// 真实形态：busy-403 包在 event: error + data: {error json} 里（ch24 token 完好时也被误计费过）
	resp, closed := devecoPeekTestResponse(t, devecoBusy403Stream, "text/event-stream")

	apiErr := peekDevecoInStreamError(devecoPeekTestContext(t), resp)

	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
	assert.Contains(t, apiErr.Error(), "403")
	assert.Contains(t, apiErr.Error(), "busy")
	assert.Equal(t, 1, *closed)
}

func TestPeekInStreamErrorEventErrorWithoutNormalChunk(t *testing.T) {
	// event: error 但 data 非 JSON：事件本身即异常信号
	body := "event: error\ndata: internal failure\n\n"
	resp, _ := devecoPeekTestResponse(t, body, "text/event-stream")

	apiErr := peekDevecoInStreamError(devecoPeekTestContext(t), resp)

	require.NotNil(t, apiErr)
	assert.Contains(t, apiErr.Error(), "event: error")
}

func TestPeekNormalStreamRefeedsOriginalBytes(t *testing.T) {
	resp, closed := devecoPeekTestResponse(t, devecoNormalStream, "text/event-stream")

	apiErr := peekDevecoInStreamError(devecoPeekTestContext(t), resp)

	require.Nil(t, apiErr)
	assert.Equal(t, 0, *closed, "normal path must not close the body")
	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, devecoNormalStream, string(rest), "peeked bytes must be re-fed verbatim")
}

func TestPeekOversizedStreamRefeedsBeyond64KBWindow(t *testing.T) {
	// 回归：v2.28.2 曾漏拼原始 body——br 在 64KB 窥视上限返回 EOF 后，
	// 超长流的剩余部分被静默截断（生产上 ~65KB 的 hw_glm-5.3 流在末 chunk
	// 中间断掉，stream_status=error/eof）。body 必须严格超过窥视窗口。
	var b strings.Builder
	b.WriteString("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"start\"}}]}\n\n")
	padding := strings.Repeat("x", 4096)
	for i := 0; i < 18; i++ { // 18 * 4096 ≈ 73KB > 64KB
		b.WriteString("data: {\"id\":\"c")
		b.WriteString(strconv.Itoa(i))
		b.WriteString("\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"")
		b.WriteString(padding)
		b.WriteString("\"}}]}\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	body := b.String()
	require.Greater(t, len(body), devecoPeekMaxBytes, "test body must exceed the peek window")

	resp, _ := devecoPeekTestResponse(t, body, "text/event-stream")
	apiErr := peekDevecoInStreamError(devecoPeekTestContext(t), resp)

	require.Nil(t, apiErr)
	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, len(body), len(rest), "stream beyond the peek window must not be truncated")
	assert.Equal(t, body, string(rest))
}

func TestPeekNonStreamNormalBody(t *testing.T) {
	resp, _ := devecoPeekTestResponse(t, devecoNonStreamNormal, "application/json")

	apiErr := peekDevecoInStreamError(devecoPeekTestContext(t), resp)

	require.Nil(t, apiErr)
	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, devecoNonStreamNormal, string(rest))
}

func TestPeekNonStreamErrorBody4016(t *testing.T) {
	// 非流式端点同样可能返回 200 + 错误体
	body := "{\"errorCode\":4016,\"errorMsg\":\"invalid accessToken.\",\"session\":{}}"
	resp, _ := devecoPeekTestResponse(t, body, "application/json")

	apiErr := peekDevecoInStreamError(devecoPeekTestContext(t), resp)

	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
	assert.Contains(t, apiErr.Error(), "invalid accessToken")
}

func TestPeekGarbageAndEmptyBodyPassThrough(t *testing.T) {
	for _, body := range []string{"", "not-json at all\nanother line\n", ": ping\n\n"} {
		resp, _ := devecoPeekTestResponse(t, body, "text/event-stream")
		apiErr := peekDevecoInStreamError(devecoPeekTestContext(t), resp)
		require.Nil(t, apiErr, "body %q must not be classified as error", body)
		rest, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, body, string(rest))
	}
}

func TestDoResponseOverrideReturnsInStreamError(t *testing.T) {
	// 验证 DoResponse 覆盖真实接线（内嵌 openai.Adaptor 不会绕过窥视）
	body := "{\"errorCode\":4016,\"errorMsg\":\"invalid accessToken.\",\"session\":{}}"
	resp, _ := devecoPeekTestResponse(t, body, "text/event-stream")
	adaptor := &Adaptor{}

	usage, apiErr := adaptor.DoResponse(devecoPeekTestContext(t), resp, nil)

	require.NotNil(t, apiErr)
	assert.Nil(t, usage)
	assert.Contains(t, apiErr.Error(), "invalid accessToken")
}

// devecoOverloaded403Stream 真实形态（2026-12-08 内容日志原样回放）：
// id: 0 / 空 data: 行 / event: error / data: {"error":{...,"code":"403"}}。
const devecoOverloaded403Stream = "id: 0\n" +
	"data: \n" +
	"event: error\n" +
	"data: {\"error\":{\"message\":\"Built-in model service is currently overloaded. Please retry later or set up a custom model.\",\"type\":\"ModelServiceRateLimit\",\"code\":\"403\"}}\n" +
	"\n"

// devecoRateLimitStreams 两个限流签名的真实流体与生产实测出站字节数：
// overloaded 取 2026-12-08 那笔 609582，busy 取 2026-12-14 请求
// 202612140244316020047168268d9d6z7Oujid0 的 758104（11 次重试跨 4 渠道全败）。
var devecoRateLimitStreams = []struct {
	name      string
	stream    string
	signature string
	bodyBytes int64
}{
	{"overloaded", devecoOverloaded403Stream, devecoOverloadedSignature, 609582},
	{"busy", devecoBusy403Stream, devecoBusySignature, 758104},
}

// TestPeekRateLimitSignatureWithOversizedBodyFailsFast 锁定合取判据的正例：限流
// 签名 + 出站请求体 >30 万字节 → 413 终态拒绝、不重试，日志短语为 Request body is too largger。
func TestPeekRateLimitSignatureWithOversizedBodyFailsFast(t *testing.T) {
	for _, tc := range devecoRateLimitStreams {
		t.Run(tc.name, func(t *testing.T) {
			resp, closed := devecoPeekTestResponse(t, tc.stream, "text/event-stream")
			c := devecoPeekTestContext(t)
			c.Set(devecoRequestBodyBytesKey, tc.bodyBytes)

			apiErr := peekDevecoInStreamError(c, resp)

			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusRequestEntityTooLarge, apiErr.StatusCode)
			assert.Equal(t, ErrorCodeRequestBodyTooLarge, apiErr.GetErrorCode())
			assert.True(t, types.IsSkipRetryError(apiErr), "请求体过大必须不重试")
			assert.True(t, IsBodyTooLargeError(apiErr))
			assert.Contains(t, apiErr.Error(), "Request body is too largger")
			assert.Contains(t, apiErr.Error(), strconv.FormatInt(tc.bodyBytes, 10))
			assert.Contains(t, apiErr.Error(), tc.signature)
			// 落库的 content 取自脱敏后的消息，短语与字节数都不能被脱敏吃掉
			assert.Contains(t, apiErr.MaskSensitiveErrorWithStatusCode(), "Request body is too largger")
			assert.Equal(t, 1, *closed, "error path must close the upstream body")
		})
	}
}

// TestPeekRateLimitBodySizeBoundary 阈值严格大于：等于 30 万不算超限（两个签名同阈值）。
func TestPeekRateLimitBodySizeBoundary(t *testing.T) {
	for _, stream := range devecoRateLimitStreams {
		for _, tc := range []struct {
			size         int64
			wantFastFail bool
		}{
			{devecoBodyTooLargeBytes - 1, false},
			{devecoBodyTooLargeBytes, false},
			{devecoBodyTooLargeBytes + 1, true},
		} {
			t.Run(stream.name+"/"+strconv.FormatInt(tc.size, 10), func(t *testing.T) {
				resp, _ := devecoPeekTestResponse(t, stream.stream, "text/event-stream")
				c := devecoPeekTestContext(t)
				c.Set(devecoRequestBodyBytesKey, tc.size)

				apiErr := peekDevecoInStreamError(c, resp)

				require.NotNil(t, apiErr)
				assert.Equal(t, tc.wantFastFail, IsBodyTooLargeError(apiErr))
				assert.Equal(t, tc.wantFastFail, types.IsSkipRetryError(apiErr))
				if tc.wantFastFail {
					assert.Equal(t, http.StatusRequestEntityTooLarge, apiErr.StatusCode)
				} else {
					assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
				}
			})
		}
	}
}

// TestPeekRateLimitWithUnknownBodySizeStaysRetryable 取不到出站尺寸时退回原有
// 502 可重试路径，不单凭限流签名就终态拒绝。
func TestPeekRateLimitWithUnknownBodySizeStaysRetryable(t *testing.T) {
	for _, tc := range devecoRateLimitStreams {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := devecoPeekTestResponse(t, tc.stream, "text/event-stream")

			apiErr := peekDevecoInStreamError(devecoPeekTestContext(t), resp)

			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
			assert.False(t, types.IsSkipRetryError(apiErr))
			assert.False(t, IsBodyTooLargeError(apiErr))
		})
	}
}

// TestPeekOtherInStreamErrorsUnaffectedByOversizedBody 4016 与非 JSON 的 event: error
// 即使请求体超限也保持原有 502 可重试语义——它们不是请求体大小的问题。
func TestPeekOtherInStreamErrorsUnaffectedByOversizedBody(t *testing.T) {
	for _, body := range []string{
		"{\"errorCode\":4016,\"errorMsg\":\"invalid accessToken.\",\"session\":{}}",
		"event: error\ndata: internal failure\n\n",
	} {
		resp, _ := devecoPeekTestResponse(t, body, "text/event-stream")
		c := devecoPeekTestContext(t)
		c.Set(devecoRequestBodyBytesKey, int64(758104))

		apiErr := peekDevecoInStreamError(c, resp)

		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
		assert.False(t, types.IsSkipRetryError(apiErr))
		assert.False(t, IsBodyTooLargeError(apiErr))
	}
}

// TestDoRequestRecordsOutboundBodyBytes 锁定尺寸接线：DoRequest 把出站 body 的
// 字节数写进 context，DoResponse 阶段才判得到；取不到尺寸时写 0 而非留残值。
func TestDoRequestRecordsOutboundBodyBytes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(devecoNonStreamNormal))
	}))
	t.Cleanup(server.Close)
	service.InitHttpClient()
	gin.SetMode(gin.TestMode)

	payload := `{"model":"GLM-5.3","messages":[{"role":"user","content":"hi"}],"stream":false}`
	// 非 JWT 形态的 key 直接透传，测试无需打刷新端点
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: server.URL, ApiKey: "deveco-static-access-test"},
		RelayMode:   relayconstant.RelayModeChatCompletions,
	}
	adaptor := &Adaptor{}

	body, closer, err := relaycommon.NewOutboundJSONBody([]byte(payload))
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })

	c := devecoPeekTestContext(t)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	resp, err := adaptor.DoRequest(c, info, body)
	require.NoError(t, err)
	httpResp, ok := resp.(*http.Response)
	require.True(t, ok)
	t.Cleanup(func() { _ = httpResp.Body.Close() })
	assert.Equal(t, int64(len(payload)), c.GetInt64(devecoRequestBodyBytesKey))

	// 非 ReplayableBody（尺寸未知）必须落 0，不能沿用上一次尝试的字节数
	plain := devecoPeekTestContext(t)
	plain.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	plain.Set(devecoRequestBodyBytesKey, int64(609582))
	resp2, err := adaptor.DoRequest(plain, info, strings.NewReader(payload))
	require.NoError(t, err)
	httpResp2, ok := resp2.(*http.Response)
	require.True(t, ok)
	t.Cleanup(func() { _ = httpResp2.Body.Close() })
	assert.Equal(t, int64(0), plain.GetInt64(devecoRequestBodyBytesKey))
}
