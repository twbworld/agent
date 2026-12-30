package vector

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strconv"

	qdrantindexer "github.com/cloudwego/eino-ext/components/indexer/qdrant"
	qdrantretriever "github.com/cloudwego/eino-ext/components/retriever/qdrant"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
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

func newQdrantExclusionFilter(ids []string) *qdrant.Filter {
	pointIDs := make([]*qdrant.PointId, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		pointIDs = append(pointIDs, stringToUUID(id))
	}
	if len(pointIDs) == 0 {
		return nil
	}
	return &qdrant.Filter{MustNot: []*qdrant.Condition{qdrant.NewHasID(pointIDs...)}}
}

type qdrantClient struct {
	client *qdrant.Client
}

// NewQdrantClient 创建 Qdrant 客户端实例
func NewQdrantClient(endpoint, authToken string) (Service, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("解析Qdrant URL失败: %w", err)
	}

	host := u.Hostname()
	port := 6334 // 默认走 gRPC 端口
	if portStr := u.Port(); portStr != "" {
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

	return &qdrantClient{client: client}, nil
}

func (c *qdrantClient) Heartbeat(ctx context.Context) error {
	_, err := c.client.HealthCheck(ctx)
	return err
}

func (c *qdrantClient) Close() error {
	return c.client.Close()
}

// Indexer 构造适配 Qdrant 点 ID 映射的 Eino Indexer 组件
func (c *qdrantClient) Indexer(ctx context.Context, cfg IndexerConfig) (einoindexer.Indexer, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = 10
	}

	dim, err := c.resolveVectorDim(ctx, cfg.Collection, cfg.Embedder, cfg.VectorDim)
	if err != nil {
		return nil, err
	}

	idx, err := qdrantindexer.NewIndexer(ctx, &qdrantindexer.Config{
		Client:     c.client,
		Collection: cfg.Collection,
		VectorDim:  dim,
		Distance:   qdrant.Distance_Cosine,
		BatchSize:  batchSize,
		Embedding:  cfg.Embedder,
	})
	if err != nil {
		return nil, fmt.Errorf("构建 Eino Qdrant Indexer 失败: %w", err)
	}

	return &qdrantIndexer{
		collection: cfg.Collection,
		inner:      idx,
	}, nil
}

// Retriever 构造带空集合降级能力的 Eino Retriever 组件
func (c *qdrantClient) Retriever(ctx context.Context, cfg RetrieverConfig) (einoretriever.Retriever, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	topK := cfg.TopK
	if topK <= 0 {
		topK = 1
	}
	threshold := 0.1
	if cfg.ScoreThreshold != nil && *cfg.ScoreThreshold > 0 {
		threshold = *cfg.ScoreThreshold
	}

	ret, err := qdrantretriever.NewRetriever(ctx, &qdrantretriever.Config{
		Client:         c.client,
		Collection:     cfg.Collection,
		TopK:           topK,
		ScoreThreshold: new(threshold),
		Embedding:      cfg.Embedder,
	})
	if err != nil {
		return nil, fmt.Errorf("构建 Eino Qdrant Retriever 失败: %w", err)
	}

	return &qdrantRetriever{
		client:     c.client,
		collection: cfg.Collection,
		topK:       topK,
		threshold:  threshold,
		filter:     newQdrantExclusionFilter(cfg.ExcludeIDs),
		inner:      ret,
	}, nil
}

// DeleteByIDs 根据业务ID批量删除点
func (c *qdrantClient) DeleteByIDs(ctx context.Context, collectionName string, ids []string) (int, error) {
	if collectionName == "" || len(ids) == 0 {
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

// qdrantIndexer 封装 Qdrant 确定性 UUID 与业务原始 ID 的双向映射，兼容 Eino Indexer 规范
type qdrantIndexer struct {
	collection string
	inner      einoindexer.Indexer
}

func (q *qdrantIndexer) GetType() string {
	return componentType(q.inner, "Qdrant")
}

func (q *qdrantIndexer) IsCallbacksEnabled() bool {
	return true
}

func (q *qdrantIndexer) Store(ctx context.Context, docs []*schema.Document, opts ...einoindexer.Option) ([]string, error) {
	if len(docs) == 0 {
		return nil, nil
	}

	docsToStore := make([]*schema.Document, 0, len(docs))
	originalIDs := make([]string, 0, len(docs))

	for _, doc := range docs {
		if doc == nil {
			continue
		}
		meta := make(map[string]any, len(doc.MetaData)+1)
		maps.Copy(meta, doc.MetaData)

		// 隐藏存储原始的业务ID，并使用确定性 UUID 实现幂等覆盖
		originalID := cmp.Or(doc.ID, uuid.NewString())
		meta[metaKeyOriginalID] = originalID

		pointUUID := originalID
		if doc.ID != "" {
			pointUUID = deterministicUUID(originalID)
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

	info := &callbacks.RunInfo{
		Name:      q.collection,
		Type:      q.GetType(),
		Component: components.ComponentOfIndexer,
	}

	return runWithCallbacks(
		ctx,
		q.inner,
		info,
		&einoindexer.CallbackInput{Docs: docsToStore},
		func(_ []string) any { return &einoindexer.CallbackOutput{IDs: originalIDs} },
		func(cbCtx context.Context) ([]string, error) {
			if _, err := q.inner.Store(cbCtx, docsToStore, opts...); err != nil {
				return nil, err
			}
			return originalIDs, nil
		},
	)
}

// qdrantRetriever 封装 Qdrant 检索与空集合降级逻辑，兼容 Eino Retriever 规范
type qdrantRetriever struct {
	client     *qdrant.Client
	collection string
	topK       int
	threshold  float64
	filter     *qdrant.Filter
	inner      einoretriever.Retriever
}

func (q *qdrantRetriever) GetType() string {
	return componentType(q.inner, "Qdrant")
}

func (q *qdrantRetriever) IsCallbacksEnabled() bool {
	return true
}

func (q *qdrantRetriever) Retrieve(ctx context.Context, query string, opts ...einoretriever.Option) ([]*schema.Document, error) {
	if query == "" {
		return nil, nil
	}
	if q.filter != nil {
		// 前置默认过滤器，调用方仍可通过后续选项覆盖。
		opts = append([]einoretriever.Option{qdrantretriever.WithFilter(q.filter)}, opts...)
	}

	commonOpts := einoretriever.GetCommonOptions(&einoretriever.Options{
		TopK:           new(q.topK),
		ScoreThreshold: new(q.threshold),
	}, opts...)

	topK := q.topK
	if commonOpts.TopK != nil && *commonOpts.TopK > 0 {
		topK = *commonOpts.TopK
	}
	threshold := q.threshold
	if commonOpts.ScoreThreshold != nil {
		threshold = *commonOpts.ScoreThreshold
	}

	info := &callbacks.RunInfo{
		Name:      q.collection,
		Type:      q.GetType(),
		Component: components.ComponentOfRetriever,
	}

	return runWithCallbacks(
		ctx,
		q.inner,
		info,
		&einoretriever.CallbackInput{
			Query:          query,
			TopK:           topK,
			ScoreThreshold: new(threshold),
		},
		func(docs []*schema.Document) any { return &einoretriever.CallbackOutput{Docs: docs} },
		func(cbCtx context.Context) ([]*schema.Document, error) {
			docs, err := q.inner.Retrieve(cbCtx, query, opts...)
			if err != nil {
				// 集合尚未创建或已被外部删除时按空结果降级，避免阻塞在线问答
				if exists, checkErr := q.client.CollectionExists(cbCtx, q.collection); checkErr == nil && !exists {
					return nil, nil
				}
				return nil, err
			}
			return flattenQdrantMeta(docs), nil
		},
	)
}

// flattenQdrantMeta 将 Qdrant 检索结果的 metadata 嵌套结构拍平到文档顶层，
// 便于上层按 VectorMetadataKeyAnswer 等键直接读取。
func flattenQdrantMeta(docs []*schema.Document) []*schema.Document {
	for _, doc := range docs {
		if doc == nil {
			continue
		}
		raw, ok := doc.MetaData[payloadKeyMeta]
		if !ok {
			continue
		}
		valueMap, ok := raw.(map[string]*qdrant.Value)
		if !ok {
			continue
		}
		for key, value := range qdrant.ValueMapToMap(valueMap) {
			if _, exists := doc.MetaData[key]; !exists {
				doc.MetaData[key] = value
			}
		}
		delete(doc.MetaData, payloadKeyMeta)
	}
	return docs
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

func runWithCallbacks[In, Out any](
	ctx context.Context,
	comp any,
	info *callbacks.RunInfo,
	in In,
	outFn func(Out) any,
	fn func(context.Context) (Out, error),
) (Out, error) {
	var zero Out
	cbCtx := callbacks.ReuseHandlers(ctx, info)
	manualCB := !components.IsCallbacksEnabled(comp)
	if manualCB {
		cbCtx = callbacks.OnStart(cbCtx, in)
	}

	out, err := fn(cbCtx)
	if err != nil {
		if manualCB {
			callbacks.OnError(cbCtx, err)
		}
		return zero, err
	}

	if manualCB {
		callbacks.OnEnd(cbCtx, outFn(out))
	}
	return out, nil
}

func componentType(comp any, fallback string) string {
	if typer, ok := comp.(components.Typer); ok {
		if typ := typer.GetType(); typ != "" {
			return typ
		}
	}
	return fallback
}
