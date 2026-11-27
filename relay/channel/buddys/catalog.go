package buddys

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"
)

type catalogResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// FetchModels 拉取 BuddyS 上游的模型花名册（GET {base}/models）。上游 data
// 条目带大量 OpenAI 扩展字段，只取 id；去空去重保序。
func FetchModels(ctx context.Context, key, baseURL string, proxy string) ([]string, error) {
	client, err := service.NewProxyHttpClient(proxy)
	if err != nil {
		return nil, err
	}
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx2, http.MethodGet, strings.TrimSuffix(baseURL, "/")+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("buddys /models HTTP %d: %s", resp.StatusCode, common.GetJsonType(body))
	}
	var catalog catalogResponse
	if err := common.Unmarshal(body, &catalog); err != nil {
		return nil, fmt.Errorf("buddys /models parse: %w", err)
	}
	seen := make(map[string]bool, len(catalog.Data))
	models := make([]string, 0, len(catalog.Data))
	for _, item := range catalog.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, id)
	}
	return models, nil
}
