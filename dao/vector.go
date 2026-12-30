package dao

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	einoindexer "github.com/cloudwego/eino/components/indexer"
	einoretriever "github.com/cloudwego/eino/components/retriever"
	"github.com/cloudwego/eino/schema"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/vector"
	"github.com/twbworld/agent/model/enum"
)

// CannedResponseVectorIDPrefix 是向量数据库中快捷回复文档ID的前缀
// 用于区分不同来源的文档，便于管理和识别
const CannedResponseVectorIDPrefix = "cw_canned_"

// ErrVectorUnavailable 表示向量数据库或向量模型未初始化。
var ErrVectorUnavailable = errors.New("向量服务未初始化")

// 向量数据库中元数据的键名
const (
	VectorMetadataKeyQuestion = "question"
	VectorMetadataKeyAnswer   = "answer"
	VectorMetadataKeySourceID = "source_id"
)

// SearchResult 向量相似度检索命中结果
type SearchResult struct {
	Question   string
	Answer     string
	Similarity float32
	SourceID   int64
}

type VectorDB struct{}

// NewVectorIndexer 返回实现 Eino indexer.Indexer 接口的向量索引器，可直接接入 compose.Graph
func NewVectorIndexer() einoindexer.Indexer {
	return &VectorDB{}
}

func (d *VectorDB) GetType() string {
	return "VectorDB"
}

func (d *VectorDB) IsCallbacksEnabled() bool {
	// 实际回调由底层 vector.Service 返回的原生 Indexer 统一触发，避免双倍上报
	return true
}

// Store 实现 Eino indexer.Indexer 接口，将文档批量写入向量数据库（自动完成向量化）
func (d *VectorDB) Store(ctx context.Context, documents []*schema.Document, opts ...einoindexer.Option) ([]string, error) {
	if global.VectorDB == nil || global.EmbeddingService == nil || len(documents) == 0 {
		return nil, nil
	}

	var vectorDim int
	var batchTimeout int64
	if cfg := global.Config(); cfg != nil {
		if dim := cfg.LLMEmbedding.Dimensions; dim != nil && *dim > 0 {
			vectorDim = *dim
		}
		batchTimeout = cfg.LLMEmbedding.BatchTimeout
	}

	storeCtx := ctx
	if batchTimeout > 0 {
		var cancel context.CancelFunc
		storeCtx, cancel = context.WithTimeout(ctx, time.Duration(batchTimeout)*time.Second)
		defer cancel()
	}

	idx, err := global.VectorDB.Indexer(storeCtx, vector.IndexerConfig{
		Collection: enum.VectorCollectionName,
		Embedder:   global.EmbeddingService,
		VectorDim:  vectorDim,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化向量索引器失败: %w", err)
	}

	ids, err := idx.Store(storeCtx, documents, opts...)
	if err != nil {
		return nil, fmt.Errorf("批量更新/插入文档到向量数据库失败: %w", err)
	}
	return ids, nil
}

// PruneStale 清理已被删除的旧关键字
func (d *VectorDB) PruneStale(ctx context.Context, activeIDs []string) (int, error) {
	if global.VectorDB == nil {
		return 0, nil
	}

	// 1. 获取集合内所有的向量ID
	existingIDs, err := global.VectorDB.GetAllIDs(ctx, enum.VectorCollectionName)
	if err != nil {
		return 0, fmt.Errorf("从向量数据库获取所有文档ID失败: %w", err)
	}

	if len(existingIDs) == 0 {
		return 0, nil
	}

	// 2. 将有效活跃ID构建为集合，便于 O(1) 检索
	activeIDSet := make(map[string]struct{}, len(activeIDs))
	for _, id := range activeIDs {
		activeIDSet[id] = struct{}{}
	}

	// 3. 筛选出不在活跃列表中的废弃同前缀业务数据
	var staleIDs []string
	for _, id := range existingIDs {
		if strings.HasPrefix(id, CannedResponseVectorIDPrefix) {
			if _, ok := activeIDSet[id]; !ok {
				staleIDs = append(staleIDs, id)
			}
		}
	}

	if len(staleIDs) == 0 {
		return 0, nil
	}

	// 4. 批量清除过期文档
	return global.VectorDB.DeleteByIDs(ctx, enum.VectorCollectionName, staleIDs)
}

// Retriever 构造绑定默认集合与阈值参数的 Eino Retriever 组件
func (d *VectorDB) Retriever(ctx context.Context, limit int64, scoreThreshold float32) (einoretriever.Retriever, error) {
	return d.retriever(ctx, limit, scoreThreshold, nil)
}

func (d *VectorDB) retriever(ctx context.Context, limit int64, scoreThreshold float32, excludeIDs []string) (einoretriever.Retriever, error) {
	if global.VectorDB == nil || global.EmbeddingService == nil {
		return nil, sql.ErrNoRows
	}

	if limit <= 0 {
		limit = 1
	}
	if scoreThreshold <= 0 {
		scoreThreshold = 0.1
	}

	threshold := float64(scoreThreshold)
	return global.VectorDB.Retriever(ctx, vector.RetrieverConfig{
		Collection:     enum.VectorCollectionName,
		Embedder:       global.EmbeddingService,
		TopK:           int(limit),
		ScoreThreshold: new(threshold),
		ExcludeIDs:     excludeIDs,
	})
}

// ExtractSourceID 从文档元数据中兼容提取业务 source_id
func ExtractSourceID(meta map[string]any) int64 {
	if len(meta) == 0 {
		return 0
	}
	switch v := meta[VectorMetadataKeySourceID].(type) {
	case float64:
		return int64(v)
	case int:
		return int64(v)
	case int64:
		return v
	default:
		return 0
	}
}

// ParseDocuments 将 Eino Document 列表统一转换为业务 SearchResult 切片
func (d *VectorDB) ParseDocuments(docs []*schema.Document) ([]SearchResult, error) {
	if len(docs) == 0 {
		return nil, sql.ErrNoRows
	}

	results := make([]SearchResult, 0, len(docs))
	for _, doc := range docs {
		if doc == nil {
			continue
		}
		answer, _ := doc.MetaData[VectorMetadataKeyAnswer].(string)
		if answer == "" {
			if global.Log != nil {
				global.Log.Warnf("无法从元数据中解析回答: %v", doc.MetaData)
			}
			continue
		}
		question, _ := doc.MetaData[VectorMetadataKeyQuestion].(string)
		question = cmp.Or(question, doc.Content)

		results = append(results, SearchResult{
			Question:   question,
			Answer:     answer,
			Similarity: float32(doc.Score()),
			SourceID:   ExtractSourceID(doc.MetaData),
		})
	}

	if len(results) == 0 {
		return nil, sql.ErrNoRows
	}
	return results, nil
}

// Search 根据查询文本从向量数据库中获取最相似的内容
func (d *VectorDB) Search(ctx context.Context, query string, limit int64, scoreThreshold float32) ([]SearchResult, error) {
	return d.search(ctx, query, limit, scoreThreshold, nil)
}

// SearchExcludingIDs 检索时在服务端排除指定向量，用于知识条目更新前忽略自身旧向量。
func (d *VectorDB) SearchExcludingIDs(ctx context.Context, query string, limit int64, scoreThreshold float32, excludeIDs []string) ([]SearchResult, error) {
	if global.VectorDB == nil || global.EmbeddingService == nil {
		return nil, ErrVectorUnavailable
	}
	results, err := d.search(ctx, query, limit, scoreThreshold, excludeIDs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return results, err
}

func (d *VectorDB) search(ctx context.Context, query string, limit int64, scoreThreshold float32, excludeIDs []string) ([]SearchResult, error) {
	ret, err := d.retriever(ctx, limit, scoreThreshold, excludeIDs)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return nil, fmt.Errorf("初始化向量检索器失败: %w", err)
	}

	if limit <= 0 {
		limit = 1
	}
	if scoreThreshold <= 0 {
		scoreThreshold = 0.1
	}

	docs, err := ret.Retrieve(
		ctx,
		query,
		einoretriever.WithTopK(int(limit)),
		einoretriever.WithScoreThreshold(float64(scoreThreshold)),
	)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("在向量数据库中查询失败: %w", err)
	}

	return d.ParseDocuments(docs)
}

// DeleteByIDs 根据ID列表批量删除向量数据
func (d *VectorDB) DeleteByIDs(ctx context.Context, ids []string) (int, error) {
	if global.VectorDB == nil || len(ids) == 0 {
		return 0, nil
	}
	return global.VectorDB.DeleteByIDs(ctx, enum.VectorCollectionName, ids)
}
