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
	"time"

	einoretriever "github.com/cloudwego/eino/components/retriever"
	"github.com/cloudwego/eino/schema"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/embedding"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/model/enum"
	"github.com/twbworld/agent/service/common"
	"golang.org/x/sync/errgroup"
)

const (
	defaultVectorTopK              = 5
	defaultVectorMinSimilarity     = 0.6
	defaultVectorRewriteMinSim     = 0.45
	defaultVectorDirectThreshold   = 0.85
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

type vectorSearchConfig struct {
	topK              int64
	minSimilarity     float32
	directThreshold   float32
	rewriteMinSim     float32
	embTimeoutSec     int64
	multiQueryEnabled bool
	maxQueries        int
	rewriteTimeoutSec int64
}

type VectorService interface {
	// 在向量数据库中搜索与查询最相似的文档。
	Search(ctx context.Context, query string) ([]dao.SearchResult, error)
}

type vectorService struct {
	llmProvider   func() llm.Service
	rewriteRunner *llm.StructuredRunner[queryRewriteResult]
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
		return nil, ctx.Err()
	}

	cfg := readVectorSearchConfig(global.Config())
	llmSvc := s.llmProvider()
	useMultiQuery := cfg.multiQueryEnabled &&
		cfg.maxQueries > 1 &&
		cfg.rewriteTimeoutSec > 0 &&
		cfg.rewriteMinSim < cfg.directThreshold &&
		s.canRewrite(llmSvc)

	// 严格控制两阶段总超时预算：向量检索预算 +（可触发改写时的）改写预算
	totalCtx := ctx
	if cfg.embTimeoutSec > 0 {
		totalBudgetSec := cfg.embTimeoutSec
		if useMultiQuery {
			totalBudgetSec += cfg.rewriteTimeoutSec
		}
		var cancelTotal context.CancelFunc
		totalCtx, cancelTotal = context.WithTimeout(ctx, time.Duration(totalBudgetSec)*time.Second)
		defer cancelTotal()
	}

	// 一阶段：启用多查询时采用更宽松的探测下限，捕获处于临界区间、可被改写救回的候选
	probeThreshold := cfg.minSimilarity
	if useMultiQuery {
		probeThreshold = min(cfg.minSimilarity, cfg.rewriteMinSim)
	}

	stage1Ctx := totalCtx
	var cancelStage1 context.CancelFunc
	if cfg.embTimeoutSec > 0 {
		stage1Ctx, cancelStage1 = context.WithTimeout(totalCtx, time.Duration(cfg.embTimeoutSec)*time.Second)
	}
	stage1Docs, err := s.retrieveDocs(stage1Ctx, trimmedQuery, cfg.topK, probeThreshold)
	if cancelStage1 != nil {
		cancelStage1()
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, cmp.Or(ctx.Err(), err)
		}
		if errors.Is(err, embedding.ErrEmbeddingDown) {
			return nil, fmt.Errorf("为查询文本创建向量失败: %w", err)
		}
		return nil, err
	}

	// 分流判断：
	// 1. 未启用改写 / 无命中 / 极低分(< rewriteMinSim)：跳过 LLM 扩写，按参考阈值过滤后直接返回
	// 2. 高分命中(>= directThreshold)：跳过 LLM 扩写直接返回一阶段结果
	// 3. 中间模糊区间[rewriteMinSim, directThreshold)：进入二阶段改写与增量检索
	top1Sim := maxDocScore(stage1Docs)
	if !useMultiQuery || len(stage1Docs) == 0 || top1Sim < cfg.rewriteMinSim {
		return parseFilteredDocs(stage1Docs, cfg.minSimilarity)
	}
	if top1Sim >= cfg.directThreshold {
		return parseFilteredDocs(stage1Docs, min(cfg.minSimilarity, cfg.directThreshold))
	}

	if global.Log != nil {
		global.Log.Debugf("向量检索一阶段 top1=%.4f 落入模糊区间 [%.2f, %.2f)，触发多查询改写", top1Sim, cfg.rewriteMinSim, cfg.directThreshold)
	}

	// 二阶段 1) 轻量 LLM 改写（独立超时，失败或超时平滑降级为一阶段结果）
	rwQueries, err := s.rewriteQueries(totalCtx, ctx, llmSvc, trimmedQuery, cfg.maxQueries-1, cfg.rewriteTimeoutSec)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, cmp.Or(ctx.Err(), err)
		}
		if global.Log != nil {
			global.Log.Warnf("多查询改写异常，降级返回一阶段检索结果: %v", err)
		}
		return parseFilteredDocs(stage1Docs, cfg.minSimilarity)
	}
	if len(rwQueries) == 0 {
		return parseFilteredDocs(stage1Docs, cfg.minSimilarity)
	}

	// 二阶段 2) 仅对新增改写问法并发向量检索，避免重复向量化与检索原始 query
	stage2Ctx := totalCtx
	var cancelStage2 context.CancelFunc
	if cfg.embTimeoutSec > 0 {
		stage2Ctx, cancelStage2 = context.WithTimeout(totalCtx, time.Duration(cfg.embTimeoutSec)*time.Second)
	}

	stage2Results := make([][]*schema.Document, len(rwQueries))
	eg, egCtx := errgroup.WithContext(stage2Ctx)
	for i, q := range rwQueries {
		eg.Go(func() error {
			docs, retErr := s.retrieveDocs(egCtx, q, cfg.topK, cfg.minSimilarity)
			if retErr != nil {
				if errors.Is(retErr, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
					return cmp.Or(ctx.Err(), retErr)
				}
				// 单路改写检索超时或异常不阻断其他路与一阶段结果降级
				if global.Log != nil {
					global.Log.Warnf("二阶段改写查询 %q 检索失败，忽略该路结果: %v", q, retErr)
				}
				return nil
			}
			stage2Results[i] = docs
			return nil
		})
	}
	waitErr := eg.Wait()
	if cancelStage2 != nil {
		cancelStage2()
	}
	if waitErr != nil {
		return nil, waitErr
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}

	docLists := make([][]*schema.Document, 0, 1+len(stage2Results))
	docLists = append(docLists, stage1Docs)
	hasStage2Docs := false
	for _, docs := range stage2Results {
		if len(docs) > 0 {
			docLists = append(docLists, docs)
			hasStage2Docs = true
		}
	}
	if !hasStage2Docs {
		return parseFilteredDocs(stage1Docs, cfg.minSimilarity)
	}

	// 单次融合一阶段与二阶段结果，保持原始余弦分数语义并按参考阈值过滤
	fusedDocs := fuseMultiQueryDocs(docLists, cfg.topK, cfg.minSimilarity)
	return parseFilteredDocs(fusedDocs, cfg.minSimilarity)
}

func (s *vectorService) retrieveDocs(ctx context.Context, query string, topK int64, scoreThreshold float32) ([]*schema.Document, error) {
	ret, err := dao.App.VectorDB.Retriever(ctx, topK, scoreThreshold)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("初始化向量检索器失败: %w", err)
	}
	if topK <= 0 {
		topK = 1
	}
	if scoreThreshold <= 0 {
		scoreThreshold = 0.1
	}
	return ret.Retrieve(
		ctx,
		query,
		einoretriever.WithTopK(int(topK)),
		einoretriever.WithScoreThreshold(float64(scoreThreshold)),
	)
}

func (s *vectorService) canRewrite(llmSvc llm.Service) bool {
	if llmSvc == nil {
		return false
	}
	_, err := llmSvc.ChatModel(enum.LLMRoleTriage)
	return err == nil
}

// rewriteQueries 使用轻量 LLM 改写查询；仅返回去重后的新增改写问法，任何超时或异常均平滑降级
func (s *vectorService) rewriteQueries(totalCtx, parentCtx context.Context, llmSvc llm.Service, trimmed string, maxRewrite int, timeoutSec int64) ([]string, error) {
	if trimmed == "" || llmSvc == nil || maxRewrite <= 0 || timeoutSec <= 0 {
		return nil, nil
	}
	if errors.Is(parentCtx.Err(), context.Canceled) {
		return nil, parentCtx.Err()
	}

	rewriteCtx, cancel := context.WithTimeout(totalCtx, time.Duration(timeoutSec)*time.Second)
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
		if errors.Is(err, context.Canceled) || errors.Is(parentCtx.Err(), context.Canceled) {
			return nil, cmp.Or(parentCtx.Err(), err)
		}
		if global.Log != nil {
			global.Log.Warnf("多查询改写失败或超时，降级返回一阶段检索结果: %v", err)
		}
		return nil, nil
	}

	// 一阶段已完成原始 query 检索，预置 seen 排除原句，仅保留新增改写问法
	queries := make([]string, 0, maxRewrite)
	seen := make(map[string]struct{}, maxRewrite+1)
	seen[trimmed] = struct{}{}

	for _, candidate := range res.Queries {
		if len(queries) >= maxRewrite {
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

// fuseMultiQueryDocs 融合一阶段与二阶段多路召回结果：
// 使用加权 RRF + 最大余弦相似度决定排序，但写回 doc.Score() 时严格保持原始余弦相似度 [0, 1] 语义，
// 确保上游高相似度直出阈值与低阈值过滤逻辑不受量纲污染。
func fuseMultiQueryDocs(docLists [][]*schema.Document, topK int64, minSimilarity float32) []*schema.Document {
	if len(docLists) == 0 {
		return nil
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
		// 单路内同一 FAQ（按 source_id 归并）只取最高排名，防止多变体重复累加 RRF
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
		return nil
	}

	maxPossibleRRF := float64(len(docLists)) / (rrfK + 1.0)
	entries := make([]*fusedEntry, 0, len(agg))
	for _, entry := range agg {
		// 过滤全路均未达到最终参考阈值的探测文档，避免挤占 TopK 名额
		if minSimilarity > 0 && float32(entry.maxScore) < minSimilarity {
			continue
		}
		rrfNorm := entry.rrfScore / maxPossibleRRF
		entry.rankScore = fusionCosineWeight*entry.maxScore + fusionRRFWeight*rrfNorm
		entries = append(entries, entry)
	}

	if len(entries) == 0 {
		return nil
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
	return result
}

func parseFilteredDocs(docs []*schema.Document, minSimilarity float32) ([]dao.SearchResult, error) {
	if len(docs) == 0 {
		return nil, nil
	}
	if minSimilarity > 0 {
		filtered := make([]*schema.Document, 0, len(docs))
		for _, d := range docs {
			if d != nil && float32(d.Score()) >= minSimilarity {
				filtered = append(filtered, d)
			}
		}
		docs = filtered
	}
	if len(docs) == 0 {
		return nil, nil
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

func maxDocScore(docs []*schema.Document) float32 {
	var maxScore float32
	for _, d := range docs {
		if d != nil && float32(d.Score()) > maxScore {
			maxScore = float32(d.Score())
		}
	}
	return maxScore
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

func readVectorSearchConfig(cfg *config.Config) vectorSearchConfig {
	res := vectorSearchConfig{
		topK:              defaultVectorTopK,
		minSimilarity:     defaultVectorMinSimilarity,
		directThreshold:   defaultVectorDirectThreshold,
		rewriteMinSim:     defaultVectorRewriteMinSim,
		multiQueryEnabled: true,
		maxQueries:        defaultVectorMaxQueries,
		rewriteTimeoutSec: defaultVectorRewriteTimeoutSec,
	}
	if cfg == nil {
		return res
	}
	if cfg.Ai.VectorSearchTopK > 0 {
		res.topK = cfg.Ai.VectorSearchTopK
	}
	if cfg.Ai.VectorSearchMinSimilarity > 0 {
		res.minSimilarity = cfg.Ai.VectorSearchMinSimilarity
	}
	if cfg.Ai.VectorSimilarityThreshold > 0 {
		res.directThreshold = cfg.Ai.VectorSimilarityThreshold
	}
	if cfg.Ai.VectorRewriteMinSimilarity > 0 {
		res.rewriteMinSim = cfg.Ai.VectorRewriteMinSimilarity
	}
	if cfg.LLMEmbedding.Timeout > 0 {
		res.embTimeoutSec = cfg.LLMEmbedding.Timeout
	}
	if cfg.Ai.VectorMultiQueryEnabled != nil {
		res.multiQueryEnabled = *cfg.Ai.VectorMultiQueryEnabled
	}
	if cfg.Ai.VectorMultiQueryMaxQueries != nil {
		res.maxQueries = *cfg.Ai.VectorMultiQueryMaxQueries
	}
	if cfg.Ai.VectorRewriteTimeout != nil {
		res.rewriteTimeoutSec = *cfg.Ai.VectorRewriteTimeout
	}
	return res
}
