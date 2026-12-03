package retrieval

import (
	"context"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode"
)

// BM25Retriever 内存级 Okapi BM25 词法检索器，同时实现 Store 与 Retriever。
// 内置中英文混合分词器：英文/数字按小写词元切分，中日韩（CJK）字符提取 unigram + bigram，
// 无需外部词典即可在中文、英文及混合知识库上开箱即用。
type BM25Retriever struct {
	mu sync.RWMutex

	K1 float64 // 词频饱和参数（默认 1.5）
	B  float64 // 文档长度归一化参数（默认 0.75）

	// Tokenizer 可选自定义分词器；为空时使用默认中英文混合分词器。
	Tokenizer func(text string) []string

	docs     []bm25Doc
	df       map[string]int // term -> 包含该词的文档数
	totalLen int            // 所有文档总词项数
}

type bm25Doc struct {
	doc    Document
	tf     map[string]int
	length int
}

// NewBM25Retriever 创建一个默认参数（k1=1.5, b=0.75）的 BM25Retriever。
func NewBM25Retriever() *BM25Retriever {
	return &BM25Retriever{
		K1: 1.5,
		B:  0.75,
		df: make(map[string]int),
	}
}

// Store 实现 Store 接口：将文档建立倒排统计并追加到索引。
func (b *BM25Retriever) Store(ctx context.Context, docs []Document) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.df == nil {
		b.df = make(map[string]int)
	}
	tok := b.tokenizer()
	for _, d := range docs {
		terms := tok(d.Content)
		tf := make(map[string]int, len(terms))
		for _, t := range terms {
			tf[t]++
		}
		for t := range tf {
			b.df[t]++
		}
		b.docs = append(b.docs, bm25Doc{
			doc:    d,
			tf:     tf,
			length: len(terms),
		})
		b.totalLen += len(terms)
	}
	return nil
}

// Retrieve 实现 Retriever 接口：按 Okapi BM25 相关性返回得分 > 0 的前 topK 文档。
func (b *BM25Retriever) Retrieve(ctx context.Context, query string, topK int) ([]Document, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.RLock()
	defer b.mu.RUnlock()

	n := len(b.docs)
	if n == 0 || strings.TrimSpace(query) == "" {
		return nil, nil
	}

	k1 := b.K1
	if k1 <= 0 {
		k1 = 1.5
	}
	paramB := b.B
	if paramB < 0 || paramB > 1 {
		paramB = 0.75
	}
	avgDL := float64(b.totalLen) / float64(n)
	if avgDL <= 0 {
		avgDL = 1
	}

	qTerms := b.tokenizer()(query)
	if len(qTerms) == 0 {
		return nil, nil
	}
	// 对查询词去重统计权重（保留查询内出现频次）
	qFreq := make(map[string]int, len(qTerms))
	for _, t := range qTerms {
		qFreq[t]++
	}

	type scored struct {
		idx   int
		score float64
	}
	var hits []scored
	for i, d := range b.docs {
		if d.length == 0 {
			continue
		}
		var score float64
		dlNorm := 1.0 - paramB + paramB*(float64(d.length)/avgDL)
		for term, qf := range qFreq {
			tf := d.tf[term]
			if tf == 0 {
				continue
			}
			df := b.df[term]
			// Lucene/BM25+ 变体 IDF，保证非负：ln(1 + (N - df + 0.5)/(df + 0.5))
			idf := math.Log(1.0 + (float64(n)-float64(df)+0.5)/(float64(df)+0.5))
			tfPart := (float64(tf) * (k1 + 1.0)) / (float64(tf) + k1*dlNorm)
			score += idf * tfPart * float64(qf)
		}
		if score > 0 {
			hits = append(hits, scored{idx: i, score: score})
		}
	}

	sort.SliceStable(hits, func(i, j int) bool {
		return hits[i].score > hits[j].score
	})
	limit := len(hits)
	if topK > 0 && topK < limit {
		limit = topK
	}
	out := make([]Document, limit)
	for i := 0; i < limit; i++ {
		out[i] = b.docs[hits[i].idx].doc.WithScore(hits[i].score)
	}
	return out, nil
}

func (b *BM25Retriever) tokenizer() func(string) []string {
	if b.Tokenizer != nil {
		return b.Tokenizer
	}
	return tokenizeHybrid
}

// tokenizeHybrid 中英文混合分词器：
// - 连续的 ASCII/拉丁字母数字（含下划线）作为小写词元；
// - 连续的 CJK 字符输出全部 unigram，并对相邻字符输出 bigram（兼顾召回与短语精度）。
func tokenizeHybrid(text string) []string {
	var tokens []string
	var asciiBuf strings.Builder
	var cjkRun []rune

	flushASCII := func() {
		if asciiBuf.Len() > 0 {
			tokens = append(tokens, strings.ToLower(asciiBuf.String()))
			asciiBuf.Reset()
		}
	}
	flushCJK := func() {
		if len(cjkRun) == 0 {
			return
		}
		for i, r := range cjkRun {
			tokens = append(tokens, string(r))
			if i+1 < len(cjkRun) {
				tokens = append(tokens, string(cjkRun[i:i+2]))
			}
		}
		cjkRun = cjkRun[:0]
	}

	for _, r := range text {
		switch {
		case isCJK(r):
			flushASCII()
			cjkRun = append(cjkRun, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			flushCJK()
			asciiBuf.WriteRune(r)
		default:
			flushASCII()
			flushCJK()
		}
	}
	flushASCII()
	flushCJK()
	return tokens
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}
