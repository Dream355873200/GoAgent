package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/Dream355873200/GoAgent/executor"
	"github.com/Dream355873200/GoAgent/permission"
	"github.com/Dream355873200/GoAgent/provider"
)

// toolSearchName 是延迟工具发现的内置元工具名。
const toolSearchName = "tool_search"

// deferredCatalog 管理延迟工具索引与按需激活状态。
// 非延迟工具始终排在请求工具列表前缀且顺序不变（保持 KV Cache 稳定），
// 被 tool_search 激活的延迟工具按激活顺序追加在尾部。
type deferredCatalog struct {
	mu          sync.Mutex
	eager       []ToolEntry
	deferred    []ToolEntry
	deferredIdx map[string]ToolEntry
	activeOrder []string
	activeSet   map[string]bool
	version     int
}

func newDeferredCatalog(tools []ToolEntry) *deferredCatalog {
	var eager, deferred []ToolEntry
	for _, t := range tools {
		if t.Deferred && t.Name != toolSearchName {
			deferred = append(deferred, t)
		} else {
			eager = append(eager, t)
		}
	}
	if len(deferred) == 0 {
		return nil
	}
	idx := make(map[string]ToolEntry, len(deferred))
	for _, t := range deferred {
		idx[t.Name] = t
	}
	dc := &deferredCatalog{
		eager:       eager,
		deferred:    deferred,
		deferredIdx: idx,
		activeSet:   make(map[string]bool),
	}
	// 自动注入 tool_search 元工具（除非宿主已注册同名工具）。
	hasSearch := false
	for _, t := range eager {
		if t.Name == toolSearchName {
			hasSearch = true
			break
		}
	}
	if !hasSearch {
		dc.eager = append(dc.eager, dc.searchToolEntry())
	}
	return dc
}

func (dc *deferredCatalog) searchToolEntry() ToolEntry {
	return ToolEntry{
		Name: toolSearchName,
		Description: fmt.Sprintf(
			"搜索并按需激活延迟加载的工具（当前共有 %d 个未展开工具）。输入关键词或精确工具名，"+
				"匹配到的工具将立即可用并在下一轮携带完整参数 schema。传 query=\"*\" 可列出摘要。",
			len(dc.deferred),
		),
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{
					"type":        "string",
					"description": "搜索关键词、工具名或 *（列出全部延迟工具摘要）",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "最多激活/返回的匹配工具数，默认 5",
				},
			},
			"required": []string{"query"},
		},
		Permission: permission.LevelReadOnly,
		Class:      executor.ClassReadOnly,
		ExecuteFn: func(_ context.Context, raw json.RawMessage) (string, error) {
			var in struct {
				Query string `json:"query"`
				Limit int    `json:"limit"`
			}
			if err := json.Unmarshal(raw, &in); err != nil {
				return "", fmt.Errorf("tool_search 参数解析失败: %w", err)
			}
			return dc.searchAndActivate(in.Query, in.Limit), nil
		},
	}
}

func (dc *deferredCatalog) searchAndActivate(query string, limit int) string {
	query = strings.TrimSpace(query)
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}

	dc.mu.Lock()
	defer dc.mu.Unlock()

	if query == "" || query == "*" {
		var sb strings.Builder
		fmt.Fprintf(&sb, "共有 %d 个延迟工具（可用 tool_search 传入具体名称或关键词激活）：\n", len(dc.deferred))
		for _, t := range dc.deferred {
			status := ""
			if dc.activeSet[t.Name] {
				status = " [已激活]"
			}
			fmt.Fprintf(&sb, "- %s%s: %s\n", t.Name, status, truncateBrief(t.Description, 80))
		}
		return sb.String()
	}

	terms := strings.Fields(strings.ToLower(query))
	type scored struct {
		tool  ToolEntry
		score int
	}
	var matches []scored
	for _, t := range dc.deferred {
		nameL := strings.ToLower(t.Name)
		descL := strings.ToLower(t.Description)
		score := 0
		if nameL == strings.ToLower(query) {
			score += 100
		}
		for _, term := range terms {
			if strings.Contains(nameL, term) {
				score += 10
			}
			if strings.Contains(descL, term) {
				score += 3
			}
		}
		if score > 0 {
			matches = append(matches, scored{tool: t, score: score})
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return matches[i].score > matches[j].score
	})
	if len(matches) == 0 {
		return fmt.Sprintf("未找到匹配 %q 的延迟工具（可传 query=\"*\" 查看全部 %d 个延迟工具）。", query, len(dc.deferred))
	}
	if len(matches) > limit {
		matches = matches[:limit]
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "已激活 %d 个工具（下一轮起可直接调用）：\n", len(matches))
	for _, m := range matches {
		if !dc.activeSet[m.tool.Name] {
			dc.activeSet[m.tool.Name] = true
			dc.activeOrder = append(dc.activeOrder, m.tool.Name)
			dc.version++
		}
		fmt.Fprintf(&sb, "- %s: %s\n", m.tool.Name, truncateBrief(m.tool.Description, 140))
	}
	return sb.String()
}

// buildDefs 构建当前轮次的工具定义列表：非延迟工具在前（并在最后一个非延迟工具打缓存断点，
// 保障前缀稳定性），已激活延迟工具追加在后。
func (dc *deferredCatalog) buildDefs(caps provider.Capabilities, cacheTTL string) ([]provider.ToolDefinition, int) {
	dc.mu.Lock()
	defer dc.mu.Unlock()

	defs := make([]provider.ToolDefinition, 0, len(dc.eager)+len(dc.activeOrder))
	for _, t := range dc.eager {
		defs = append(defs, provider.ToolDefinition{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
			Strict:      t.Strict,
		})
	}
	if caps.SupportsCaching && len(defs) > 0 {
		defs[len(defs)-1].CacheControl = &provider.CacheControl{Type: "ephemeral", TTL: cacheTTL}
	}
	for _, name := range dc.activeOrder {
		t := dc.deferredIdx[name]
		defs = append(defs, provider.ToolDefinition{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
			Strict:      t.Strict,
		})
	}
	return defs, dc.version
}

func (dc *deferredCatalog) currentVersion() int {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	return dc.version
}

func truncateBrief(s string, maxRunes int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}
