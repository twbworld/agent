package dao

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/vector"
	"github.com/twbworld/agent/model/enum"
)

// CannedResponseVectorIDPrefix 是向量数据库中快捷回复文档ID的前缀
// 用于区分不同来源的文档，便于管理和识别
const CannedResponseVectorIDPrefix = "cw_canned_"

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

// BatchUpsert 将文档批量插入或更新到向量数据库
func (d *VectorDB) BatchUpsert(ctx context.Context, documents []vector.Document) (int, error) {
	if global.VectorDB == nil || len(documents) == 0 {
		return 0, nil
	}

	err := global.VectorDB.Upsert(ctx, enum.VectorCollectionName, documents)
	if err != nil {
		return 0, fmt.Errorf("批量更新/插入文档到向量数据库失败: %w", err)
	}

	return len(documents), nil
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

// Search 根据查询文本从向量数据库中获取最相似的内容
func (d *VectorDB) Search(ctx context.Context, queryEmbedding []float32, limit int64, scoreThreshold float32) ([]SearchResult, error) {
	if global.VectorDB == nil {
		return nil, sql.ErrNoRows
	}

	if limit <= 0 {
		limit = 1
	}
	if scoreThreshold <= 0 {
		scoreThreshold = 0.1
	}

	res, err := global.VectorDB.Search(ctx, enum.VectorCollectionName, queryEmbedding, new(uint64(limit)), &scoreThreshold)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("在向量数据库中查询失败: %w", err)
	}

	if len(res) == 0 {
		return nil, sql.ErrNoRows
	}

	// 解析元数据并组装检索结果
	var results []SearchResult
	for _, item := range res {
		answer, _ := item.Metadata[VectorMetadataKeyAnswer].(string)
		question, _ := item.Metadata[VectorMetadataKeyQuestion].(string)

		// 兼容不同驱动(如Qdrant和Chroma)反序列化出来的数值类型
		var sourceID int64
		switch v := item.Metadata[VectorMetadataKeySourceID].(type) {
		case float64:
			sourceID = int64(v)
		case int:
			sourceID = int64(v)
		case int64:
			sourceID = v
		}

		if answer == "" {
			global.Log.Warnf("无法从元数据中解析回答: %v", item.Metadata)
			continue
		}

		results = append(results, SearchResult{
			Question:   question,
			Answer:     answer,
			Similarity: item.Similarity,
			SourceID:   sourceID,
		})
	}

	if len(results) == 0 {
		return nil, sql.ErrNoRows
	}

	return results, nil
}

// DeleteByIDs 根据ID列表批量删除向量数据
func (d *VectorDB) DeleteByIDs(ctx context.Context, ids []string) (int, error) {
	if global.VectorDB == nil || len(ids) == 0 {
		return 0, nil
	}
	return global.VectorDB.DeleteByIDs(ctx, enum.VectorCollectionName, ids)
}
