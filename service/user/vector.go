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
	defaultVectorTopK              = 5    // 默认每次向量检索返回条数
	defaultVectorMinSimilarity     = 0.6  // 传给大模型当参考资料的最低相似度
	defaultVectorRewriteMinSim     = 0.45 // 触发“问题改写”的最低相似度门槛
	defaultVectorDirectThreshold   = 0.85 // 跳过大模型、直接回复的相似度门槛
	defaultVectorMaxQueries        = 3    // 多查询总数上限（含原始问题本身）
	defaultVectorRewriteTimeoutSec = 3    // 问题改写阶段的超时时间（秒）
	rrfK                           = 60.0 // RRF 融合排序平滑常数，减弱排名靠后条目的权重衰减过快
	fusionCosineWeight             = 0.85 // 融合排序权重：原始余弦相似度占 85%
	fusionRRFWeight                = 0.15 // 融合排序权重：多路召回命中排名分占 15%
)

// 约束轻量模型按固定 JSON 格式返回改写后的问题列表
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
	// Search 在向量数据库中搜索与用户问题最相似的知识库条目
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
		// 改写链路复用分诊(triage)轻量模型；为了不拖慢检索耗时，不重试(0次)
		rewriteRunner: llm.NewStructuredRunner(
			enum.LLMRoleTriage,
			parser,
			llm.WithStructuredRetries[queryRewriteResult](0),
			llm.WithStructuredLogger[queryRewriteResult](global.Log),
		),
	}
}

// Search 采用“两阶段自适应检索”：
// 1. 先用用户原话直接检索；高分直接用，极低分直接跳过改写。
// 2. 只有最高分落在模糊区间 [rewriteMinSim, directThreshold) 时，才调用小模型改写问题并并发二次检索。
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
	// 仅在配置开启、改写上限>1、区间合理且分诊模型可用时，才允许进入二阶段改写
	useMultiQuery := cfg.multiQueryEnabled &&
		cfg.maxQueries > 1 &&
		cfg.rewriteTimeoutSec > 0 &&
		cfg.rewriteMinSim < cfg.directThreshold &&
		s.canRewrite(llmSvc)

	// 统一约束一二阶段的总超时预算，避免串联步骤无限拉长等待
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

	// 一阶段探测阈值：如果开启了多查询改写，用更低的阈值把处于临界区间的候选先捞出来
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

	// 根据一阶段最高分决定是否触发二阶段改写：
	// - 未查到结果或低于 rewriteMinSim：多半是订单查询等需要调工具的问题，不改写
	// - 达到或超过 directThreshold：已经高置信命中，不需要多此一举改写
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

	// 二阶段第 1 步：用小模型生成最多 maxQueries-1 个标准问法（失败或超时则直接退回一阶段结果）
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

	// 二阶段第 2 步：对新增的改写问法并发检索（原始问题一阶段已查过，不重复查）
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
				// 单条改写检索失败只忽略这一路，不影响其他路和一阶段结果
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

	// 汇总一阶段和二阶段所有命中的文档列表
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

	// 合并去重并重排后，按最终最低相似度过滤输出
	fusedDocs := fuseMultiQueryDocs(docLists, cfg.topK, cfg.minSimilarity)
	return parseFilteredDocs(fusedDocs, cfg.minSimilarity)
}

// retrieveDocs 调用底层向量检索器执行单次语义检索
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

// rewriteQueries 调用轻量模型改写用户问法，返回去重后的新增问法列表（不包含原句）
func (s *vectorService) rewriteQueries(totalCtx, parentCtx context.Context, llmSvc llm.Service, trimmed string, maxRewrite int, timeoutSec int64) ([]string, error) {
	if trimmed == "" || llmSvc == nil || maxRewrite <= 0 || timeoutSec <= 0 {
		return nil, nil
	}
	if errors.Is(parentCtx.Err(), context.Canceled) {
		return nil, parentCtx.Err()
	}

	rewriteCtx, cancel := context.WithTimeout(totalCtx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	// 固定系统提示词放前面，变化的用户原句放最后，便于复用模型端前缀缓存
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

	// 预先放入原始问题，过滤掉空串、重复句和与原句完全相同的结果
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

// fuseMultiQueryDocs 合并一、二阶段多路检索结果：
// 1. 按 source_id 把同一条知识库问答归并，记录它在各路中的最高余弦分和累计 RRF 排名分。
// 2. 用“余弦相似度 + RRF”决定最终排名顺序。
// 3. 写回 doc.Score() 时保留原始余弦相似度 [0, 1]，避免破坏外部 0.85 直接回复等阈值的判断标准。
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
		// 同一条知识库条目在单次查询里可能因多个问法同时命中，只取最靠前的一次计入 RRF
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

	// 计算 RRF 理论最大值用于归一化到 [0, 1]，使其能和余弦分数按权重相加
	maxPossibleRRF := float64(len(docLists)) / (rrfK + 1.0)
	entries := make([]*fusedEntry, 0, len(agg))
	for _, entry := range agg {
		// 剔除各路最高分仍未达到参考下限的探测结果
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

// parseFilteredDocs 过滤掉低于阈值的结果，并转换为业务层的 SearchResult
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

// canonicalDocKey 生成文档去重键，优先用 Chatwoot 预设回复 ID(source_id)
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
