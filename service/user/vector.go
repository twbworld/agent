package user

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	einoretriever "github.com/cloudwego/eino/components/retriever"
	"github.com/cloudwego/eino/flow/retriever/multiquery"
	"github.com/cloudwego/eino/schema"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/embedding"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/model/enum"
	"github.com/twbworld/agent/service/common"
)

const (
	defaultVectorTopK              = 5
	defaultVectorMinSimilarity     = 0.6
	defaultVectorMaxQueries        = 3
	defaultVectorRewriteTimeoutSec = 3
	rrfK                           = 60.0
	fusionCosineWeight             = 0.85
	fusionRRFWeight                = 0.15
)

const queryRewriteJSONSchema = `{"type":"object","properties":{"queries":{"type":"array","items":{"type":"string"},"description":"改写后的标准检索问法列表"}},"required":["queries"],"additionalProperties":false}`

type queryRewriteResult struct {
	Queries []string `json:"queries"`
}

type VectorService interface {
	// 在向量数据库中搜索与查询最相似的文档。
	Search(ctx context.Context, query string) ([]dao.SearchResult, error)
}

type vectorService struct {
	llmProvider   func() llm.Service
	rewriteRunner *llm.StructuredRunner[queryRewriteResult]

	mqMu         sync.RWMutex
	mqMaxQueries int
	mqRetriever  einoretriever.Retriever
}

func NewVectorService(_ common.AlertService) VectorService {
	parser := schema.NewMessageJSONParser[queryRewriteResult](&schema.MessageJSONParseConfig{
		ParseFrom: schema.MessageParseFromContent,
	})
	return &vectorService{
		llmProvider: func() llm.Service { return global.LLMService },
		rewriteRunner: llm.NewStructuredRunner[queryRewriteResult](
			enum.LLMRoleTriage,
			parser,
			llm.WithStructuredRetries[queryRewriteResult](0), // 检索改写对延迟敏感，失败直接走 Failover 或降级
			llm.WithStructuredLogger[queryRewriteResult](global.Log),
		),
	}
}

func (s *vectorService) Search(ctx context.Context, query string) ([]dao.SearchResult, error) {
	if global.VectorDB == nil || global.EmbeddingService == nil {
		return nil, nil
	}
	trimmedQuery := strings.TrimSpace(query)
	if trimmedQuery == "" {
		return nil, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, nil
	}

	topK, minSimilarity, embTimeoutSec, multiQueryEnabled, maxQueries, rewriteTimeoutSec := readVectorSearchConfig(global.Config())

	// 仅当开关开启、配额 > 1 且轻量 LLM 可用时启用 MultiQuery
	llmSvc := s.llmProvider()
	useMultiQuery := multiQueryEnabled && maxQueries > 1 && rewriteTimeoutSec > 0 && s.canRewrite(llmSvc)
	if !useMultiQuery {
		return s.searchSingle(ctx, trimmedQuery, topK, minSimilarity, embTimeoutSec)
	}

	// 总预算 = 改写预算 + 向量检索预算，确保改写超时降级后仍为原始 query 留足向量化与 Qdrant 耗时
	searchCtx := ctx
	if embTimeoutSec > 0 {
		var cancel context.CancelFunc
		searchCtx, cancel = context.WithTimeout(ctx, time.Duration(embTimeoutSec+rewriteTimeoutSec)*time.Second)
		defer cancel()
	}

	mqRetriever, err := s.getMultiQueryRetriever(maxQueries)
	if err != nil {
		if global.Log != nil {
			global.Log.Warnf("构建 MultiQuery 检索器失败，降级单句检索: %v", err)
		}
		return s.searchSingle(ctx, trimmedQuery, topK, minSimilarity, embTimeoutSec)
	}

	docs, err := mqRetriever.Retrieve(searchCtx, trimmedQuery)
	if err != nil {
		if errors.Is(err, embedding.ErrEmbeddingDown) {
			return nil, fmt.Errorf("为查询文本创建向量失败: %w", err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, cmp.Or(ctx.Err(), err)
		}
		// 个别子查询非中断类异常时，若预算尚余则回退单句检索兜底
		if searchCtx.Err() == nil {
			if global.Log != nil {
				global.Log.Warnf("MultiQuery 检索异常，回退原始 query 检索: %v", err)
			}
			return s.searchSingle(searchCtx, trimmedQuery, topK, minSimilarity, embTimeoutSec)
		}
		return nil, err
	}

	results, err := dao.App.VectorDB.ParseDocuments(docs)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return results, nil
}

func (s *vectorService) searchSingle(ctx context.Context, query string, topK int64, minSimilarity float32, timeoutSec int64) ([]dao.SearchResult, error) {
	searchCtx := ctx
	if timeoutSec > 0 {
		var cancel context.CancelFunc
		searchCtx, cancel = context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
		defer cancel()
	}

	results, err := dao.App.VectorDB.Search(searchCtx, query, topK, minSimilarity)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, cmp.Or(ctx.Err(), err)
		}
		if errors.Is(err, embedding.ErrEmbeddingDown) {
			return nil, fmt.Errorf("为查询文本创建向量失败: %w", err)
		}
		return nil, err
	}
	return results, nil
}

func (s *vectorService) canRewrite(llmSvc llm.Service) bool {
	if llmSvc == nil {
		return false
	}
	_, err := llmSvc.ChatModel(enum.LLMRoleTriage)
	return err == nil
}

func (s *vectorService) getMultiQueryRetriever(maxQueries int) (einoretriever.Retriever, error) {
	s.mqMu.RLock()
	if s.mqRetriever != nil && s.mqMaxQueries == maxQueries {
		ret := s.mqRetriever
		s.mqMu.RUnlock()
		return ret, nil
	}
	s.mqMu.RUnlock()

	s.mqMu.Lock()
	defer s.mqMu.Unlock()
	if s.mqRetriever != nil && s.mqMaxQueries == maxQueries {
		return s.mqRetriever, nil
	}

	ret, err := multiquery.NewRetriever(context.Background(), &multiquery.Config{
		RewriteHandler: s.rewriteQueries,
		MaxQueriesNum:  maxQueries,
		OrigRetriever:  &dynamicVectorRetriever{},
		FusionFunc:     fuseMultiQueryDocs,
	})
	if err != nil {
		return nil, err
	}
	s.mqRetriever = ret
	s.mqMaxQueries = maxQueries
	return ret, nil
}

// rewriteQueries 使用轻量 LLM 改写查询；任何超时或异常均平滑降级为仅原始 query
func (s *vectorService) rewriteQueries(ctx context.Context, query string) ([]string, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}

	_, _, _, _, maxQueries, rewriteTimeoutSec := readVectorSearchConfig(global.Config())
	llmSvc := s.llmProvider()
	if llmSvc == nil || maxQueries <= 1 || rewriteTimeoutSec <= 0 {
		return []string{trimmed}, nil
	}

	rewriteCtx, cancel := context.WithTimeout(ctx, time.Duration(rewriteTimeoutSec)*time.Second)
	defer cancel()

	// 静态 System Prompt 在前以最大化 KV Cache 命中率，高频变化的原始问题置尾
	messages := []*schema.Message{
		schema.SystemMessage(string(enum.PromptQueryRewrite)),
		schema.UserMessage(trimmed),
	}

	res, err := s.rewriteRunner.Run(
		rewriteCtx,
		llmSvc,
		messages,
		llm.WithDisableThinking(),
		llm.WithStructuredOutput(enum.SchemaNameRewriteQueries, queryRewriteJSONSchema, true),
	)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, ctx.Err()
		}
		if global.Log != nil {
			global.Log.Warnf("多查询改写失败或超时，降级使用原始 query 检索: %v", err)
		}
		return []string{trimmed}, nil
	}

	// 始终保留原始 query 作为首路检索，其余改写结果去重截断
	queries := make([]string, 0, maxQueries)
	seen := make(map[string]struct{}, maxQueries)
	queries = append(queries, trimmed)
	seen[trimmed] = struct{}{}

	for _, candidate := range res.Queries {
		if len(queries) >= maxQueries {
			break
		}
		q := strings.TrimSpace(candidate)
		if q == "" {
			continue
		}
		if _, ok := seen[q]; ok {
			continue
		}
		seen[q] = struct{}{}
		queries = append(queries, q)
	}
	return queries, nil
}

// dynamicVectorRetriever 适配 Eino retriever.Retriever，运行时动态读取最新配置与热重载后端实例
type dynamicVectorRetriever struct{}

func (r *dynamicVectorRetriever) GetType() string {
	return "VectorDB"
}

func (r *dynamicVectorRetriever) IsCallbacksEnabled() bool {
	// 回调由底层 qdrantRetriever 统一上报，避免重复统计
	return true
}

func (r *dynamicVectorRetriever) Retrieve(ctx context.Context, query string, opts ...einoretriever.Option) ([]*schema.Document, error) {
	topK, minSimilarity, _, _, _, _ := readVectorSearchConfig(global.Config())
	ret, err := dao.App.VectorDB.Retriever(ctx, topK, minSimilarity)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return ret.Retrieve(ctx, query, opts...)
}

// fuseMultiQueryDocs 融合多路子查询召回结果：
// 使用加权 RRF + 最大余弦相似度决定排序，但写回 doc.Score() 时严格保持原始余弦相似度 [0, 1] 语义，
// 确保上游高相似度直出阈值与低阈值过滤逻辑不受量纲污染。
func fuseMultiQueryDocs(_ context.Context, docLists [][]*schema.Document) ([]*schema.Document, error) {
	if len(docLists) == 0 {
		return nil, nil
	}

	type fusedEntry struct {
		key       string
		doc       *schema.Document
		maxScore  float64
		rrfScore  float64
		rankScore float64
	}

	agg := make(map[string]*fusedEntry, len(docLists)*4)
	for _, list := range docLists {
		if len(list) == 0 {
			continue
		}
		// 单个子查询内同一 FAQ（按 source_id 归并）只取最高排名，防止多变体重复累加 RRF
		seenInList := make(map[string]struct{}, len(list))
		for rank, d := range list {
			if d == nil {
				continue
			}
			key := canonicalDocKey(d)
			if _, seen := seenInList[key]; seen {
				continue
			}
			seenInList[key] = struct{}{}

			score := d.Score()
			rrfContrib := 1.0 / (rrfK + float64(rank+1))

			entry, ok := agg[key]
			if !ok {
				agg[key] = &fusedEntry{
					key:      key,
					doc:      d,
					maxScore: score,
					rrfScore: rrfContrib,
				}
				continue
			}
			entry.rrfScore += rrfContrib
			if score > entry.maxScore {
				entry.maxScore = score
				entry.doc = d
			}
		}
	}

	if len(agg) == 0 {
		return nil, nil
	}

	maxPossibleRRF := float64(len(docLists)) / (rrfK + 1.0)
	entries := make([]*fusedEntry, 0, len(agg))
	for _, entry := range agg {
		rrfNorm := entry.rrfScore / maxPossibleRRF
		entry.rankScore = fusionCosineWeight*entry.maxScore + fusionRRFWeight*rrfNorm
		entries = append(entries, entry)
	}

	slices.SortFunc(entries, func(a, b *fusedEntry) int {
		if c := cmp.Compare(b.rankScore, a.rankScore); c != 0 {
			return c
		}
		if c := cmp.Compare(b.maxScore, a.maxScore); c != 0 {
			return c
		}
		return cmp.Compare(a.key, b.key)
	})

	topK, _, _, _, _, _ := readVectorSearchConfig(global.Config())
	if limit := int(topK); limit > 0 && len(entries) > limit {
		entries = entries[:limit]
	}

	result := make([]*schema.Document, 0, len(entries))
	for _, entry := range entries {
		docCopy := *entry.doc
		docCopy.MetaData = maps.Clone(entry.doc.MetaData)
		docCopy.WithScore(entry.maxScore)
		result = append(result, &docCopy)
	}
	return result, nil
}

func canonicalDocKey(doc *schema.Document) string {
	if sid := dao.ExtractSourceID(doc.MetaData); sid > 0 {
		return "src:" + strconv.FormatInt(sid, 10)
	}
	if doc.ID != "" {
		return "id:" + doc.ID
	}
	return "content:" + doc.Content
}

func readVectorSearchConfig(cfg *config.Config) (topK int64, minSim float32, embTimeoutSec int64, multiEnabled bool, maxQueries int, rewriteTimeoutSec int64) {
	topK = defaultVectorTopK
	minSim = defaultVectorMinSimilarity
	multiEnabled = true
	maxQueries = defaultVectorMaxQueries
	rewriteTimeoutSec = defaultVectorRewriteTimeoutSec

	if cfg == nil {
		return
	}
	if cfg.Ai.VectorSearchTopK > 0 {
		topK = cfg.Ai.VectorSearchTopK
	}
	if cfg.Ai.VectorSearchMinSimilarity > 0 {
		minSim = cfg.Ai.VectorSearchMinSimilarity
	}
	if cfg.LLMEmbedding.Timeout > 0 {
		embTimeoutSec = cfg.LLMEmbedding.Timeout
	}
	if cfg.Ai.VectorMultiQueryEnabled != nil {
		multiEnabled = *cfg.Ai.VectorMultiQueryEnabled
	}
	if cfg.Ai.VectorMultiQueryMaxQueries != nil {
		maxQueries = *cfg.Ai.VectorMultiQueryMaxQueries
	}
	if cfg.Ai.VectorRewriteTimeout != nil {
		rewriteTimeoutSec = *cfg.Ai.VectorRewriteTimeout
	}
	return
}
