package user

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/service/common"
)

type VectorService interface {
	// 在向量数据库中搜索与查询最相似的文档。
	Search(ctx context.Context, query string) ([]dao.SearchResult, error)
}

type vectorService struct {
	alert common.AlertService
}

func NewVectorService(alert common.AlertService) VectorService {
	return &vectorService{
		alert: alert,
	}
}

func (s *vectorService) Search(ctx context.Context, query string) ([]dao.SearchResult, error) {
	if global.VectorDB == nil || global.EmbeddingService == nil {
		return nil, nil
	}

	embedCtx, cancel := context.WithTimeout(ctx, time.Duration(global.Config().LLMEmbedding.Timeout)*time.Second)
	defer cancel()
	queryEmbeddings, err := global.EmbeddingService.CreateEmbeddings(embedCtx, []string{query})
	if err != nil {
		return nil, fmt.Errorf("为查询文本创建向量失败: %w", err)
	}
	if len(queryEmbeddings) == 0 {
		return nil, nil
	}

	// 将生成的向量传入 DAO
	results, err := dao.App.VectorDB.Search(ctx, queryEmbeddings[0], global.Config().Ai.VectorSearchTopK, global.Config().Ai.VectorSearchMinSimilarity)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, context.Canceled) {
			return nil, nil
		}
		s.alert.SendAlert(ctx, "vector_db_down", fmt.Sprintf("🚨 向量数据库查询失败(可能离线)，语义检索已降级: %v", err), 5*time.Minute)
		return nil, err
	}
	return results, nil
}
