package relay

import (
	"testing"

	taskagnes "github.com/QuantumNous/new-api/relay/channel/task/agnes"
	jspluginadaptor "github.com/QuantumNous/new-api/relay/channel/task/jsplugin"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetTaskPlatformPriority(t *testing.T) {
	c, _ := gin.CreateTestContext(nil)
	c.Set("platform", "fallback")
	assert.Equal(t, "fallback", string(GetTaskPlatform(c)))
	c.Set("channel_type", 59)
	assert.Equal(t, "59", string(GetTaskPlatform(c)))
	c.Set("task_plugin_key", "document-parser")
	assert.Equal(t, "document-parser", string(GetTaskPlatform(c)))
}

// Agnes 视频走 type=1 OpenAI 兼容渠道，但必须用 video_id 打 /agnesapi 轮询，
// 因此按模型名前缀分出独立平台；该分支必须优先于 channel_type 判定。
func TestGetTaskPlatformRoutesAgnesVideoByModelPrefix(t *testing.T) {
	c, _ := gin.CreateTestContext(nil)
	c.Set("channel_type", constant.ChannelTypeOpenAI)
	c.Set("original_model", "agnes-video-2.5-flash")
	assert.Equal(t, string(constant.TaskPlatformAgnes), string(GetTaskPlatform(c)))

	c.Set("original_model", "agnes-video-2.5")
	assert.Equal(t, string(constant.TaskPlatformAgnes), string(GetTaskPlatform(c)))

	// 同一渠道的普通 chat 模型不应被分走
	c.Set("original_model", "agnes-2.5-flash")
	assert.Equal(t, "1", string(GetTaskPlatform(c)))
}

// 上游把内置 task adaptor 全部迁到 JS 插件后，agnes 没有对应插件；
// 若 GetTaskAdaptor 只查插件表就会返回 nil，提交 400 invalid_api_platform、
// 取回 400 invalid_channel_id。这条断言把 Go 兜底分支钉死。
func TestGetTaskAdaptorFallsBackToBuiltinAgnes(t *testing.T) {
	adaptor := GetTaskAdaptor(constant.TaskPlatformAgnes)
	require.NotNil(t, adaptor, "agnes must resolve to the built-in Go adaptor")
	assert.IsType(t, &taskagnes.TaskAdaptor{}, adaptor)

	// 插件体系正常的平台不应被兜底抢占
	pluginAdaptor := GetTaskAdaptor(constant.TaskPlatformSuno)
	assert.IsType(t, &jspluginadaptor.TaskAdaptor{}, pluginAdaptor)
}

func TestGetTaskAdaptorForRequestFallsBackToBuiltinAgnes(t *testing.T) {
	c, _ := gin.CreateTestContext(nil)
	platform, adaptor := getTaskAdaptorForRequest(c, constant.TaskPlatformAgnes)
	assert.Equal(t, string(constant.TaskPlatformAgnes), string(platform))
	assert.IsType(t, &taskagnes.TaskAdaptor{}, adaptor)
}
