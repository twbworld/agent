package vector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"strconv"
	"sync"

	"github.com/cloudwego/eino/callbacks"
"github.com/cloudwego/eino/components"
	qdrantindexer "github.com/cloudwego/eino-ext/components/indexer/qdrant"
	qdrantretriever "github.com/cloudwego/eino-ext/components/retriever/qdrant"
	einoembedding "github.com/cloudwego/eino/components/embedding"
	einoindexer "github.com/cloudwego/eino/components/indexer"
	einoretriever "github.com/cloudwego/eino/components/retriever"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
	"github.com/qdrant/go-client/qdrant"
)

const (
	metaKeyOriginalID = "_original_id"
	payloadKeyMeta    = "metadata"
)

// 基于业务短码生成确定性的 UUID v3 (确保知识库条目更新时幂等覆盖)
func deterministicUUID(s string) string {
	return uuid.NewMD5(uuid.NameSpaceOID, []byte(s)).String()
}

func stringToUUID(s string) *qdrant.PointId {
	return qdrant.NewID(deterministicUUID(s))
}

type cachedQdrantIndexer struct {
	indexer   einoindexer.Indexer
	embedder  einoembedding.Embedder
	vectorDim int
	batchSize int
}

type cachedQdrantRetriever struct {
	retriever einoretriever.Retriever
	embedder  einoembedding.Embedder
	topK      int
	threshold float64
}

type qdrantClient struct {
	client *qdrant.Client

	mu         sync.RWMutex
	indexers   map[string]cachedQdrantIndexer
	retrievers map[string]cachedQdrantRetriever
}

// NewQdrantClient 创建 Qdrant 客户端实例
func NewQdrantClient(endpoint, authToken string) (Service, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("解析Qdrant URL失败: %w", err)
	}

	host := u.Hostname()
	portStr := u.Port()
	port := 6334 // 默认走 gRPC 端口
	if portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			port = p
		}
	}

	client, err := qdrant.NewClient(&qdrant.Config{
		Host:   host,
		Port:   port,
		APIKey: authToken,
		UseTLS: u.Scheme == "https",
	})
	if err != nil {
		return nil, err
	}

	return &qdrantClient{
		client:     client,
		indexers:   make(map[string]cachedQdrantIndexer),
		retrievers: make(map[string]cachedQdrantRetriever),
	}, nil
}

func (c *qdrantClient) Heartbeat(ctx context.Context) error {
	_, err := c.client.HealthCheck(ctx)
	return err
}

func (c *qdrantClient) Close() error {
	return c.client.Close()
}

// Upsert 通过 Eino Qdrant Indexer 批量向量化并写入文档，将业务原生 ID 注入 MetaData 便于回溯
func (c *qdrantClient) Upsert(ctx context.Context, req UpsertRequest) ([]string, error) {
	if len(req.Documents) == 0 {
		return nil, nil
	}
	if req.Collection == "" {
		return nil, errors.New("Qdrant collection 不能为空")
	}
	if req.Embedder == nil {
		return nil, errors.New("Embedding 服务未初始化")
	}

	cbCtx := callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
		Name:      req.Collection,
		Type:      "Qdrant",
		Component: components.ComponentOfIndexer,
	})

	idx, err := c.getOrCreateIndexer(cbCtx, req.Collection, req.Embedder, req.VectorDim, req.BatchSize)
	if err != nil {
		callbacks.OnError(cbCtx, err)
		return nil, err
	}

	docsToStore := make([]*schema.Document, 0, len(req.Documents))
	originalIDs := make([]string, 0, len(req.Documents))

	for _, doc := range req.Documents {
		if doc == nil {
			continue
		}
		meta := make(map[string]any, len(doc.MetaData)+1)
		maps.Copy(meta, doc.MetaData)

		originalID := doc.ID
		pointUUID := uuid.NewString()
		if originalID != "" {
			// 隐藏存储原始的业务ID，并使用确定性 UUID 实现幂等覆盖
			meta[metaKeyOriginalID] = originalID
			pointUUID = deterministicUUID(originalID)
		} else {
			originalID = pointUUID
			meta[metaKeyOriginalID] = originalID
		}

		docsToStore = append(docsToStore, &schema.Document{
			ID:       pointUUID,
			Content:  doc.Content,
			MetaData: meta,
		})
		originalIDs = append(originalIDs, originalID)
	}

	if len(docsToStore) == 0 {
		return nil, nil
	}

	if idxType := componentType(idx, "Qdrant"); idxType != "Qdrant" {
		cbCtx = callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
			Name:      req.Collection,
			Type:      idxType,
			Component: components.ComponentOfIndexer,
		})
	}

	manualCB := !components.IsCallbacksEnabled(idx)
	if manualCB {
		cbCtx = callbacks.OnStart(cbCtx, &einoindexer.CallbackInput{Docs: docsToStore})
	}

	ids, err := idx.Store(cbCtx, docsToStore)
	if err != nil {
		if manualCB {
			callbacks.OnError(cbCtx, err)
		}
		return nil, err
	}

	if manualCB {
		callbacks.OnEnd(cbCtx, &einoindexer.CallbackOutput{IDs: ids})
	}
	return originalIDs, nil
}

// Search 通过 Eino Qdrant Retriever 执行语义检索，返回带 Score 的标准文档
func (c *qdrantClient) Search(ctx context.Context, req SearchRequest) ([]*schema.Document, error) {
	if req.Collection == "" || req.Query == "" || req.Embedder == nil {
		return nil, nil
	}

	topK := req.TopK
	if topK <= 0 {
		topK = 1
	}
	threshold := 0.1
	if req.ScoreThreshold != nil && *req.ScoreThreshold > 0 {
		threshold = *req.ScoreThreshold
	}

	cbCtx := callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
		Name:      req.Collection,
		Type:      "Qdrant",
		Component: components.ComponentOfRetriever,
	})

	ret, exists, err := c.getOrCreateRetriever(cbCtx, req.Collection, req.Embedder, topK, threshold)
	if err != nil {
		callbacks.OnError(cbCtx, err)
		return nil, err
	}
	if !exists {
		return nil, nil
	}

	if retType := componentType(ret, "Qdrant"); retType != "Qdrant" {
		cbCtx = callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
			Name:      req.Collection,
			Type:      retType,
			Component: components.ComponentOfRetriever,
		})
	}

	manualCB := !components.IsCallbacksEnabled(ret)
	if manualCB {
		cbCtx = callbacks.OnStart(cbCtx, &einoretriever.CallbackInput{
			Query:          req.Query,
			TopK:           topK,
			ScoreThreshold: new(threshold),
		})
	}

	docs, err := ret.Retrieve(
		cbCtx,
		req.Query,
		einoretriever.WithTopK(topK),
		einoretriever.WithScoreThreshold(threshold),
	)
	if err != nil {
		// 若集合在缓存期间被外部删除，清理缓存并按空结果降级
		if existsNow, checkErr := c.client.CollectionExists(ctx, req.Collection); checkErr == nil && !existsNow {
			c.invalidateCollection(req.Collection)
			if manualCB {
				callbacks.OnEnd(cbCtx, &einoretriever.CallbackOutput{})
			}
			return nil, nil
		}
		if manualCB {
			callbacks.OnError(cbCtx, err)
		}
		return nil, err
	}

	if manualCB {
		callbacks.OnEnd(cbCtx, &einoretriever.CallbackOutput{Docs: docs})
	}
	return docs, nil
}

// DeleteByIDs 根据业务ID批量删除点
func (c *qdrantClient) DeleteByIDs(ctx context.Context, collectionName string, ids []string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}

	qdrantIDs := make([]*qdrant.PointId, len(ids))
	for i, id := range ids {
		qdrantIDs[i] = stringToUUID(id)
	}

	_, err := c.client.Delete(ctx, &qdrant.DeletePoints{
		CollectionName: collectionName,
		Points:         qdrant.NewPointsSelector(qdrantIDs...),
	})
	if err != nil {
		return 0, err
	}
	return len(ids), nil
}

// GetAllIDs 滚动拉取集合中所有的业务ID，用于知识库同步时比对清理失效数据
func (c *qdrantClient) GetAllIDs(ctx context.Context, collectionName string) ([]string, error) {
	exists, err := c.client.CollectionExists(ctx, collectionName)
	if err != nil || !exists {
		return nil, err
	}

	limit := uint32(1000)
	var allIDs []string
	var offset *qdrant.PointId

	for {
		// 分批滚动迭代，通过 nextOffset 分页拉取直到最后一页
		points, nextOffset, err := c.client.ScrollAndOffset(ctx, &qdrant.ScrollPoints{
			CollectionName: collectionName,
			Limit:          &limit,
			Offset:         offset,
			WithPayload:    qdrant.NewWithPayload(true),
			WithVectors:    qdrant.NewWithVectors(false),
		})
		if err != nil {
			return nil, err
		}

		for _, point := range points {
			payload := qdrant.ValueMapToMap(point.Payload)
			// Eino Qdrant Indexer 将 MetaData 嵌套存储于 metadata 字段下
			if meta, ok := payload[payloadKeyMeta].(map[string]any); ok {
				if oid, ok := meta[metaKeyOriginalID].(string); ok && oid != "" {
					allIDs = append(allIDs, oid)
					continue
				}
			}
			if point.Id != nil {
				allIDs = append(allIDs, point.Id.GetUuid())
			}
		}

		if nextOffset == nil || len(points) == 0 {
			break
		}
		offset = nextOffset
	}
	return allIDs, nil
}

func (c *qdrantClient) getOrCreateIndexer(ctx context.Context, collection string, embedder einoembedding.Embedder, vectorDim, batchSize int) (einoindexer.Indexer, error) {
	if batchSize <= 0 {
		batchSize = 10
	}

	c.mu.RLock()
	cached, ok := c.indexers[collection]
	c.mu.RUnlock()
	if ok && sameEmbedder(cached.embedder, embedder) && cached.batchSize == batchSize && (vectorDim <= 0 || cached.vectorDim == vectorDim) {
		return cached.indexer, nil
	}

	dim, err := c.resolveVectorDim(ctx, collection, embedder, vectorDim)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if cached, ok := c.indexers[collection]; ok && sameEmbedder(cached.embedder, embedder) && cached.batchSize == batchSize && cached.vectorDim == dim {
		return cached.indexer, nil
	}

	idx, err := qdrantindexer.NewIndexer(ctx, &qdrantindexer.Config{
		Client:     c.client,
		Collection: collection,
		VectorDim:  dim,
		Distance:   qdrant.Distance_Cosine,
		BatchSize:  batchSize,
		Embedding:  embedder,
	})
	if err != nil {
		return nil, fmt.Errorf("构建 Eino Qdrant Indexer 失败: %w", err)
	}

	c.indexers[collection] = cachedQdrantIndexer{
		indexer:   idx,
		embedder:  embedder,
		vectorDim: dim,
		batchSize: batchSize,
	}
	return idx, nil
}

func (c *qdrantClient) getOrCreateRetriever(ctx context.Context, collection string, embedder einoembedding.Embedder, topK int, threshold float64) (einoretriever.Retriever, bool, error) {
	c.mu.RLock()
	cached, ok := c.retrievers[collection]
	c.mu.RUnlock()
	if ok && sameEmbedder(cached.embedder, embedder) && cached.topK == topK && cached.threshold == threshold {
		return cached.retriever, true, nil
	}

	exists, err := c.client.CollectionExists(ctx, collection)
	if err != nil || !exists {
		return nil, false, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if cached, ok := c.retrievers[collection]; ok && sameEmbedder(cached.embedder, embedder) && cached.topK == topK && cached.threshold == threshold {
		return cached.retriever, true, nil
	}

	ret, err := qdrantretriever.NewRetriever(ctx, &qdrantretriever.Config{
		Client:         c.client,
		Collection:     collection,
		TopK:           topK,
		ScoreThreshold: new(threshold),
		Embedding:      embedder,
	})
	if err != nil {
		return nil, true, fmt.Errorf("构建 Eino Qdrant Retriever 失败: %w", err)
	}

	c.retrievers[collection] = cachedQdrantRetriever{
		retriever: ret,
		embedder:  embedder,
		topK:      topK,
		threshold: threshold,
	}
	return ret, true, nil
}

// resolveVectorDim 解析集合向量维度：优先使用显式配置，其次复用已有集合维度，最后通过一次探测获取
func (c *qdrantClient) resolveVectorDim(ctx context.Context, collection string, embedder einoembedding.Embedder, configuredDim int) (int, error) {
	if configuredDim > 0 {
		return configuredDim, nil
	}

	exists, err := c.client.CollectionExists(ctx, collection)
	if err != nil {
		return 0, err
	}
	if exists {
		info, err := c.client.GetCollectionInfo(ctx, collection)
		if err != nil {
			return 0, fmt.Errorf("获取Qdrant集合信息失败: %w", err)
		}
		if size := info.GetConfig().GetParams().GetVectorsConfig().GetParams().GetSize(); size > 0 {
			return int(size), nil
		}
	}

	probeCtx := callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
		Name:      "dimension_probe",
		Type:      componentType(embedder, "OpenAI"),
		Component: components.ComponentOfEmbedding,
	})
	vecs, err := embedder.EmbedStrings(probeCtx, []string{"dimension_probe"})
	if err != nil {
		return 0, fmt.Errorf("探测向量维度失败: %w", err)
	}
	if len(vecs) == 0 || len(vecs[0]) == 0 {
		return 0, errors.New("探测到的向量维度为空")
	}
	return len(vecs[0]), nil
}

func componentType(comp any, fallback string) string {
	if typer, ok := comp.(components.Typer); ok {
		if typ := typer.GetType(); typ != "" {
			return typ
		}
	}
	return fallback
}

func (c *qdrantClient) invalidateCollection(collection string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.indexers, collection)
	delete(c.retrievers, collection)
}

func sameEmbedder(a, b einoembedding.Embedder) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Type() != vb.Type() {
		return false
	}
	if va.Kind() == reflect.Pointer {
		return va.Pointer() == vb.Pointer()
	}
	if va.Type().Comparable() {
		return a == b
	}
	return false
}
