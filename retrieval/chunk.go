package retrieval

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// ChunkTransformer 定长滑窗分块器（Transformer 参考实现）。
// Size 按字符（rune）计；Overlap 是相邻块的重叠字符数（< Size）。
// 每个块继承原文档 Metadata 并追加 chunk_index/chunk_total——
// 引用审计时能定位到原文档的第几块。
type ChunkTransformer struct {
	Size    int // 每块字符数，<=0 时取默认 500
	Overlap int // 相邻块重叠字符数，<0 视为 0，>= Size 视为 Size/4
}

// Transform 实现 Transformer。
func (c ChunkTransformer) Transform(_ context.Context, docs []Document) ([]Document, error) {
	size := c.Size
	if size <= 0 {
		size = 500
	}
	overlap := c.Overlap
	if overlap < 0 {
		overlap = 0
	}
	if overlap >= size {
		overlap = size / 4
	}

	var out []Document
	for _, d := range docs {
		runes := []rune(d.Content)
		if len(runes) <= size {
			out = append(out, d)
			continue
		}
		total := (len(runes)-overlap-1)/(size-overlap) + 1
		for start, i := 0, 0; start < len(runes); start, i = start+size-overlap, i+1 {
			end := start + size
			if end > len(runes) {
				end = len(runes)
			}
			chunk := d
			chunk.Content = string(runes[start:end])
			chunk.Metadata = cloneMetadata(d.Metadata)
			chunk.Embedding = nil // 块与原文档向量不同，必须重算
			out = append(out, chunk.WithMetadata("chunk_index", i).
				WithMetadata("chunk_total", total))
			if end == len(runes) {
				break
			}
		}
	}
	return out, nil
}

// cloneMetadata 深拷贝 map（分块产出各自独立，改一块不污染兄弟块）。
func cloneMetadata(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	c := make(map[string]any, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

// MarkdownChunkTransformer 面向 Markdown 文档的语义分块器（实现 Transformer）。
// 按 ATX 标题层级（# ~ ######）切分章节，严格保护围栏代码块（``` / ~~~）不被劈断，
// 每个块在 Metadata["headers"] 中记录所属标题路径（[]string）；单块超过 MaxSize 时
// 在非代码段落边界或回退 ChunkTransformer 二次切分。
type MarkdownChunkTransformer struct {
	MaxSize int // 单块字符数上限（<=0 取默认 1000）
	Overlap int // 回退定长分块时的重叠字符数（<=0 取 100）
}

// Transform 实现 Transformer。
func (m MarkdownChunkTransformer) Transform(ctx context.Context, docs []Document) ([]Document, error) {
	maxSize := m.MaxSize
	if maxSize <= 0 {
		maxSize = 1000
	}
	overlap := m.Overlap
	if overlap <= 0 {
		overlap = min(100, maxSize/5)
	}
	fallback := ChunkTransformer{Size: maxSize, Overlap: overlap}

	var out []Document
	for _, doc := range docs {
		sections := splitMarkdownSections(doc.Content)
		var docChunks []Document
		for _, sec := range sections {
			content := strings.TrimSpace(sec.body)
			if content == "" {
				continue
			}
			base := doc
			base.Content = content
			base.Metadata = cloneMetadata(doc.Metadata)
			base.Embedding = nil
			if len(sec.headers) > 0 {
				hdrs := append([]string(nil), sec.headers...)
				base = base.WithMetadata("headers", hdrs)
			}
			if utf8.RuneCountInString(content) <= maxSize {
				docChunks = append(docChunks, base)
				continue
			}
			// 超长章节：先按块级单元（围栏代码块整体 + 普通段落）贪心拼接，
			// 仅当单个普通段落超过 maxSize 时回退定长滑窗，保证代码块不被劈断。
			for _, part := range splitMarkdownUnits(content, maxSize, fallback, ctx, base) {
				docChunks = append(docChunks, part)
			}
		}
		total := len(docChunks)
		for i := range docChunks {
			docChunks[i] = docChunks[i].WithMetadata("chunk_index", i).WithMetadata("chunk_total", total)
		}
		out = append(out, docChunks...)
	}
	return out, nil
}

type mdSection struct {
	headers []string
	body    string
}

func splitMarkdownSections(text string) []mdSection {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var (
		sections []mdSection
		stack    []struct {
			level int
			title string
		}
		buf        []string
		inFence    bool
		fenceChar  byte
		fenceCount int
	)

	currentHeaders := func() []string {
		if len(stack) == 0 {
			return nil
		}
		h := make([]string, len(stack))
		for i, s := range stack {
			h[i] = s.title
		}
		return h
	}
	flush := func() {
		body := strings.TrimSpace(strings.Join(buf, "\n"))
		if body != "" {
			sections = append(sections, mdSection{headers: currentHeaders(), body: body})
		}
		buf = buf[:0]
	}

	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if ch, cnt := parseFenceMarker(trimmed); cnt >= 3 {
			if !inFence {
				inFence, fenceChar, fenceCount = true, ch, cnt
			} else if ch == fenceChar && cnt >= fenceCount && strings.TrimSpace(trimmed[cnt:]) == "" {
				inFence = false
			}
			buf = append(buf, line)
			continue
		}
		if !inFence {
			if level, title, ok := parseATXHeading(trimmed); ok {
				flush()
				for len(stack) > 0 && stack[len(stack)-1].level >= level {
					stack = stack[:len(stack)-1]
				}
				stack = append(stack, struct {
					level int
					title string
				}{level: level, title: title})
				buf = append(buf, line)
				continue
			}
		}
		buf = append(buf, line)
	}
	flush()
	return sections
}

func parseFenceMarker(trimmed string) (byte, int) {
	if len(trimmed) < 3 {
		return 0, 0
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	cnt := 0
	for cnt < len(trimmed) && trimmed[cnt] == ch {
		cnt++
	}
	if cnt < 3 {
		return 0, 0
	}
	return ch, cnt
}

func parseATXHeading(trimmed string) (int, string, bool) {
	level := 0
	for level < len(trimmed) && level < 6 && trimmed[level] == '#' {
		level++
	}
	if level == 0 || level >= len(trimmed) || (trimmed[level] != ' ' && trimmed[level] != '\t') {
		return 0, "", false
	}
	title := strings.TrimSpace(trimmed[level:])
	title = strings.TrimRight(title, " \t#")
	if title == "" {
		return 0, "", false
	}
	return level, title, true
}

func splitMarkdownUnits(content string, maxSize int, fallback ChunkTransformer, ctx context.Context, template Document) []Document {
	lines := strings.Split(content, "\n")
	type unit struct {
		text    string
		isFence bool
	}
	var units []unit
	var cur []string
	inFence := false
	var fenceChar byte
	fenceCount := 0

	flushCur := func(fenced bool) {
		if len(cur) == 0 {
			return
		}
		s := strings.TrimSpace(strings.Join(cur, "\n"))
		if s != "" {
			units = append(units, unit{text: s, isFence: fenced})
		}
		cur = cur[:0]
	}

	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if ch, cnt := parseFenceMarker(trimmed); cnt >= 3 {
			if !inFence {
				flushCur(false)
				inFence, fenceChar, fenceCount = true, ch, cnt
				cur = append(cur, line)
				continue
			}
			if ch == fenceChar && cnt >= fenceCount && strings.TrimSpace(trimmed[cnt:]) == "" {
				cur = append(cur, line)
				flushCur(true)
				inFence = false
				continue
			}
		}
		if !inFence && strings.TrimSpace(line) == "" {
			flushCur(false)
			continue
		}
		cur = append(cur, line)
	}
	flushCur(inFence)

	var out []Document
	var acc strings.Builder
	flushAcc := func() {
		if acc.Len() == 0 {
			return
		}
		d := template
		d.Content = acc.String()
		d.Metadata = cloneMetadata(template.Metadata)
		out = append(out, d)
		acc.Reset()
	}

	for _, u := range units {
		uLen := utf8.RuneCountInString(u.text)
		// 单个围栏代码块保持完整不劈断（即使超过 maxSize 也整块输出）。
		if u.isFence && uLen > maxSize {
			flushAcc()
			d := template
			d.Content = u.text
			d.Metadata = cloneMetadata(template.Metadata)
			out = append(out, d)
			continue
		}
		// 单个超长普通段落回退 ChunkTransformer。
		if !u.isFence && uLen > maxSize {
			flushAcc()
			d := template
			d.Content = u.text
			d.Metadata = cloneMetadata(template.Metadata)
			sub, _ := fallback.Transform(ctx, []Document{d})
			out = append(out, sub...)
			continue
		}
		sep := ""
		if acc.Len() > 0 {
			sep = "\n\n"
		}
		if acc.Len() > 0 && utf8.RuneCountInString(acc.String())+len(sep)+uLen > maxSize {
			flushAcc()
			sep = ""
		}
		acc.WriteString(sep)
		acc.WriteString(u.text)
	}
	flushAcc()
	return out
}

// FileLoader 本地文件/目录加载器（Loader 参考实现）。
// source 是文件或目录：目录时递归加载 .md/.txt（其他扩展名跳过）。
// 每个文件一个 Document，Content 为全文，Metadata 带 source/title。
type FileLoader struct{}

// Load 实现 Loader。
func (FileLoader) Load(_ context.Context, source string) ([]Document, error) {
	if source == "" {
		return nil, fmt.Errorf("retrieval: source 不能为空")
	}
	st, err := os.Stat(source)
	if err != nil {
		return nil, fmt.Errorf("retrieval: 无法访问 %s: %w", source, err)
	}

	if !st.IsDir() {
		return loadFile(source)
	}

	var files []string
	err = filepath.Walk(source, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err // 目录不可访问时如实上抛
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".md", ".txt":
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("retrieval: 遍历 %s 失败: %w", source, err)
	}

	var docs []Document
	for _, f := range files {
		d, err := loadFile(f)
		if err != nil {
			return nil, err
		}
		docs = append(docs, d...)
	}
	return docs, nil
}

func loadFile(path string) ([]Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("retrieval: 读取 %s 失败: %w", path, err)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("retrieval: %s 不是 UTF-8 文本（二进制/GBK 文件不支持）", path)
	}
	return []Document{{
		Content:  string(data),
		Metadata: map[string]any{"source": path, "title": filepath.Base(path)},
	}}, nil
}
