package vector

import (
	"context"

	einoembedding "github.com/cloudwego/eino/components/embedding"
	"github.com/cloudwego/eino/schema"
)

// UpsertRequest 统一文档写入请求，屏蔽底层向量库（Qdrant/Milvus/Redis/ES）差异
type UpsertRequest struct {
	Collection string
	Documents  []*schema.Document
	Embedder   einoembedding.Embedder
	BatchSize  int
	VectorDim  int
}

// SearchRequest 统一语义检索请求
type SearchRequest struct {
	Collection     string
	Query          string
	Embedder       einoembedding.Embedder
	TopK           int
	ScoreThreshold *float64
}

// Service 向量数据库服务统一抽象接口
// 写入与检索基于 Eino schema.Document + Embedder，便于后续无缝接入 Milvus、Redis、ES 等组件
type Service interface {
	Heartbeat(ctx context.Context) error
	Close() error
	// Upsert 批量插入或更新文档（由底层 Indexer 完成向量化与写入）
	Upsert(ctx context.Context, req UpsertRequest) ([]string, error)
	// Search 语义近邻查询（由底层 Retriever 完成查询向量化与检索）
	Search(ctx context.Context, req SearchRequest) ([]*schema.Document, error)
	// DeleteByIDs 批量根据业务ID删除
	DeleteByIDs(ctx context.Context, collectionName string, ids []string) (int, error)
	// GetAllIDs 获取全量业务文档 ID，用于过期审计清理
	GetAllIDs(ctx context.Context, collectionName string) ([]string, error)
}
