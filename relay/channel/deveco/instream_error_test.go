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
