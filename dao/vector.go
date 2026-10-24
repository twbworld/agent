package dao

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	chroma "github.com/amikos-tech/chroma-go/pkg/api/v2"
	"github.com/amikos-tech/chroma-go/pkg/embeddings"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/vector"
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

type SearchResult struct {
	Question   string
	Answer     string
	Similarity float32
	SourceID   int64
}

type VectorDB struct {
	CollectionName string
}

// BatchUpsert 将文档批量插入或更新到向量数据库
func (d *VectorDB) BatchUpsert(ctx context.Context, documents []vector.Document) (int, error) {
	if global.VectorDB == nil {
		return 0, fmt.Errorf("向量数据库客户端未初始化")
	}
	if len(documents) == 0 {
		return 0, nil
	}

	err := global.VectorDB.Upsert(ctx, d.CollectionName, documents)
	if err != nil {
		return 0, fmt.Errorf("批量更新/插入文档到向量数据库失败: %w", err)
	}

	return len(documents), nil
}

// 清理已被删除的旧关键字
func (d *VectorDB) PruneStale(ctx context.Context, activeIDs []string) (int, error) {
	if global.VectorDB == nil {
		return 0, fmt.Errorf("向量数据库客户端未初始化")
	}

	col, err := global.VectorDB.GetOrCreateCollection(ctx, d.CollectionName)
	if err != nil {
		return 0, fmt.Errorf("获取向量集合 '%s' 失败: %w", d.CollectionName, err)
	}

	results, err := col.Get(ctx, chroma.WithIncludeGet(chroma.IncludeURIs))
	if err != nil {
		return 0, fmt.Errorf("从向量数据库获取所有文档ID失败: %w", err)
	}

	existingIDs := results.GetIDs()
	if len(existingIDs) == 0 {
		return 0, nil
	}

	activeIDSet := make(map[string]struct{}, len(activeIDs))
	for _, id := range activeIDs {
		activeIDSet[id] = struct{}{}
	}

	var staleIDs []chroma.DocumentID
	for _, id := range existingIDs {
		idStr := string(id)
		if !strings.HasPrefix(idStr, CannedResponseVectorIDPrefix) {
			continue
		}
		if _, ok := activeIDSet[idStr]; !ok {
			staleIDs = append(staleIDs, id)
		}
	}

	if len(staleIDs) == 0 {
		return 0, nil
	}

	err = col.Delete(ctx, chroma.WithIDsDelete(staleIDs...))
	if err != nil {
		return 0, fmt.Errorf("从向量数据库删除过期条目失败: %w", err)
	}

	return len(staleIDs), nil
}

// Search 根据查询文本从向量数据库中获取最相似的内容
func (d *VectorDB) Search(ctx context.Context, queryEmbedding []float32, topK int) ([]SearchResult, error) {
	if global.VectorDB == nil {
		return nil, fmt.Errorf("向量数据库客户端未初始化")
	}

	// 1. 获取集合
	col, err := global.VectorDB.GetOrCreateCollection(ctx, d.CollectionName)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("获取向量集合 '%s' 失败: %w", d.CollectionName, err)
	}

	if topK == 0 {
		topK = 1
	}

	// 2. 执行向量查询
	qr, err := col.Query(
		ctx,
		chroma.WithQueryEmbeddings(embeddings.NewEmbeddingFromFloat32(queryEmbedding)),
		chroma.WithNResults(topK),
		chroma.WithInclude(chroma.IncludeMetadatas, chroma.IncludeDistances),
	)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("在向量数据库中查询失败: %w", err)
	}

	// 3. 解析并返回结果
	if qr.CountGroups() == 0 {
		return nil, sql.ErrNoRows
	}

	distancesGroups := qr.GetDistancesGroups()
	metadatasGroups := qr.GetMetadatasGroups()

	// 查询结果按查询向量分组，每组内的结果数量由 WithNResults 决定
	if len(distancesGroups) < 1 || len(metadatasGroups) < 1 {
		return nil, sql.ErrNoRows
	}

	distances := distancesGroups[0]
	metadatas := metadatasGroups[0]

	if len(distances) == 0 || len(metadatas) == 0 {
		return nil, sql.ErrNoRows
	}

	var results []SearchResult
	for i := range distances {
		distance := distances[i]
		metadata := metadatas[i]

		answer, ok := metadata.GetString(VectorMetadataKeyAnswer)
		if !ok {
			global.Log.Warnf("无法从元数据中解析回答: %v", metadata)
			continue
		}

		question, ok := metadata.GetString(VectorMetadataKeyQuestion)
		if !ok {
			global.Log.Warnf("无法从元数据中解析问题: %v", metadata)
			// 即使没有问题，答案本身仍然有用，因此不 'continue'
			question = ""
		}

		var sourceID int64
		sourceIDFloat, ok := metadata.GetFloat(VectorMetadataKeySourceID)
		if !ok {
			global.Log.Warnf("无法从元数据中解析 source_id: %v", metadata)
			// 同样，不中断流程
		} else {
			sourceID = int64(sourceIDFloat)
		}

		// Chroma返回的是距离（如L2距离），值越小越相似。
		// 将其转换为一个0到1之间的相似度分数，值越大越相似。
		similarity := float32(1.0 / (1.0 + distance))

		results = append(results, SearchResult{
			Question:   question,
			Answer:     answer,
			Similarity: similarity,
			SourceID:   sourceID,
		})
	}

	if len(results) == 0 {
		return nil, sql.ErrNoRows
	}

	return results, nil
}

func (d *VectorDB) DeleteByIDs(ctx context.Context, ids []string) (int, error) {
	if global.VectorDB == nil {
		return 0, fmt.Errorf("向量数据库客户端未初始化")
	}
	return global.VectorDB.DeleteByIDs(ctx, d.CollectionName, ids)
}
