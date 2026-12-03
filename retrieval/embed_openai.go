package retrieval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// OpenAIEmbedderConfig 配置 OpenAI 兼容 /v1/embeddings 向量化器（支持 OpenAI、Ollama、vLLM 等）。
type OpenAIEmbedderConfig struct {
	APIKey     string
	BaseURL    string       // 默认 "https://api.openai.com/v1"
	Model      string       // 默认 "text-embedding-3-small"
	Dimensions int          // 可选：截断输出维度（>0 时随请求发送）
	BatchSize  int          // 单批最大文本数（<=0 时默认 64）
	HTTPClient *http.Client // 可选自定义客户端
	Headers    map[string]string
}

// OpenAIEmbedder 实现 Embedder 接口，调用 OpenAI 兼容 /v1/embeddings 端点。
type OpenAIEmbedder struct {
	cfg OpenAIEmbedderConfig
}

// NewOpenAIEmbedder 创建 OpenAI 兼容 Embedder。
func NewOpenAIEmbedder(cfg OpenAIEmbedderConfig) *OpenAIEmbedder {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.openai.com/v1"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Model == "" {
		cfg.Model = "text-embedding-3-small"
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 64
	}
	return &OpenAIEmbedder{cfg: cfg}
}

type openAIEmbedRequest struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	Dimensions     int      `json:"dimensions,omitempty"`
	EncodingFormat string   `json:"encoding_format,omitempty"`
}

type openAIEmbedResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error,omitempty"`
}

// EmbedStrings 实现 Embedder 接口，按 BatchSize 自动分批并保持输出顺序与输入一一对应。
func (e *OpenAIEmbedder) EmbedStrings(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	client := e.cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	endpoint := e.cfg.BaseURL + "/embeddings"
	out := make([][]float32, len(texts))

	for start := 0; start < len(texts); start += e.cfg.BatchSize {
		end := start + e.cfg.BatchSize
		if end > len(texts) {
			end = len(texts)
		}
		batch := texts[start:end]
		vecs, err := e.embedBatch(ctx, client, endpoint, batch)
		if err != nil {
			return nil, err
		}
		copy(out[start:end], vecs)
	}
	return out, nil
}

func (e *OpenAIEmbedder) embedBatch(ctx context.Context, client *http.Client, endpoint string, batch []string) ([][]float32, error) {
	payload := openAIEmbedRequest{
		Model:          e.cfg.Model,
		Input:          batch,
		Dimensions:     e.cfg.Dimensions,
		EncodingFormat: "float",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("retrieval: 编码 embedding 请求失败: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("retrieval: 构造 embedding 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if e.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.cfg.APIKey)
	}
	for k, v := range e.cfg.Headers {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("retrieval: 调用 embeddings 端点失败: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("retrieval: 读取 embeddings 响应失败: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("retrieval: embeddings 端点返回 %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed openAIEmbedResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("retrieval: 解析 embeddings 响应失败: %w", err)
	}
	if parsed.Error != nil {
		return nil, fmt.Errorf("retrieval: embeddings 错误 (%s): %s", parsed.Error.Type, parsed.Error.Message)
	}
	if len(parsed.Data) != len(batch) {
		return nil, fmt.Errorf("retrieval: embeddings 返回数量不匹配: got %d, want %d", len(parsed.Data), len(batch))
	}

	vecs := make([][]float32, len(batch))
	for _, item := range parsed.Data {
		if item.Index < 0 || item.Index >= len(batch) {
			return nil, fmt.Errorf("retrieval: embeddings 返回非法索引 %d", item.Index)
		}
		vecs[item.Index] = item.Embedding
	}
	return vecs, nil
}
