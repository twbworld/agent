package user

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
)

type VectorService interface {
	// 在向量数据库中搜索与查询最相似的文档。
	Search(ctx context.Context, query string) ([]dao.SearchResult, error)
}

type vectorService struct{}

func NewVectorService() VectorService {
	return new(vectorService)
}

func (s *vectorService) Search(ctx context.Context, query string) ([]dao.SearchResult, error) {
	if global.EmbeddingService == nil {
		return nil, fmt.Errorf("向量化服务未初始化")
	}

	embedCtx, cancel := context.WithTimeout(ctx, time.Duration(global.Config().LLMEmbedding.Timeout)*time.Second)
	defer cancel()
	queryEmbeddings, err := global.EmbeddingService.CreateEmbeddings(embedCtx, []string{query})
	if err != nil {
		return nil, fmt.Errorf("为查询文本创建向量失败: %w", err)
	}
	if len(queryEmbeddings) == 0 {
		return nil, fmt.Errorf("未能为查询文本生成向量")
	}

	// 将生成的向量传入 DAO
	results, err := dao.App.VectorDB.Search(ctx, queryEmbeddings[0], int(global.Config().Ai.VectorSearchTopK))
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return results, nil
}
