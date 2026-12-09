package deveco

import "github.com/QuantumNous/new-api/relaykit/types"

// DevEco Code 渠道（华为 CodeGenie MaaS，deveco-code CLI 同源端点）常量。
//
// 请求形状依据 deveco-code CLI 源码（huawei-endpoints.json、auth-plugin.ts、
// transform.ts）与 2026-09-23 实测 curl 验证：
//   - 端点 https://cn.devecostudio.huawei.com/sse/codeGenie/maas/v2
//   - 流式 /chat/completions，非流式 /no-stream/chat/completions
//   - 鉴权 Bearer access token（约 30 分钟过期），长效凭证为 jwtToken，
//     经 GET <origin>/authrouter/auth/api/jwToken/check (refresh:true) 刷新
//   - 推理模型 body 须带 "thinking":{"type":"enabled"}，经渠道 param_override 注入

const ChannelName = "DevEco Code"

// devecoTokenCheckPath 为 access token 刷新端点路径（挂在渠道 base_url 同源下）。
const devecoTokenCheckPath = "/authrouter/auth/api/jwToken/check"

// 上游模型经云端 modelConfig 动态下发，此处为已实测可用的最小集，
// 渠道配置里可手动补充。
var ModelList = []string{
	"GLM-5.3",
}

// 请求体过大快速失败（2026-12-08，请求 202612081320343097970858268d9d6FYtyNLOs）：
// 60 万字节的请求打到 deveco 后，上游在 HTTP 200 流内回 "Built-in model service
// is currently overloaded"，网关按 502 重试 11 次跨 4 个渠道、耗时 723s 仍全败。
//
// 判据是"过载签名 + 请求体超限"两个条件同时成立，而不是单看体积：12-06~12-08
// 的 7361 条 deveco 记录里，含该签名的 55 条请求体全部 >53 万字节，而不含该签名
// 的记录中有 4385 条 >30 万字节且基本都成功——只按体积硬拦会误杀这批正常请求。
const (
	// devecoOverloadedSignature 上游"内置模型服务过载"的响应签名。
	devecoOverloadedSignature = "Built-in model service is currently overloaded"

	// devecoBodyTooLargeBytes 判定请求体过大的出站字节阈值（严格大于才算超限）。
	devecoBodyTooLargeBytes = 300_000

	// devecoRequestBodyBytesKey 在 gin context 里传递本次尝试的出站 body 字节数，
	// 供 DoResponse 阶段的流内窥视判定使用（DoRequest 与 DoResponse 之间无参数通道）。
	devecoRequestBodyBytesKey = "_deveco_request_body_bytes"
)

// ErrorCodeRequestBodyTooLarge 标记"deveco 请求体过大"这一终态拒绝。controller
// 据此跳过渠道失败记账与模型链 failover：请求本身的问题换渠道/换模型都无解。
const ErrorCodeRequestBodyTooLarge types.ErrorCode = "deveco_request_body_too_large"

// IsBodyTooLargeError 判定错误是否为 deveco 请求体过大的终态拒绝。
func IsBodyTooLargeError(err *types.NewAPIError) bool {
	return err != nil && err.GetErrorCode() == ErrorCodeRequestBodyTooLarge
}
