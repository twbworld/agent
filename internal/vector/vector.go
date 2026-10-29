package vector

import (
	"context"
)

// Document 通用向量文档模型
type Document struct {
	ID        string
	Metadata  map[string]any
	Embedding []float32
}

// SearchResult 向量检索归一化返回模型
type SearchResult struct {
	ID         string
	Metadata   map[string]any
	Similarity float32
}

// Service 向量数据库服务统一抽象接口
type Service interface {
	Heartbeat(ctx context.Context) error
	Close() error
	// Upsert 批量插入或更新文档
	Upsert(ctx context.Context, collectionName string, documents []Document) error
	// DeleteByIDs 批量根据业务ID删除
	DeleteByIDs(ctx context.Context, collectionName string, ids []string) (int, error)
	// Search 向量近邻查询
	Search(ctx context.Context, collectionName string, queryEmbedding []float32, limit *uint64, scoreThreshold *float32) ([]SearchResult, error)
	// GetAllIDs 获取全量文档 ID，用于过期审计清理
	GetAllIDs(ctx context.Context, collectionName string) ([]string, error)
}
