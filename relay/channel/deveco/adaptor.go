package deveco

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
)

// Adaptor 面向 DevEco Code（deveco-code CLI 同源的华为 CodeGenie MaaS）。
//
// 上游 OpenAI Chat Completions 兼容（vLLM 后端），差异点：
//   - 非流式请求 URL 为 /no-stream/chat/completions
//   - 须注入 lang / Chat-Id / Session-Id / X-DevEco-Improvement-Enabled 头
//   - Authorization 用华为账号 OAuth access token（约 30 分钟过期），渠道
//     key 存长效 jwtToken，token.go 负责换取与缓存
//   - 推理模型 body 须带 "thinking":{"type":"enabled"}，经渠道
//     param_override 配置注入（compatible_handler 通用合并，对 Claude
//     格式客户端同样生效）
type Adaptor struct {
	openai.Adaptor
}

// DoRequest 必须覆盖：继承自 openai.Adaptor 的版本会把内层 openai 实例传给
// DoApiRequest，导致本类型的 GetRequestURL / SetupRequestHeader 覆盖被
// 绕过（deveco 的 URL 改写与头注入全部失效）。传 a 自身以恢复动态派发。
func (a *Adaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, requestBody io.Reader) (any, error) {
	// 记录本次尝试的出站 body 字节数，供 DoResponse 阶段的"过载 + 请求体过大"
	// 判定使用（DoRequest 与 DoResponse 之间无参数通道，只能经 context 传递）。
	// 所有 handler 的出站 body 都是 common.ReplayableBody（NewOutboundJSONBody /
	// NewReplayableBodyReader），Size() 零拷贝可得；取不到尺寸时写 0，避免上一
	// 次尝试的残值让本次误判超限。
	if sized, ok := requestBody.(common.ReplayableBody); ok {
		c.Set(devecoRequestBodyBytesKey, sized.Size())
	} else {
		c.Set(devecoRequestBodyBytesKey, int64(0))
	}
	return channel.DoApiRequest(a, c, info, requestBody)
}

func (a *Adaptor) GetRequestURL(info *relaycommon.RelayInfo) (string, error) {
	// Claude 格式（/v1/messages）的 RelayMode 不是 ChatCompletions（为
	// Unknown），body 已由通用转换机制变为 OpenAI chat completions，同样
	// 打到本上游，故按 RelayFormat 一并映射，否则落入内嵌 openai 分支
	// 拼出 {base}/v1/chat/completions 导致上游 404。
	if info.RelayMode == relayconstant.RelayModeChatCompletions ||
		info.RelayFormat == types.RelayFormatClaude {
		// 此处 info.IsStream 仍是客户端意图：上游 Content-Type 覆写发生在
		// DoResponse 之前、本方法之后（compatible_handler.go）。
		if info.IsStream {
			return fmt.Sprintf("%s/chat/completions", info.ChannelBaseUrl), nil
		}
		return fmt.Sprintf("%s/no-stream/chat/completions", info.ChannelBaseUrl), nil
	}
	return a.Adaptor.GetRequestURL(info)
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, header *http.Header, info *relaycommon.RelayInfo) error {
	if err := a.Adaptor.SetupRequestHeader(c, header, info); err != nil {
		return err
	}
	access, err := getAccessToken(c.Request.Context(), info.ApiKey, info.ChannelBaseUrl)
	if err != nil {
		return fmt.Errorf("deveco auth: %w", err)
	}
	header.Set("Authorization", "Bearer "+access)
	header.Set("lang", "en")
	chatID := newChatID()
	header.Set("Chat-Id", chatID)
	// Session-Id 是上游 2026-12-14 启用的准入头：缺它一律 0.2s 内返回 403
	// ModelServiceRateLimit「The server is busy. Please retry later or set up
	// a custom model.」，与账号配额无关（queryUsageQuota 实测剩余 4.8 亿）。
	// 同机同账号同模型逐头对照：只补 Session-Id 即 200，补 User-Agent /
	// x-deveco-client / x-deveco-session / x-deveco-project 均仍 403。
	// 取值优先用客户端自己的会话号（与 CLI 语义一致，同一会话在上游保持
	// 稳定），客户端没带才退化为本次请求的随机 id——绝不能留空。
	sessionID := model.SessionIdFromGin(c)
	if sessionID == "" {
		sessionID = chatID
	}
	// 上游还会拒超长值：400 BadRequest「SSE request header Session-Id is too
	// long」。SessionIdFromGin 只按 logs 列宽截到 64 字节，护不住上游，故按
	// CLI 会话号长度再截一次；回落的 32 位 hex chatID 也比 CLI 会话号长，走同一
	// 条截断。截断点回退到 rune 边界，避免把多字节字符切成半个（入参已是合法
	// UTF-8）。
	if len(sessionID) > devecoSessionIDMaxBytes {
		cut := devecoSessionIDMaxBytes
		for cut > 0 && !utf8.RuneStart(sessionID[cut]) {
			cut--
		}
		sessionID = sessionID[:cut]
	}
	header.Set("Session-Id", sessionID)
	header.Set("X-DevEco-Improvement-Enabled", "false")
	// 上游流式端点拒绝 Accept: application/json（406 Not Acceptable），而
	// SetupApiRequestHeader 会原样透传客户端 Accept（api_request.go），故按
	// 客户端流式意图覆写——此处仍在上游响应之前，info.IsStream 即客户端意图。
	if info.IsStream {
		header.Set("Accept", "text/event-stream")
	} else {
		header.Set("Accept", "application/json")
	}
	return nil
}

// DoResponse 必须覆盖：deveco 上游把部分错误（accessToken 过期 4016、
// ModelServiceRateLimit busy 403）包在 HTTP 200 响应体内返回而非用错误状态
// 码。若照常透传，网关视为流式成功——重试/切换/熔断/告警全链路失效。先
// 窥视首部，命中错误签名即转成 502 NewAPIError，否则原样交还（详见
// instream_error.go 头注释）。
func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (any, *types.NewAPIError) {
	if apiErr := peekDevecoInStreamError(c, resp); apiErr != nil {
		return nil, apiErr
	}
	return a.Adaptor.DoResponse(c, resp, info)
}

func (a *Adaptor) GetModelList() []string {
	return ModelList
}

func (a *Adaptor) GetChannelName() string {
	return ChannelName
}

// newChatID 生成 32 位 hex Chat-Id。CLI 按 session 维持映射，实测任意 hex 可用。
func newChatID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		// crypto 失败时退化为时间戳填充，保证 Chat-Id 永不缺失
		return fmt.Sprintf("%032x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
