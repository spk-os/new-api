package buddys

import (
	"io"
	"strings"

	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"

	"github.com/gin-gonic/gin"
)

// Adaptor 面向 BuddyS 上游（OpenAI 兼容），请求头与 body 均无特殊约束，
// 路径与鉴权复用 openai.Adaptor 的行为。
type Adaptor struct {
	openai.Adaptor
}

// DoRequest 必须覆盖：继承自 openai.Adaptor 的版本会把内层 openai 实例传给
// DoApiRequest，绕过本包的 GetRequestURL 覆写。
func (a *Adaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, requestBody io.Reader) (any, error) {
	return channel.DoApiRequest(a, c, info, requestBody)
}

// GetRequestURL 兼容 base_url 自带版本段（http://host:port/v1）的填法：这类
// base_url 通常按 /v1/models 的地址填写，直接拼接会得到 /v1/v1/chat/completions。
// 仅在请求路径以该版本段开头时才把它从 base_url 中剥掉，其余前缀保持原样。
func (a *Adaptor) GetRequestURL(info *relaycommon.RelayInfo) (string, error) {
	if stripped, ok := strings.CutSuffix(strings.TrimSuffix(info.ChannelBaseUrl, "/"), "/v1"); ok {
		path := "/" + strings.TrimPrefix(info.RequestURLPath, "/")
		if strings.HasPrefix(path, "/v1/") {
			clone := *info
			channelMeta := *info.ChannelMeta
			channelMeta.ChannelBaseUrl = stripped
			clone.ChannelMeta = &channelMeta
			return a.Adaptor.GetRequestURL(&clone)
		}
	}
	return a.Adaptor.GetRequestURL(info)
}
