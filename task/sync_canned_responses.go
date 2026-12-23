package task

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/document"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/internal/redis"
	"github.com/twbworld/agent/model/enum"
)

const MaxShortCodeLength = 255

const (
	nodeIndexingBuildDocs     = "build_docs"
	nodeIndexingTransformDocs = "transform_docs"
	nodeIndexingSkip          = "skip_index"
	nodeIndexingVectorStore   = "vector_indexer"

	nodeSyncClassify   = "classify_rules"
	nodeSyncVector     = "sync_vector"
	nodeSyncExact      = "sync_exact"
	nodeSyncPrune      = "sync_prune"
	nodeSyncFinalize   = "finalize_sync"
	outputKeySyncVec   = "vector"
	outputKeySyncExact = "exact"
	outputKeySyncPrune = "prune"
)

type syncMode uint8

const (
	syncModeIncremental syncMode = iota
	syncModeFull
)

type knowledgeSyncInput struct {
	Mode         syncMode
	Responses    []chatwoot.CannedResponse
	LastSyncTime time.Time
	Manager      *Manager
}

type knowledgeSyncState struct {
	Input           knowledgeSyncInput
	SemanticToIndex []chatwoot.CannedResponse
	ExactRules      []chatwoot.CannedResponse
	AllSemanticIDs  []string
	LatestSyncTime  time.Time
}

type vectorSyncResult struct {
	IDs []string
	Err error
}

type knowledgeSyncOutput struct {
	IndexedIDs     []string
	ExactCount     int
	PrunedCount    int
	LatestSyncTime time.Time
	VectorErr      error
}

var (
	vectorIndexingGraphOnce = sync.OnceValues(buildVectorIndexingGraph)
	knowledgeSyncGraphOnce  = sync.OnceValues(buildKnowledgeSyncGraph)
)

// faqDocumentTransformer 实现 Eino document.Transformer，对 FAQ 文档进行空白清洗与元数据标准化
type faqDocumentTransformer struct{}

func (t *faqDocumentTransformer) GetType() string { return "FAQNormalizer" }

func (t *faqDocumentTransformer) Transform(_ context.Context, src []*schema.Document, _ ...document.TransformerOption) ([]*schema.Document, error) {
	if len(src) == 0 {
		return nil, nil
	}

	docs := make([]*schema.Document, 0, len(src))
	for _, doc := range src {
		if doc == nil {
			continue
		}
		question := strings.TrimSpace(doc.Content)
		if question == "" {
			continue
		}
		answer, _ := doc.MetaData[dao.VectorMetadataKeyAnswer].(string)
		if strings.TrimSpace(answer) == "" {
			continue
		}

		meta := make(map[string]any, len(doc.MetaData)+1)
		maps.Copy(meta, doc.MetaData)
		meta[dao.VectorMetadataKeyQuestion] = question

		docs = append(docs, &schema.Document{
			ID:       doc.ID,
			Content:  question,
			MetaData: meta,
		})
	}
	return docs, nil
}

// buildVectorIndexingGraph 构建标准 Eino 文档转换与向量入库管线
func buildVectorIndexingGraph() (compose.Runnable[[]chatwoot.CannedResponse, []string], error) {
	g := compose.NewGraph[[]chatwoot.CannedResponse, []string]()

	if err := g.AddLambdaNode(nodeIndexingBuildDocs, compose.InvokableLambda(func(_ context.Context, rules []chatwoot.CannedResponse) ([]*schema.Document, error) {
		return buildVectorDocs(rules), nil
	})); err != nil {
		return nil, err
	}

	if err := g.AddDocumentTransformerNode(nodeIndexingTransformDocs, &faqDocumentTransformer{}); err != nil {
		return nil, err
	}

	if err := g.AddLambdaNode(nodeIndexingSkip, compose.InvokableLambda(func(_ context.Context, _ []*schema.Document) ([]string, error) {
		return nil, nil
	})); err != nil {
		return nil, err
	}

	if err := g.AddIndexerNode(nodeIndexingVectorStore, dao.NewVectorIndexer()); err != nil {
		return nil, err
	}

	if err := g.AddEdge(compose.START, nodeIndexingBuildDocs); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeIndexingBuildDocs, nodeIndexingTransformDocs); err != nil {
		return nil, err
	}
	if err := g.AddBranch(nodeIndexingTransformDocs, compose.NewGraphBranch(
		func(_ context.Context, docs []*schema.Document) (string, error) {
			if len(docs) == 0 || global.VectorDB == nil || global.EmbeddingService == nil {
				return nodeIndexingSkip, nil
			}
			return nodeIndexingVectorStore, nil
		},
		map[string]bool{
			nodeIndexingSkip:        true,
			nodeIndexingVectorStore: true,
		},
	)); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeIndexingSkip, compose.END); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeIndexingVectorStore, compose.END); err != nil {
		return nil, err
	}

	return g.Compile(
		context.Background(),
		compose.WithGraphName("knowledge_vector_indexing"),
	)
}

// buildKnowledgeSyncGraph 构建覆盖全量同步与实时增量更新的 Eino 编排图
func buildKnowledgeSyncGraph() (compose.Runnable[knowledgeSyncInput, knowledgeSyncOutput], error) {
	g := compose.NewGraph[knowledgeSyncInput, knowledgeSyncOutput](
		compose.WithGenLocalState(func(_ context.Context) *knowledgeSyncState {
			return &knowledgeSyncState{}
		}),
	)

	if err := g.AddLambdaNode(nodeSyncClassify, compose.InvokableLambda(runSyncClassifyNode)); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode(nodeSyncVector,
		compose.InvokableLambda(runSyncVectorNode),
		compose.WithOutputKey(outputKeySyncVec),
	); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode(nodeSyncExact,
		compose.InvokableLambda(runSyncExactNode),
		compose.WithOutputKey(outputKeySyncExact),
	); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode(nodeSyncPrune,
		compose.InvokableLambda(runSyncPruneNode),
		compose.WithOutputKey(outputKeySyncPrune),
	); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode(nodeSyncFinalize, compose.InvokableLambda(runSyncFinalizeNode)); err != nil {
		return nil, err
	}

	if err := g.AddEdge(compose.START, nodeSyncClassify); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeSyncClassify, nodeSyncVector); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeSyncClassify, nodeSyncExact); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeSyncClassify, nodeSyncPrune); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeSyncVector, nodeSyncFinalize); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeSyncExact, nodeSyncFinalize); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeSyncPrune, nodeSyncFinalize); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeSyncFinalize, compose.END); err != nil {
		return nil, err
	}

	return g.Compile(
		context.Background(),
		compose.WithGraphName("knowledge_sync_pipeline"),
		compose.WithNodeTriggerMode(compose.AllPredecessor),
	)
}

func runSyncClassifyNode(ctx context.Context, in knowledgeSyncInput) (struct{}, error) {
	latestSyncTime := in.LastSyncTime
	var (
		semanticToIndex []chatwoot.CannedResponse
		exactRules      []chatwoot.CannedResponse
		allSemanticIDs  []string
	)

	for _, resp := range in.Responses {
		isSemantic, exactRule := in.Manager.classifyResponse(resp)

		if in.Mode == syncModeFull {
			updatedAt, err := time.Parse(time.RFC3339Nano, resp.UpdatedAt)
			if err != nil {
				updatedAt, err = time.ParseInLocation(time.DateTime, resp.UpdatedAt, global.Tz)
			}
			if err != nil || updatedAt.IsZero() {
				updatedAt = time.Now().In(global.Tz)
			}
			if updatedAt.After(latestSyncTime) {
				latestSyncTime = updatedAt
			}
			if isSemantic {
				allSemanticIDs = append(allSemanticIDs, fmt.Sprintf("%s%d", dao.CannedResponseVectorIDPrefix, resp.Id))
				if updatedAt.After(in.LastSyncTime) {
					semanticToIndex = append(semanticToIndex, resp)
				}
			}
		} else if isSemantic {
			semanticToIndex = append(semanticToIndex, resp)
		}

		if exactRule != nil {
			exactRules = append(exactRules, *exactRule)
		}
	}

	if err := compose.ProcessState(ctx, func(_ context.Context, st *knowledgeSyncState) error {
		st.Input = in
		st.SemanticToIndex = semanticToIndex
		st.ExactRules = exactRules
		st.AllSemanticIDs = allSemanticIDs
		st.LatestSyncTime = latestSyncTime
		return nil
	}); err != nil {
		return struct{}{}, err
	}

	return struct{}{}, nil
}

func runSyncVectorNode(ctx context.Context, _ struct{}) (vectorSyncResult, error) {
	var (
		mode  syncMode
		rules []chatwoot.CannedResponse
	)
	if err := compose.ProcessState(ctx, func(_ context.Context, st *knowledgeSyncState) error {
		mode = st.Input.Mode
		rules = st.SemanticToIndex
		return nil
	}); err != nil {
		return vectorSyncResult{}, err
	}

	if len(rules) == 0 {
		return vectorSyncResult{}, nil
	}
	if global.VectorDB == nil || global.EmbeddingService == nil {
		if global.Log != nil {
			global.Log.Debugln("向量化或向量数据库服务未启用，跳过生成向量文档")
		}
		return vectorSyncResult{}, nil
	}

	if mode == syncModeFull && global.Log != nil {
		global.Log.Infof("检测到 %d 条新增/修改的语义规则，开始处理...", len(rules))
	}

	indexerRunnable, err := vectorIndexingGraphOnce()
	if err != nil {
		err = fmt.Errorf("初始化向量入库管线失败: %w", err)
		if mode == syncModeFull {
			if global.Log != nil {
				global.Log.Error(err.Error())
			}
			return vectorSyncResult{Err: err}, nil
		}
		return vectorSyncResult{}, err
	}

	ids, err := indexerRunnable.Invoke(ctx, rules)
	if err != nil {
		wrapped := fmt.Errorf("精准更新向量数据库失败: %w", err)
		if mode == syncModeFull {
			// 全量对账模式下记录语义入库异常但不中断精确匹配重建，待下次重试
			if global.Log != nil {
				global.Log.Errorf("处理增量规则失败: %v", wrapped)
			}
			return vectorSyncResult{Err: wrapped}, nil
		}
		return vectorSyncResult{}, wrapped
	}

	return vectorSyncResult{IDs: ids}, nil
}

func runSyncExactNode(ctx context.Context, _ struct{}) (int, error) {
	var (
		mode  syncMode
		mgr   *Manager
		rules []chatwoot.CannedResponse
	)
	if err := compose.ProcessState(ctx, func(_ context.Context, st *knowledgeSyncState) error {
		mode = st.Input.Mode
		mgr = st.Input.Manager
		rules = st.ExactRules
		return nil
	}); err != nil {
		return 0, err
	}

	if mode == syncModeFull {
		if err := mgr.syncExactMatchCache(ctx, rules); err != nil {
			return 0, err
		}
		return len(rules), nil
	}

	if len(rules) == 0 {
		return 0, nil
	}

	// 在实时更新场景下，直接HSet即可，无需先删除
	if global.RedisClient != nil {
		if _, err := dao.App.KeywordsDB.SaveKeywordsToRedis(ctx, rules); err != nil {
			return 0, fmt.Errorf("精准更新精确匹配规则到Redis失败: %w", err)
		}
	}
	mgr.updateInMemoryMap(rules)
	if global.Log != nil {
		global.Log.Debugf("成功精准更新 %d 条规则到精确匹配缓存", len(rules))
	}
	return len(rules), nil
}

func runSyncPruneNode(ctx context.Context, _ struct{}) (int, error) {
	var (
		mode           syncMode
		mgr            *Manager
		allSemanticIDs []string
	)
	if err := compose.ProcessState(ctx, func(_ context.Context, st *knowledgeSyncState) error {
		mode = st.Input.Mode
		mgr = st.Input.Manager
		allSemanticIDs = st.AllSemanticIDs
		return nil
	}); err != nil {
		return 0, err
	}

	if mode != syncModeFull || global.VectorDB == nil {
		return 0, nil
	}
	return mgr.pruneVectorDB(ctx, allSemanticIDs)
}

func runSyncFinalizeNode(ctx context.Context, in map[string]any) (knowledgeSyncOutput, error) {
	vecRes, _ := in[outputKeySyncVec].(vectorSyncResult)
	exactCount, _ := in[outputKeySyncExact].(int)
	prunedCount, _ := in[outputKeySyncPrune].(int)

	var latestSyncTime time.Time
	if err := compose.ProcessState(ctx, func(_ context.Context, st *knowledgeSyncState) error {
		latestSyncTime = st.LatestSyncTime
		return nil
	}); err != nil {
		return knowledgeSyncOutput{}, err
	}

	return knowledgeSyncOutput{
		IndexedIDs:     vecRes.IDs,
		ExactCount:     exactCount,
		PrunedCount:    prunedCount,
		LatestSyncTime: latestSyncTime,
		VectorErr:      vecRes.Err,
	}, nil
}

// KeywordReloader 作为总同步/审计任务，从 Chatwoot 拉取全量数据，
// 并与上次同步时间对比，找出增量数据进行处理，同时清理已不存在的旧数据。
func (m *Manager) KeywordReloader(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	agentID, _ := os.Hostname()
	if agentID == "" {
		agentID = "unknown_agent"
	}

	// --- 获取分布式锁 ---
	lockExpiry := time.Duration(global.Config().Redis.LockExpiry) * time.Second
	locked, err := dao.App.KeywordsDB.AcquireSyncLock(ctx, agentID, lockExpiry)
	if err != nil {
		return fmt.Errorf("检查同步锁失败: %w", err)
	}
	if !locked {
		if global.Log != nil {
			global.Log.Info("同步锁被其他实例持有，跳过本次同步任务")
		}
		return nil
	}
	// 确保函数退出时释放锁
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if releaseErr := dao.App.KeywordsDB.ReleaseSyncLock(releaseCtx, agentID); releaseErr != nil && global.Log != nil {
			global.Log.Errorf("释放Redis同步锁失败: %v", releaseErr)
		}
	}()

	if global.Log != nil {
		global.Log.Debugln("获取同步锁成功，开始执行关键词重同步任务...")
	}

	if global.ChatwootService == nil {
		return errors.New("Chatwoot客户端未初始化")
	}

	// 1. 获取上次同步的时间戳
	var lastSyncTime time.Time
	if global.RedisClient != nil {
		lastSyncTimeStr, _ := global.RedisClient.Get(ctx, redis.KeyLastSyncCannedResponses).Result()
		if parsedTime, err := time.Parse(time.RFC3339Nano, lastSyncTimeStr); err == nil {
			lastSyncTime = parsedTime
		}
	}

	// “自冷却”机制，避免短时间内重复执行
	if cfg := global.Config(); cfg != nil && cfg.Ai.KeywordSyncInterval != nil && *cfg.Ai.KeywordSyncInterval > 0 {
		minSyncInterval := time.Duration(*cfg.Ai.KeywordSyncInterval) * time.Second
		if !lastSyncTime.IsZero() && time.Since(lastSyncTime) < minSyncInterval {
			if global.Log != nil {
				global.Log.Infof("距离上次成功同步不足 %v，跳过本次任务", minSyncInterval)
			}
			return nil
		}
	}

	// 2. 从Chatwoot拉取全量数据
	allResponses, err := global.ChatwootService.GetCannedResponses(ctx)
	if err != nil {
		return fmt.Errorf("从Chatwoot获取预设回复失败: %w", err)
	}

	// 3. 通过 Eino 编排图执行增量向量入库、全量精确规则重建与过期向量清理
	syncGraph, err := knowledgeSyncGraphOnce()
	if err != nil {
		return fmt.Errorf("初始化知识库同步编排图失败: %w", err)
	}

	out, syncErr := syncGraph.Invoke(ctx, knowledgeSyncInput{
		Mode:         syncModeFull,
		Responses:    allResponses,
		LastSyncTime: lastSyncTime,
		Manager:      m,
	})
	if syncErr != nil {
		if global.Log != nil {
			global.Log.Warn("由于同步过程中发生错误，本次将不更新同步时间戳，以便下次重试")
		}
		return syncErr
	}

	// 4. 仅在所有环节都成功时，才更新同步时间戳
	if out.VectorErr == nil {
		if global.RedisClient != nil && out.LatestSyncTime.After(lastSyncTime) {
			global.RedisClient.Set(ctx, redis.KeyLastSyncCannedResponses, out.LatestSyncTime.Format(time.RFC3339Nano), 0)
			if global.Log != nil {
				global.Log.Debugf("同步时间戳已更新为: %s", out.LatestSyncTime.Format(time.RFC3339Nano))
			}
		}
	} else if global.Log != nil {
		global.Log.Warn("由于同步过程中发生错误，本次将不更新同步时间戳，以便下次重试")
	}

	if global.Log != nil {
		global.Log.Info("关键词重同步任务完成")
	}
	return nil
}

// ProcessAndCacheResponses 处理并缓存一个给定的 CannedResponse 列表。
// 这是一个可复用的核心方法，用于实时更新和批量同步。
func (m *Manager) ProcessAndCacheResponses(ctx context.Context, responses []chatwoot.CannedResponse) error {
	if len(responses) == 0 {
		return nil
	}

	syncGraph, err := knowledgeSyncGraphOnce()
	if err != nil {
		return fmt.Errorf("初始化知识库同步编排图失败: %w", err)
	}

	_, err = syncGraph.Invoke(ctx, knowledgeSyncInput{
		Mode:      syncModeIncremental,
		Responses: responses,
		Manager:   m,
	})
	return err
}

// buildVectorDocs 将语义规则转换为 Eino 标准文档
func buildVectorDocs(rules []chatwoot.CannedResponse) []*schema.Document {
	documents := make([]*schema.Document, 0, len(rules))
	for _, resp := range rules {
		_, question := parseShortCode(resp.ShortCode)
		if question = strings.TrimSpace(question); question == "" {
			continue
		}
		documents = append(documents, &schema.Document{
			ID:      fmt.Sprintf("%s%d", dao.CannedResponseVectorIDPrefix, resp.Id),
			Content: question,
			MetaData: map[string]any{
				dao.VectorMetadataKeyQuestion: question,
				dao.VectorMetadataKeyAnswer:   resp.Content,
				dao.VectorMetadataKeySourceID: int64(resp.Id),
			},
		})
	}
	return documents
}

// syncExactMatchCache 使用给定的规则列表重建Redis和内存中的精确匹配缓存。
func (m *Manager) syncExactMatchCache(ctx context.Context, exactMatchRules []chatwoot.CannedResponse) error {
	// 1. 从精确匹配规则构建map
	tempMap := make(map[string]string, len(exactMatchRules))
	for _, rule := range exactMatchRules {
		// 假设传入的 rule.ShortCode 已经是处理过的
		tempMap[rule.ShortCode] = rule.Content
	}

	// 2. 重建Redis缓存
	if global.RedisClient != nil {
		// a. 删除旧的Hash
		if err := global.RedisClient.Del(ctx, redis.KeyCannedResponsesHash).Err(); err != nil {
			return fmt.Errorf("重建Redis缓存时删除旧Hash失败: %w", err)
		}
		// b. 写入新数据
		if len(exactMatchRules) > 0 {
			if _, err := dao.App.KeywordsDB.SaveKeywordsToRedis(ctx, exactMatchRules); err != nil {
				return fmt.Errorf("重建Redis缓存时写入新数据失败: %w", err)
			}
		}
	}

	// 3. 原子性地替换内存Map
	global.CannedResponses.Lock()
	global.CannedResponses.Data = tempMap
	global.CannedResponses.Unlock()

	if global.Log != nil {
		if len(tempMap) > 0 {
			global.Log.Infof("成功加载 %d 条精确匹配关键词到内存和Redis", len(tempMap))
		} else {
			global.Log.Debugln("没有精确匹配关键词需要加载")
		}
	}
	return nil
}

// pruneVectorDB 清理向量数据库中不再存在的条目。
func (m *Manager) pruneVectorDB(ctx context.Context, activeIDs []string) (int, error) {
	if global.VectorDB == nil {
		return 0, nil // 如果没有向量数据库，则静默忽略
	}
	prunedCount, err := dao.App.VectorDB.PruneStale(ctx, activeIDs)
	if err != nil && global.Log != nil {
		global.Log.Warnf("清理向量数据库中过期条目失败: %v", err)
	}
	if prunedCount > 0 && global.Log != nil {
		global.Log.Infof("成功从向量数据库中清理 %d 条过期条目", prunedCount)
	}
	return prunedCount, nil
}

// updateInMemoryMap 原子性地更新或追加内存中的 CannedResponses Map
func (m *Manager) updateInMemoryMap(responses []chatwoot.CannedResponse) {
	global.CannedResponses.Lock()
	defer global.CannedResponses.Unlock()
	for _, resp := range responses {
		global.CannedResponses.Data[resp.ShortCode] = resp.Content
	}
}

func parseShortCode(shortCode string) (qType enum.KeywordType, qText string) {
	if after, ok := strings.CutPrefix(shortCode, enum.HybridPrefix); ok {
		return enum.KeywordTypeHybrid, after
	}
	if after, ok := strings.CutPrefix(shortCode, enum.SemanticPrefix); ok {
		return enum.KeywordTypeSemantic, after
	}
	return enum.KeywordTypeExact, shortCode
}

// LoadKeywords 从Redis加载关键词到内存，并处理分布式锁
func (m *Manager) LoadKeywords(ctx context.Context) error {
	// 1. 尝试从Redis加载数据
	responses, err := dao.App.KeywordsDB.LoadAllKeywordsFromRedis(ctx)
	if err == nil && len(responses) > 0 {
		// 缓存命中，直接加载到内存
		m.updateInMemoryMap(responses)
		if global.Log != nil {
			global.Log.Info("从Redis成功加载快捷回复到内存")
		}
		return nil
	}
	if global.Log != nil {
		if err != nil {
			global.Log.Errorf("从Redis加载Keywords失败: %v", err)
		} else {
			global.Log.Infoln("Redis中没有快捷回复数据，将触发首次同步")
		}
	}

	// 2. 缓存未命中或加载失败，执行一次同步
	// KeywordReloader内部会处理分布式锁
	if err := m.KeywordReloader(ctx); err != nil {
		return fmt.Errorf("启动时同步关键词失败: %w", err)
	}

	// 3. 检查同步后内存中是否已有数据
	global.CannedResponses.RLock()
	mapLen := len(global.CannedResponses.Data)
	global.CannedResponses.RUnlock()

	if mapLen == 0 && global.Log != nil {
		// 允许零知识库启动。全新系统无数据属于正常业务状态。仅作警告记录，不阻断系统启动。
		global.Log.Warn("执行同步后，内存中的快捷回复数据为空 (可能尚未在Chatwoot中配置预设回复，或正在等待其他实例同步完成)")
	}

	return nil
}

// classifyResponse 解析单条预设回复，校验短码长度与格式，并分类为语义规则与精确匹配规则
func (m *Manager) classifyResponse(resp chatwoot.CannedResponse) (isSemantic bool, exactRule *chatwoot.CannedResponse) {
	qType, qText := parseShortCode(resp.ShortCode)
	if qText == "" {
		return false, nil
	}

	if qType == enum.KeywordTypeSemantic || qType == enum.KeywordTypeHybrid {
		isSemantic = true
	}

	if qType == enum.KeywordTypeExact || qType == enum.KeywordTypeHybrid {
		rule := resp
		rule.ShortCode = strings.ToLower(qText)
		if utf8.RuneCountInString(rule.ShortCode) > MaxShortCodeLength {
			if global.Log != nil {
				global.Log.Warnf("short_code 超出长度限制，已跳过: %s", rule.ShortCode)
			}
		} else {
			exactRule = &rule
		}
	}

	return isSemantic, exactRule
}
