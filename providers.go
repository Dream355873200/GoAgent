package goagent

import (
	"context"
	"os"

	"github.com/Dream355873200/GoAgent/provider"
	"github.com/Dream355873200/GoAgent/provider/anthropic"
	"github.com/Dream355873200/GoAgent/provider/gemini"
	"github.com/Dream355873200/GoAgent/provider/openai"
)

// WithOpenAI 使用 OpenAI 兼容 API 作为 Provider。
// 支持 OpenAI、Ollama、OpenRouter、vLLM 等任何兼容 API。
//
// 未指定的参数自动从环境变量读取：
//   - model:   OPENAI_MODEL（默认 "qwen2.5:7b"）
//   - baseURL: OPENAI_BASE_URL（默认 "http://localhost:11434/v1"）
//   - apiKey:  OPENAI_API_KEY（默认 ""，即无需鉴权）
//
// 示例：
//
//	// 环境变量配置一切，最简启动
//	goagent.New(goagent.WithOpenAI())
//
//	// 也可直接用 ProviderConfig（更直观，推荐）
//	goagent.New(goagent.ProviderConfig{
//	    Model:  "gpt-4o",
//	    APIKey: "sk-...",
//	    BaseURL: "https://api.openai.com/v1",
//	})
func WithOpenAI() Option {
	model := os.Getenv("OPENAI_MODEL")
	baseURL := os.Getenv("OPENAI_BASE_URL")
	apiKey := os.Getenv("OPENAI_API_KEY")
	if model == "" {
		model = "qwen2.5:7b"
	}
	if baseURL == "" {
		baseURL = "http://localhost:11434/v1"
	}
	return ProviderConfig{
		Type:    "openai",
		Model:   model,
		APIKey:  apiKey,
		BaseURL: baseURL,
	}
}

// WithAnthropic 使用 Anthropic Claude API 作为 Provider。
//
// 未指定的参数自动从环境变量读取：
//   - apiKey: ANTHROPIC_API_KEY
//   - model:  ANTHROPIC_MODEL（默认 "claude-sonnet-4-6-v1"）
//
// 示例：
//
//	// 环境变量配置一切
//	goagent.New(goagent.WithAnthropic())
//
//	// 也可直接用 ProviderConfig（更直观，推荐）
//	goagent.New(goagent.ProviderConfig{
//	    Type:   "anthropic",
//	    Model:  "claude-sonnet-4-6",
//	    APIKey: "sk-ant-...",
//	})
func WithAnthropic() Option {
	model := os.Getenv("ANTHROPIC_MODEL")
	apiKey := os.Getenv("ANTHROPIC_API_KEY")
	if model == "" {
		model = "claude-sonnet-4-6-v1"
	}
	return ProviderConfig{
		Type:   "anthropic",
		Model:  model,
		APIKey: apiKey,
	}
}

// WithGemini 使用 Google Gemini API 作为 Provider（从环境变量 GEMINI_API_KEY/GOOGLE_API_KEY 与 GEMINI_MODEL 读取）。
func WithGemini() Option {
	model := os.Getenv("GEMINI_MODEL")
	if model == "" {
		model = gemini.DefaultModel
	}
	apiKey := os.Getenv("GEMINI_API_KEY")
	if apiKey == "" {
		apiKey = os.Getenv("GOOGLE_API_KEY")
	}
	return ProviderConfig{
		Type:   "gemini",
		Model:  model,
		APIKey: apiKey,
	}
}

// Gemini 创建一个 Google Gemini provider。
func Gemini(ctx context.Context, cfg gemini.Config) (provider.Provider, error) {
	return gemini.New(ctx, cfg)
}

// ---------------------------------------------------------------------------
// 低层 Provider 工厂（需要精细控制时使用）
// ---------------------------------------------------------------------------

// AnthropicOption 是 Anthropic Provider 的配置选项（高级用法）。
type AnthropicOption = anthropic.Option

// Model 返回一个 anthropic.Option，设置模型 ID。
func Model(model string) AnthropicOption {
	return anthropic.WithModel(model)
}

// Anthropic 创建一个 Anthropic provider（大多数场景用 WithAnthropic 即可）。
func Anthropic(apiKey string, opts ...anthropic.Option) provider.Provider {
	return anthropic.New(apiKey, opts...)
}

// OpenAI 创建一个 OpenAI 兼容的 provider（大多数场景用 ProviderConfig 即可）。
func OpenAI(cfg openai.Config) provider.Provider {
	return openai.New(cfg)
}

// BuildProvider 根据 ProviderConfig 创建对应的 provider.Provider 实例。
// 用于需要单独创建 provider（不通过 ga.New）的场景，如多阶段流水线。
//
// 示例：
//
//	prov := goagent.BuildProvider(goagent.ProviderConfig{
//	    Type:   "openai",
//	    Model:  "gpt-4o",
//	    APIKey: "sk-...",
//	})
func BuildProvider(cfg ProviderConfig) provider.Provider {
	typ := cfg.Type
	if typ == "" {
		typ = "openai"
	}

	switch typ {
	case "anthropic":
		model := cfg.Model
		if model == "" {
			model = "claude-sonnet-4-6-v1"
		}
		opts := []anthropic.Option{anthropic.WithModel(model)}
		if cfg.BaseURL != "" {
			opts = append(opts, anthropic.WithBaseURL(cfg.BaseURL))
		}
		return anthropic.New(cfg.APIKey, opts...)
	case "gemini":
		p, err := gemini.New(context.Background(), gemini.Config{
			APIKey:          cfg.APIKey,
			Model:           cfg.Model,
			BaseURL:         cfg.BaseURL,
			ContextWindow:   cfg.ContextWindow,
			MaxOutputTokens: cfg.MaxOutputTokens,
		})
		if err != nil {
			panic("goagent: BuildProvider(gemini): " + err.Error())
		}
		return p
	case "openai-responses":
		return openai.New(openai.Config{
			APIKey:          cfg.APIKey,
			BaseURL:         cfg.BaseURL,
			Model:           cfg.Model,
			ContextWindow:   cfg.ContextWindow,
			MaxOutputTokens: cfg.MaxOutputTokens,
			UseResponsesAPI: true,
		})
	default: // "openai" 及其他兼容 API
		return openai.New(openai.Config{
			APIKey:          cfg.APIKey,
			BaseURL:         cfg.BaseURL,
			Model:           cfg.Model,
			ContextWindow:   cfg.ContextWindow,
			MaxOutputTokens: cfg.MaxOutputTokens,
		})
	}
}
