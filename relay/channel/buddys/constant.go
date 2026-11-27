// Package buddys 对接 BuddyS 系列上游网关（Buddy Switch 本地网关，把
// WorkBuddy / Trae / Qoder 等桌面客户端会话转成 OpenAI 兼容接口）。
//
// 上游本身就是 OpenAI Chat Completions 兼容服务，差异点极少：
//   - 渠道 key 为上游下发的 sk-... 静态密钥，无需续期
//   - 模型花名册走标准 GET {base}/models，随账号可用范围变化，需定期/保存时同步
package buddys

const ChannelName = "BuddyS"
