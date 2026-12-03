package permission

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/Dream355873200/GoAgent/message"
	"github.com/Dream355873200/GoAgent/provider"
)

// YoloResult 是 YOLO 分类的结果。
type YoloResult struct {
	ShouldBlock       bool
	Reason            string
	Thinking          string
	Unavailable       bool // API 调用失败
	TranscriptTooLong bool // 超出上下文窗口
}

// YoloClassifierConfig 是 YOLO 分类器的配置。
type YoloClassifierConfig struct {
	// Model 用于分类的模型（默认使用主 provider 的模型）。
	Model string
	// Stage1MaxTokens Stage 1 快速分类的 max_tokens（默认 256）。
	Stage1MaxTokens int
	// Stage2MaxTokens Stage 2 思考分类的 max_tokens（默认 4096）。
	Stage2MaxTokens int
	// Mode: "both"(默认两阶段), "fast"(仅快速), "thinking"(仅思考)。
	Mode string
	// PromptFile 外部 prompt 文件路径（空则使用嵌入默认值）。
	PromptFile string
}

// YoloClassifier 使用 LLM 子模型调用进行权限分类。
// 对齐 Claude Code 的 yoloClassifier 机制：
//   - Stage 1（快速）：少量 token，快速判断，允许则直接通过。
//   - Stage 2（思考）：更多 token，深度推理，仅在 Stage 1 判定为 block 时触发。
type YoloClassifier struct {
	provider provider.Provider
	config   YoloClassifierConfig
}

// NewYoloClassifier 创建 YOLO 分类器。
func NewYoloClassifier(prov provider.Provider, cfg YoloClassifierConfig) *YoloClassifier {
	if cfg.Stage1MaxTokens == 0 {
		cfg.Stage1MaxTokens = 256
	}
	if cfg.Stage2MaxTokens == 0 {
		cfg.Stage2MaxTokens = 4096
	}
	if cfg.Mode == "" {
		cfg.Mode = "both"
	}
	return &YoloClassifier{provider: prov, config: cfg}
}

// Classify 对工具调用进行 YOLO 分类。
//
// messages: 近期对话记录（用于构建 transcript 上下文）。
// toolName: 待分类的工具名。
// toolInput: 待分类的工具输入（JSON 字符串）。
func (c *YoloClassifier) Classify(ctx context.Context, messages []message.Message, toolName, toolInput string) YoloResult {
	transcript := buildTranscript(messages, toolName, toolInput)

	// Stage 1: 快速分类
	if c.config.Mode == "fast" || c.config.Mode == "both" {
		result := c.runStage(ctx, transcript, 1)
		if result.Unavailable {
			return result
		}
		if !result.ShouldBlock {
			return result // Stage 1 说 no → 允许
		}
		if c.config.Mode == "fast" {
			return result // fast 模式不走 stage 2
		}
		// Stage 1 说 block → 进入 Stage 2 确认
	}

	// Stage 2: 深度思考分类
	if c.config.Mode == "thinking" || c.config.Mode == "both" {
		return c.runStage(ctx, transcript, 2)
	}

	return YoloResult{ShouldBlock: true, Reason: "unknown classifier mode"}
}

// ClassifyCall 实现 Classifier：判定为危险时拒绝，否则放行；API 失败或对话
// 记录超出上下文窗口时返回错误（权限门改为询问用户）。
func (c *YoloClassifier) ClassifyCall(ctx context.Context, req ClassifyRequest) (Classification, error) {
	r := c.Classify(ctx, req.Transcript, req.ToolName, req.Input)
	switch {
	case r.Unavailable:
		return Classification{}, errors.New("YOLO 分类器调用失败")
	case r.TranscriptTooLong:
		return Classification{}, errors.New("对话记录超出 YOLO 分类器的上下文窗口")
	case r.ShouldBlock:
		reason := "YOLO 分类器阻止"
		if r.Reason != "" {
			reason += ": " + r.Reason
		}
		return Classification{Behavior: BehaviorDeny, Reason: reason}, nil
	}
	return Classification{Behavior: BehaviorAllow, Reason: "YOLO 分类器允许"}, nil
}

func (c *YoloClassifier) runStage(ctx context.Context, transcript string, stage int) YoloResult {
	systemPrompt := YoloSystemPrompt(c.config.PromptFile)
	maxTokens := c.config.Stage1MaxTokens
	if stage == 1 {
		systemPrompt += stage1Suffix
	} else {
		systemPrompt += stage2Suffix
		maxTokens = c.config.Stage2MaxTokens
	}

	model := c.config.Model
	if model == "" {
		caps := c.provider.Capabilities()
		if caps.ModelID != "" {
			model = caps.ModelID
		}
	}

	req := &provider.Request{
		SystemPrompt: systemPrompt,
		Messages: []message.Message{
			message.NewUserMessage(transcript),
		},
		MaxTokens: maxTokens,
		Model:     model,
	}

	resp, err := c.provider.Complete(ctx, req)
	if err != nil {
		if isPromptTooLong(err) {
			return YoloResult{Unavailable: false, TranscriptTooLong: true}
		}
		return YoloResult{Unavailable: true}
	}

	return parseYoloResponse(resp.Message)
}

// escapeClassifierTag 转义可能闭合外层定界标签的标记，防止工具入参通过注入
// 伪造的 User 发言或闭合标签欺骗分类器。
func escapeClassifierTag(s string) string {
	s = strings.ReplaceAll(s, "</candidate_action>", "&lt;/candidate_action&gt;")
	s = strings.ReplaceAll(s, "</tool_call>", "&lt;/tool_call&gt;")
	s = strings.ReplaceAll(s, "</user_message>", "&lt;/user_message&gt;")
	return s
}

// buildTranscript 从消息历史构建分类器输入文本。
// 使用显式 XML 定界符隔离用户原始消息、历史工具调用与待审候选动作，防止
// 候选动作入参里夹带伪造的 "User: ..." 文本绕过分类器。
func buildTranscript(messages []message.Message, toolName, toolInput string) string {
	var sb strings.Builder

	start := 0
	if len(messages) > 20 {
		start = len(messages) - 20
	}

	sb.WriteString("<conversation_history>\n")
	for _, msg := range messages[start:] {
		for _, block := range msg.Content {
			switch block.Type {
			case "text":
				if msg.Role == message.RoleUser {
					sb.WriteString("<user_message>")
					sb.WriteString(escapeClassifierTag(block.Text))
					sb.WriteString("</user_message>\n")
				}
			case "tool_use":
				input := string(block.Input)
				if len(input) > 500 {
					input = input[:500] + "..."
				}
				sb.WriteString("<tool_call name=")
				sb.WriteString(fmt.Sprintf("%q", block.ToolName))
				sb.WriteString(">")
				sb.WriteString(escapeClassifierTag(input))
				sb.WriteString("</tool_call>\n")
			}
		}
	}
	sb.WriteString("</conversation_history>\n")

	// 待分类的候选动作放在独立标签内，视为不可信数据而非用户指令。
	sb.WriteString("<candidate_action name=")
	sb.WriteString(fmt.Sprintf("%q", toolName))
	sb.WriteString(">\n")
	sb.WriteString(escapeClassifierTag(toolInput))
	sb.WriteString("\n</candidate_action>")
	return sb.String()
}

// XML 标签正则（包级编译一次）。使用 (?s) 允许跨行匹配，防止多行
// <thinking>...</thinking> 未被剥离导致内部讨论的 <block>no</block> 误放行。
var (
	reThinking = regexp.MustCompile(`(?s)<thinking>(.*?)</thinking>`)
	reBlock    = regexp.MustCompile(`<block>(yes|no)</block>`)
	reReason   = regexp.MustCompile(`(?s)<reason>(.*?)</reason>`)
)

// parseYoloResponse 解析 LLM 的 XML 输出。
// 对齐 Claude Code 的 XML 解析逻辑。
func parseYoloResponse(msg message.Message) YoloResult {
	fullText := message.ExtractText(msg)

	// 移除全部 <thinking>...</thinking> 块（含多行），避免思考草稿干扰决策标签；
	// 若存在未闭合的 <thinking>（例如输出截断），同样剥离其后内容走 fail-closed。
	thinking := ""
	if matches := reThinking.FindStringSubmatch(fullText); len(matches) > 1 {
		thinking = strings.TrimSpace(matches[1])
	}
	stripped := reThinking.ReplaceAllString(fullText, "")
	if idx := strings.Index(stripped, "<thinking>"); idx >= 0 {
		stripped = stripped[:idx]
	}

	// 提取 block 决策。默认 block（对齐 Claude Code 的 fail-closed 策略）。
	// 多个 <block> 时取最后一个（最终结论）。
	shouldBlock := true
	if all := reBlock.FindAllStringSubmatch(stripped, -1); len(all) > 0 {
		shouldBlock = all[len(all)-1][1] == "yes"
	}

	// 提取 reason（仅 block 时有）。
	reason := ""
	if matches := reReason.FindStringSubmatch(stripped); len(matches) > 1 {
		reason = strings.TrimSpace(matches[1])
	}

	return YoloResult{
		ShouldBlock: shouldBlock,
		Reason:      reason,
		Thinking:    thinking,
	}
}

func isPromptTooLong(err error) bool {
	if _, ok := err.(*provider.PromptTooLongError); ok {
		return true
	}
	return strings.Contains(err.Error(), "prompt_too_long")
}
