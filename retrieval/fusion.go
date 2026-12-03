package retrieval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
)

// FusionRetriever 多路检索融合器（组合模式为设计约定）：
// Children 并发各自检索，Merge 策略把多路结果合成一路。
// 多路（向量+BM25+图谱）在这里用普通 Go 代码组合——框架不穷举组合，
// 拓扑自由度从框架转移给使用者（类型检查/可调试/IDE 全在）。
//
// 任一子检索器报错则整体报错（fail-closed）：静默丢一路会导致检索
// 结果看起来正常实则缺料，宁可让上层显式处理。
type FusionRetriever struct {
	// Children 参与融合的子检索器（至少一个）。
	Children []Retriever

	// Merge 融合策略：入参是各子检索器的结果（与 Children 同序），
	// 出参是融合后的最终列表（长度自定，建议不超过 topK）。
	// 预置策略见 MergeInterleaveByScore；nil 时用它兜底。
	Merge func(query string, results [][]Document, topK int) []Document
}

// Retrieve 实现 Retriever。子检索器并发执行（ctx 取消时全部中止）。
func (f *FusionRetriever) Retrieve(ctx context.Context, query string, topK int) ([]Document, error) {
	if len(f.Children) == 0 {
		return nil, fmt.Errorf("retrieval: FusionRetriever 无子检索器")
	}

	results := make([][]Document, len(f.Children))
	errs := make([]error, len(f.Children))
	var wg sync.WaitGroup
	for i, child := range f.Children {
		wg.Add(1)
		go func(i int, child Retriever) {
			defer wg.Done()
			docs, err := child.Retrieve(ctx, query, topK)
			results[i] = docs
			errs[i] = err
		}(i, child)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			return nil, fmt.Errorf("retrieval: 子检索器 %d 失败: %w", i, err)
		}
	}

	merge := f.Merge
	if merge == nil {
		merge = MergeInterleaveByScore
	}
	return merge(query, results, topK), nil
}

// MergeInterleaveByScore 预置融合策略：每路内部按分数降序，路间轮流
// 取一（interleave）——不信任任何单路的绝对分数（各索引分数量纲不同），
// 只信任路内相对序。最终截断 topK。
func MergeInterleaveByScore(_ string, results [][]Document, topK int) []Document {
	for _, docs := range results {
		SortByScore(docs)
	}
	var merged []Document
	for round := 0; ; round++ {
		took := false
		for _, docs := range results {
			if round < len(docs) {
				merged = append(merged, docs[round])
				took = true
				if topK > 0 && len(merged) >= topK {
					return merged[:topK]
				}
			}
		}
		if !took {
			return merged
		}
	}
}

// MergeRRF 返回基于倒数排名融合（Reciprocal Rank Fusion）的多路合并策略。
// 对每路结果按分数降序排名后，累加 score += 1 / (k + rank)（rank 从 1 起）；
// 相同文档按去重键合并（优先级：Metadata["id"] → source:chunk_index → 内容哈希），
// 最终按 RRF 总分降序截断至 topK。k <= 0 时取经典默认值 60。
func MergeRRF(k float64) func(query string, results [][]Document, topK int) []Document {
	if k <= 0 {
		k = 60
	}
	return func(_ string, results [][]Document, topK int) []Document {
		type entry struct {
			doc   Document
			score float64
			order int
		}
		byKey := make(map[string]*entry)
		seq := 0
		for _, list := range results {
			ranked := make([]Document, len(list))
			copy(ranked, list)
			SortByScore(ranked)
			seenInList := make(map[string]bool, len(ranked))
			rank := 0
			for _, doc := range ranked {
				key := documentDedupKey(doc)
				if seenInList[key] {
					continue
				}
				seenInList[key] = true
				rank++
				rrf := 1.0 / (k + float64(rank))
				if existing, ok := byKey[key]; ok {
					existing.score += rrf
				} else {
					byKey[key] = &entry{doc: doc, score: rrf, order: seq}
					seq++
				}
			}
		}

		items := make([]*entry, 0, len(byKey))
		for _, e := range byKey {
			items = append(items, e)
		}
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].score != items[j].score {
				return items[i].score > items[j].score
			}
			return items[i].order < items[j].order
		})

		limit := len(items)
		if topK > 0 && topK < limit {
			limit = topK
		}
		out := make([]Document, limit)
		for i := 0; i < limit; i++ {
			out[i] = items[i].doc.WithScore(items[i].score)
		}
		return out
	}
}

func documentDedupKey(doc Document) string {
	if doc.Metadata != nil {
		if id, ok := doc.Metadata["id"]; ok && id != nil {
			if s := fmt.Sprint(id); s != "" {
				return "id:" + s
			}
		}
		if src := doc.Source(); src != "" {
			if idx, ok := doc.Metadata["chunk_index"]; ok && idx != nil {
				return fmt.Sprintf("src:%s#%v", src, idx)
			}
		}
	}
	sum := sha256.Sum256([]byte(doc.Content))
	return "sha256:" + hex.EncodeToString(sum[:16])
}
