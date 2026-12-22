package embedding

import (
	"context"
	"errors"
	"fmt"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"

	einoembedding "github.com/cloudwego/eino/components/embedding"
)

var ErrEmbeddingDown = errors.New("Embedding向量化服务异常或不可用")

// Service 内嵌 Eino 标准 Embedder 接口，可直接注入 Indexer / Retriever 等组件
type Service interface {
	einoembedding.Embedder
}

type client struct {
	embedder einoembedding.Embedder
}

func NewClient(embedder einoembedding.Embedder) Service {
	return &client{
		embedder: embedder,
	}
}

func (c *client) GetType() string {
	if typer, ok := c.embedder.(components.Typer); ok {
		return typer.GetType()
	}
	return "OpenAI"
}

func (c *client) IsCallbacksEnabled() bool {
	return true
}

func (c *client) EmbedStrings(ctx context.Context, texts []string, opts ...einoembedding.Option) ([][]float64, error) {
	if c.embedder == nil || len(texts) == 0 {
		return nil, nil // 向量化服务未启用或输入为空，静默返回
	}

	manualCB := !components.IsCallbacksEnabled(c.embedder)
	cbCtx := ctx
	if manualCB {
		cbCtx = callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
			Type:      c.GetType(),
			Component: components.ComponentOfEmbedding,
		})
		cbCtx = callbacks.OnStart(cbCtx, &einoembedding.CallbackInput{Texts: texts})
	}

	vectors, err := c.embedder.EmbedStrings(cbCtx, texts, opts...)
	if err != nil {
		if manualCB {
			callbacks.OnError(cbCtx, err)
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrEmbeddingDown, err)
	}

	if len(vectors) != len(texts) {
		mismatchErr := fmt.Errorf("向量数据不匹配: expected %d, got %d", len(texts), len(vectors))
		if manualCB {
			callbacks.OnError(cbCtx, mismatchErr)
		}
		return nil, mismatchErr
	}

	if manualCB {
		callbacks.OnEnd(cbCtx, &einoembedding.CallbackOutput{Embeddings: vectors})
	}
	return vectors, nil
}
