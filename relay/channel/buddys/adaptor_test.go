package buddys

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// TestBuddysDoRequestDispatch 锁定嵌入派发不变量：覆写的 DoRequest 传自身给
// DoApiRequest，请求命中上游 OpenAI 兼容路径并携带渠道 key。
func TestBuddysDoRequestDispatch(t *testing.T) {
	var gotPath, gotAuth atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath.Store(r.URL.Path)
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(server.Close)

	service.InitHttpClient()

	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	body := `{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"stream":false,"max_tokens":16}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))

	adaptor := &Adaptor{}
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelBaseUrl: server.URL + "/v1",
			ApiKey:         "sk-buddys-test",
		},
		RelayMode:      relayconstant.RelayModeChatCompletions,
		RequestURLPath: "/v1/chat/completions",
	}

	resp, err := adaptor.DoRequest(c, info, strings.NewReader(body))
	require.NoError(t, err)
	httpResp, ok := resp.(*http.Response)
	require.True(t, ok)
	require.Equal(t, http.StatusOK, httpResp.StatusCode)

	assert.Equal(t, "/v1/chat/completions", gotPath.Load())
	assert.Equal(t, "Bearer sk-buddys-test", gotAuth.Load())
}

// TestBuddysGetRequestURLAvoidsVersionDuplication 锁定 base_url 带 /v1 时的
// 去重：渠道按 /v1/models 地址填写 base_url，不得拼出 /v1/v1/...。
func TestBuddysGetRequestURLAvoidsVersionDuplication(t *testing.T) {
	adaptor := &Adaptor{}
	cases := []struct {
		name     string
		baseURL  string
		path     string
		expected string
	}{
		{"base with v1", "http://192.168.56.1:3033/v1", "/v1/chat/completions", "http://192.168.56.1:3033/v1/chat/completions"},
		{"base with v1 trailing slash", "http://192.168.56.1:3033/v1/", "/v1/chat/completions", "http://192.168.56.1:3033/v1/chat/completions"},
		{"base without v1", "http://192.168.56.1:3033", "/v1/chat/completions", "http://192.168.56.1:3033/v1/chat/completions"},
		{"path without v1 prefix", "http://192.168.56.1:3033/v1", "/chat/completions", "http://192.168.56.1:3033/v1/chat/completions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := &relaycommon.RelayInfo{
				ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: tc.baseURL},
				RelayMode:   relayconstant.RelayModeChatCompletions,

				RequestURLPath: tc.path,
			}
			url, err := adaptor.GetRequestURL(info)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, url)
		})
	}
}
