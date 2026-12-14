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
// 判据是"限流签名 + 请求体超限"两个条件同时成立，而不是单看体积：12-06~12-08
// 的 7361 条 deveco 记录里，含过载签名的 55 条请求体全部 >53 万字节，而不含该签名
// 的记录中有 4385 条 >30 万字节且基本都成功——只按体积硬拦会误杀这批正常请求。
//
// 2026-12-14 追加 busy 签名（请求 202612140244316020047168268d9d6z7Oujid0：出站
// 758104 字节，上游回 "The server is busy."，11 次重试跨 4 个渠道全败）。两个签名
// 都是 ModelServiceRateLimit，区别只在上游文案，故共用同一阈值与终态错误码。
//
// 已知代价（用户 2026-12-14 明确裁定按 30 万阈值接受）：busy 是按账号的瞬时限流，
// 换账号常能救活大请求。近 7 天含 busy 签名的 279 条最终成功记录里有 8 条出站
// >30 万字节（329586~781187，分别在第 2~9 次尝试才成功），本判据会把这批请求
// 直接拒掉；同期 37 条终态失败里 24 条 >30 万字节可被快速拒绝。没有更早的判别点
// ——失败那批也是跑满 11 次才确定无解，调高阈值只能改变比例不能消除误杀。
const (
	// devecoOverloadedSignature 上游"内置模型服务过载"的响应签名。
	devecoOverloadedSignature = "Built-in model service is currently overloaded"

	// devecoBusySignature 上游"服务繁忙"的响应签名（同为 ModelServiceRateLimit）。
	devecoBusySignature = "The server is busy."

	// devecoBodyTooLargeBytes 判定请求体过大的出站字节阈值（严格大于才算超限）。
	devecoBodyTooLargeBytes = 300_000

	// devecoRequestBodyBytesKey 在 gin context 里传递本次尝试的出站 body 字节数，
	// 供 DoResponse 阶段的流内窥视判定使用（DoRequest 与 DoResponse 之间无参数通道）。
	devecoRequestBodyBytesKey = "_deveco_request_body_bytes"
)

// devecoSessionIDMaxBytes 出站 Session-Id 的长度上限，取 deveco-code CLI 自己
// 生成的会话号长度：packages/opencode/src/id/id.ts 里 LENGTH = 26，create()
// 返回 prefix + "_" + 12 位 hex 时间 + randomBase62(LENGTH-12)，即
// "ses_"(4) + 12 + 14 = 30 字符（实测客户端 id ses_d8c5121feffeTzmiVuveU7w6So）。
// CLI 会话号全是 ASCII，字符数与字节数相同，故按字节截断即可同时满足
// 「与 CLI 同长」和「不超上游字节限制」，并回退到 rune 边界避免切断多字节字符。
//
// 上游对超长值直接 400 BadRequest，param.originalMessage 为
// "SSE request header Session-Id is too long"（判例请求
// 202612141147417657923338268d9d6Zf9fFEeq：客户端会话号是 36 字符 UUID
// 60790676-6392-4666-bbba-fef093b3e43a，被原样透传）。网关侧
// model.SessionIdFromGin 只截到 64 字节（对齐 logs.session_id varchar(64)），
// 比上游允许的宽度大，故必须在 adaptor 里再截一次。
const devecoSessionIDMaxBytes = 30

// ErrorCodeRequestBodyTooLarge 标记"deveco 请求体过大"这一终态拒绝。controller
// 据此跳过渠道失败记账与模型链 failover：请求本身的问题换渠道/换模型都无解。
const ErrorCodeRequestBodyTooLarge types.ErrorCode = "deveco_request_body_too_large"

// IsBodyTooLargeError 判定错误是否为 deveco 请求体过大的终态拒绝。
func IsBodyTooLargeError(err *types.NewAPIError) bool {
	return err != nil && err.GetErrorCode() == ErrorCodeRequestBodyTooLarge
}
