package vector

import (
	"context"
	chroma "github.com/amikos-tech/chroma-go/pkg/api/v2"
)

// Document 是一个通用的向量文档结构体，用于在应用内部传递数据
type Document struct {
	ID        string
	Metadata  map[string]any
	Embedding []float32
}

// Service 定义了向量数据库服务的接口，封装了底层客户端
type Service interface {
	Heartbeat(ctx context.Context) error
	Close() error
	GetOrCreateCollection(ctx context.Context, name string) (chroma.Collection, error)
	// 批量插入或更新文档到指定的集合中
	Upsert(ctx context.Context, collectionName string, documents []Document) error
	// 根据ID批量删除文档
	DeleteByIDs(ctx context.Context, collectionName string, ids []string) (int, error)
}
