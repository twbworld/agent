package vector

import (
	"context"
	"errors"
	"fmt"

	einoembedding "github.com/cloudwego/eino/components/embedding"
	einoindexer "github.com/cloudwego/eino/components/indexer"
	einoretriever "github.com/cloudwego/eino/components/retriever"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/model/enum"
)

var (
	ErrUnsupportedBackend = errors.New("不支持的向量数据库类型")
	ErrEmptyCollection    = errors.New("向量集合名称不能为空")
	ErrNilEmbedder        = errors.New("Embedding 服务未初始化")
)

// IndexerConfig 统一 Eino Indexer 组件构造参数，屏蔽后端建库与写入差异
type IndexerConfig struct {
	Collection string
	Embedder   einoembedding.Embedder
	VectorDim  int
	BatchSize  int
}

// Validate 校验 Indexer 构造参数
func (c IndexerConfig) Validate() error {
	if c.Collection == "" {
		return ErrEmptyCollection
	}
	if c.Embedder == nil {
		return ErrNilEmbedder
	}
	return nil
}

// RetrieverConfig 统一 Eino Retriever 组件构造参数，屏蔽后端检索差异
type RetrieverConfig struct {
	Collection     string
	Embedder       einoembedding.Embedder
	TopK           int
	ScoreThreshold *float64
	// ExcludeIDs 在检索阶段排除指定业务点 ID，避免更新时命中自身旧向量。
	ExcludeIDs []string
}

// Validate 校验 Retriever 构造参数
func (c RetrieverConfig) Validate() error {
	if c.Collection == "" {
		return ErrEmptyCollection
	}
	if c.Embedder == nil {
		return ErrNilEmbedder
	}
	return nil
}

// Service 向量数据库服务统一抽象接口：
// 对齐 Eino 原生 Indexer / Retriever 组件范式，并将集合维护与连接生命周期分离，便于扩展 Milvus/Redis/ES 等后端
type Service interface {
	Heartbeat(ctx context.Context) error
	Close() error

	// Indexer 创建绑定指定集合的 Eino Indexer 组件（可直接接入 compose 编排）
	Indexer(ctx context.Context, cfg IndexerConfig) (einoindexer.Indexer, error)
	// Retriever 创建绑定指定集合的 Eino Retriever 组件（可直接接入 compose 编排）
	Retriever(ctx context.Context, cfg RetrieverConfig) (einoretriever.Retriever, error)

	// DeleteByIDs 批量根据业务ID删除
	DeleteByIDs(ctx context.Context, collectionName string, ids []string) (int, error)
	// GetAllIDs 获取全量业务文档 ID，用于过期审计清理
	GetAllIDs(ctx context.Context, collectionName string) ([]string, error)
}

// NewService 根据向量数据库类型构造对应后端实例
func NewService(cfg config.VectorDB) (Service, error) {
	switch cfg.Type {
	case "", enum.VectorDBQdrant:
		return NewQdrantClient(cfg.Url, cfg.Auth)
	case enum.VectorDBMilvus, enum.VectorDBRedis, enum.VectorDBES:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedBackend, cfg.Type)
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedBackend, cfg.Type)
	}
}
