package buddys

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFetchModels 锁定花名册解析：只取 id、去空去重保序、带 Bearer key，
// 且 base URL 自带 /v1 时不得重复拼接。
func TestFetchModels(t *testing.T) {
	var gotPath, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"Doubao-Seed-2.1-Turbo","owned_by":"trae","max_mode":false},
			{"id":" glm-5.3-flash "},
			{"id":""},
			{"id":"Doubao-Seed-2.1-Turbo"},
			{"id":"glm-5.3-flashx","architecture":{"context_length":1000000}}
		]}`))
	}))
	t.Cleanup(server.Close)

	models, err := FetchModels(context.Background(), "sk-buddys-test", server.URL+"/v1", "")
	require.NoError(t, err)
	assert.Equal(t, []string{"Doubao-Seed-2.1-Turbo", "glm-5.3-flash", "glm-5.3-flashx"}, models)
	assert.Equal(t, "/v1/models", gotPath)
	assert.Equal(t, "Bearer sk-buddys-test", gotAuth)
}

// TestFetchModelsRejectsNon200 上游密钥失效时返回错误而非空列表，避免同步
// 逻辑把渠道模型清空。
func TestFetchModelsRejectsNon200(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
	}))
	t.Cleanup(server.Close)

	_, err := FetchModels(context.Background(), "bad-key", server.URL, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
}
