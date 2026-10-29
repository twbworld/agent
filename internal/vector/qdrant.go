package vector

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"strconv"

	"github.com/google/uuid"
	"github.com/qdrant/go-client/qdrant"
)

// 基于业务短码生成确定性的 UUID v3 (确保知识库条目更新时幂等覆盖)
func stringToUUID(s string) *qdrant.PointId {
	u := uuid.NewMD5(uuid.NameSpaceOID, []byte(s)).String()
	return qdrant.NewID(u)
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

	return &qdrantClient{client: client}, nil
}

func (c *qdrantClient) Heartbeat(ctx context.Context) error {
	_, err := c.client.HealthCheck(ctx)
	return err
}

func (c *qdrantClient) Close() error {
	return c.client.Close()
}

// 确保向量集合存在，若不存在则使用余弦相似度自动创建
func (c *qdrantClient) ensureCollection(ctx context.Context, collectionName string, dim uint64) error {
	exists, err := c.client.CollectionExists(ctx, collectionName)
	if err != nil {
		return err
	}
	if !exists {
		err = c.client.CreateCollection(ctx, &qdrant.CreateCollection{
			CollectionName: collectionName,
			VectorsConfig: qdrant.NewVectorsConfig(&qdrant.VectorParams{
				Size:     dim,
				Distance: qdrant.Distance_Cosine,
			}),
		})
		if err != nil {
			return fmt.Errorf("创建Qdrant集合失败: %w", err)
		}
	}
	return nil
}

// 批量插入或更新向量文档，将业务原生ID注入 Payload 便于回溯
func (c *qdrantClient) Upsert(ctx context.Context, collectionName string, documents []Document) error {
	if len(documents) == 0 {
		return nil
	}

	dim := uint64(len(documents[0].Embedding))
	if err := c.ensureCollection(ctx, collectionName, dim); err != nil {
		return err
	}

	points := make([]*qdrant.PointStruct, len(documents))
	for i, doc := range documents {
		metadata := make(map[string]any, len(doc.Metadata)+1)
		maps.Copy(metadata, doc.Metadata)
		// 隐藏存储原始的业务ID
		metadata["_original_id"] = doc.ID

		points[i] = &qdrant.PointStruct{
			Id:      stringToUUID(doc.ID),
			Vectors: qdrant.NewVectors(doc.Embedding...),
			Payload: qdrant.NewValueMap(metadata),
		}
	}

	_, err := c.client.Upsert(ctx, &qdrant.UpsertPoints{
		CollectionName: collectionName,
		Points:         points,
	})
	return err
}

// 根据业务ID批量删除点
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

// 向量近邻检索，并将相似度及 Payload 还原回业务数据结构
func (c *qdrantClient) Search(ctx context.Context, collectionName string, queryEmbedding []float32, limit *uint64, scoreThreshold *float32) ([]SearchResult, error) {
	if limit == nil || *limit == 0 {
		limit = new(uint64(1))
	}
	if scoreThreshold == nil || *scoreThreshold == 0 {
		scoreThreshold = new(float32(0.1))
	}

	res, err := c.client.Query(ctx, &qdrant.QueryPoints{
		CollectionName: collectionName,
		Query:          qdrant.NewQuery(queryEmbedding...),
		Limit:          limit,
		WithPayload:    qdrant.NewWithPayload(true),
		ScoreThreshold: scoreThreshold,
	})
	if err != nil {
		return nil, err
	}

	results := make([]SearchResult, 0, len(res))
	for _, point := range res {
		metadata := qdrant.ValueMapToMap(point.Payload)
		originalID, ok := metadata["_original_id"].(string)
		if (!ok || originalID == "") && point.Id != nil {
			originalID = point.Id.GetUuid()
		}

		results = append(results, SearchResult{
			ID:         originalID,
			Metadata:   metadata,
			Similarity: point.Score,
		})
	}
	return results, nil
}

// 滚动拉取集合中所有的点ID，用于知识库同步时比对清理失效数据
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
			metadata := qdrant.ValueMapToMap(point.Payload)
			if oid, ok := metadata["_original_id"].(string); ok && oid != "" {
				allIDs = append(allIDs, oid)
			} else if point.Id != nil {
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
