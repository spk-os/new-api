package deveco

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

// deveco 上游把部分错误包在 HTTP 200 响应体内返回，而不是用错误状态码：
//   - accessToken 过期 → 流体为裸 JSON {"errorCode":4016,"errorMsg":"invalid accessToken.",...}
//     （无 data: 前缀，StreamScannerHandler 只转发 data: 行，会被静默丢弃）
//   - ModelServiceRateLimit busy → 流体为 event: error + data: {error json}
//
// 两者若照常透传：网关视为流式成功——GIN 200、prompt 照计费、completion=0，
// 且 relayHandler 返回 nil 导致重试/渠道切换/provider 熔断/告警全链路失效
// （troubleshoot 问题 26，2026-10-29 四笔误计费 ¥321 才暴露）。
//
// 窥视窗口上限：正常首 chunk（role delta）在最前几行即命中，64 行/64KB 只
// 是防超大/畸形响应的兜底；超限未判定则按正常流交还，与不窥视行为一致。
const (
	devecoPeekMaxLines = 64
	devecoPeekMaxBytes = 64 << 10
)

type devecoPeekVerdict int

const (
	devecoPeekKeepReading devecoPeekVerdict = iota
	devecoPeekNormal
	devecoPeekError
)

// peekDevecoInStreamError 窥视 resp.Body 首部判定是否为"HTTP 200 流内错误"。
// 命中时关闭 body 并返回 502 NewAPIError（502 在默认重试状态码范围内，且
// 渠道自动禁用全局关闭，映射为 502 不会误 ban 渠道）；此时尚未向客户端写
// 任何字节，重试安全。例外：过载签名 + 出站请求体 >30 万字节返回 413 +
// skipRetry 终态拒绝（见 constant.go 判据依据）。未命中时窥视过的字节经
// MultiReader 原样交还，后续处理读到的流与原始字节完全一致。
func peekDevecoInStreamError(c *gin.Context, resp *http.Response) *types.NewAPIError {
	if resp == nil || resp.Body == nil {
		return nil
	}
	// LimitReader 限定窥视窗口，单行 ReadString 不会读穿超大响应
	br := bufio.NewReader(io.LimitReader(resp.Body, devecoPeekMaxBytes))
	var peeked bytes.Buffer
	sawErrorEvent := false
	sawNormalChunk := false
	var errDetail string
loop:
	for line := 0; line < devecoPeekMaxLines; line++ {
		raw, readErr := br.ReadString('\n')
		peeked.WriteString(raw)
		trimmed := strings.TrimSpace(raw)
		switch {
		case trimmed == "" || strings.HasPrefix(trimmed, ":") || strings.HasPrefix(trimmed, "id:"):
			// SSE 事件分隔 / 注释 / 事件 id：无判定价值，继续读
		case strings.HasPrefix(trimmed, "event:"):
			if strings.TrimSpace(strings.TrimPrefix(trimmed, "event:")) == "error" {
				sawErrorEvent = true
			}
		case strings.HasPrefix(trimmed, "data:"):
			payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			if payload == "[DONE]" {
				break loop
			}
			if payload == "" {
				break
			}
			verdict, detail := devecoClassifyPayload(payload)
			if verdict == devecoPeekError {
				errDetail = detail
				break loop
			}
			if verdict == devecoPeekNormal {
				sawNormalChunk = true
			}
		default:
			// 非 SSE 帧：4016 族错误体是无前缀裸 JSON 行
			verdict, detail := devecoClassifyPayload(trimmed)
			if verdict == devecoPeekError {
				errDetail = detail
				break loop
			}
			if verdict == devecoPeekNormal {
				sawNormalChunk = true
			}
		}
		if readErr != nil {
			break loop
		}
	}
	if errDetail == "" && sawErrorEvent && !sawNormalChunk {
		errDetail = "event: error in HTTP 200 stream (no normal chunk followed)"
	}
	if errDetail != "" {
		_ = resp.Body.Close()
		if strings.Contains(errDetail, "invalid accessToken") {
			// accessToken 过期是 cron（deveco-refresh-*.sh，每 12h）应自动
			// 换新的运维态；飞书告警 1h 去重，人工据此确认 cron 是否失效
			service.AlarmDevEcoTokenExpiry(c, "流内 4016 invalid accessToken（HTTP 200 流内错误，accessToken 过期；确认 deveco-refresh cron 是否正常）")
		}
		// 「过载签名 + 请求体超限」两个条件同时成立才终态拒绝：只按体积硬拦会
		// 误杀 4385 条 >30 万字节但成功的正常请求（判据依据见 constant.go）。
		// 413 + skipRetry 让重试决策直接 stop，且 perf_metrics 把 413 归为
		// Ignored，不把客户端自身的问题算成渠道健康度样本。
		bodyBytes := c.GetInt64(devecoRequestBodyBytesKey)
		if strings.Contains(errDetail, devecoOverloadedSignature) && bodyBytes > devecoBodyTooLargeBytes {
			return types.NewOpenAIError(
				fmt.Errorf("Request body is too largger: %s (request body %d bytes > %d bytes limit)",
					errDetail, bodyBytes, devecoBodyTooLargeBytes),
				ErrorCodeRequestBodyTooLarge,
				http.StatusRequestEntityTooLarge,
				types.ErrOptionWithSkipRetry(),
			)
		}
		return types.NewOpenAIError(
			fmt.Errorf("deveco upstream in-stream error (HTTP 200): %s", errDetail),
			types.ErrorCodeBadResponse,
			http.StatusBadGateway,
		)
	}
	// 未命中错误：窥视字节原样交还。MultiReader 必须三段拼接——peeked（已
	// 消费字节）+ br（bufio 缓冲余量，至多到 64KB 窥视上限）+ 原始 body（
	// LimitReader 在 64KB 处返回 EOF，缺这一段会静默截断超长流的剩余部分，
	// 2026-10-29 v2.28.2 上线当天 hw_glm-5.3 ~65KB 流在末 chunk 中间被截断）。
	resp.Body = &devecoPeekedBody{Reader: io.MultiReader(&peeked, br, resp.Body), Closer: resp.Body}
	return nil
}

// devecoClassifyPayload 判定单个 JSON payload 是错误体、正常 chunk 还是无法
// 判定（继续窥视）。非 JSON 返回无法判定——正常流 data: 行均为合法 JSON，
// 4016 族错误体与 OpenAI chunk 都能被解析出判别字段。
func devecoClassifyPayload(payload string) (devecoPeekVerdict, string) {
	var probe struct {
		ErrorCode any    `json:"errorCode"`
		ErrorMsg  string `json:"errorMsg"`
		Error     *struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
		} `json:"error"`
		Choices []any  `json:"choices"`
		Object  string `json:"object"`
	}
	if err := common.Unmarshal([]byte(payload), &probe); err != nil {
		return devecoPeekKeepReading, ""
	}
	switch {
	case probe.ErrorCode != nil:
		return devecoPeekError, fmt.Sprintf("errorCode=%v, errorMsg=%s", probe.ErrorCode, probe.ErrorMsg)
	case probe.Error != nil:
		if probe.Error.Code != nil {
			return devecoPeekError, fmt.Sprintf("code=%v, message=%s", probe.Error.Code, probe.Error.Message)
		}
		return devecoPeekError, "message=" + probe.Error.Message
	case len(probe.Choices) > 0 || probe.Object != "":
		return devecoPeekNormal, ""
	default:
		return devecoPeekKeepReading, ""
	}
}

// devecoPeekedBody 包装窥视后的 body：Close 透传原始 body（正常路径
// stream_scanner 读尽后会调用 Close，连接复用依赖它被关闭）。
type devecoPeekedBody struct {
	io.Reader
	io.Closer
}
