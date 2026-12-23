package llm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/callbacks"
	einoembedding "github.com/cloudwego/eino/components/embedding"
	"github.com/cloudwego/eino/components/indexer"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/prompt"
	"github.com/cloudwego/eino/components/retriever"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	ucb "github.com/cloudwego/eino/utils/callbacks"
	"github.com/sirupsen/logrus"
	internalembedding "github.com/twbworld/agent/internal/embedding"
)

const (
	defaultAlertCooldown      = 5 * time.Minute
	defaultSlowToolThreshold  = 3 * time.Second
	defaultSlowGraphThreshold = 15 * time.Second
)

// AlertSender 定义异常告警发送接口，解耦底层组件与业务告警实现
type AlertSender interface {
	SendAlert(ctx context.Context, key, message string, cooldown time.Duration)
}

// ObservabilityProvider 定义可观测性指标快照读取接口，便于路由层解耦注入
type ObservabilityProvider interface {
	Stats() ObservabilityStats
}

// ObservabilityStats 记录 Eino 组件累计可观测性指标快照
type ObservabilityStats struct {
	ModelCalls        int64         `json:"model_calls"`
	ModelErrors       int64         `json:"model_errors"`
	ModelDuration     time.Duration `json:"model_duration"`
	PromptCalls       int64         `json:"prompt_calls"`
	PromptErrors      int64         `json:"prompt_errors"`
	PromptDuration    time.Duration `json:"prompt_duration"`
	ToolCalls         int64         `json:"tool_calls"`
	ToolErrors        int64         `json:"tool_errors"`
	ToolSlowCalls     int64         `json:"tool_slow_calls"`
	ToolDuration      time.Duration `json:"tool_duration"`
	EmbeddingCalls    int64         `json:"embedding_calls"`
	EmbeddingErrors   int64         `json:"embedding_errors"`
	EmbeddingDuration time.Duration `json:"embedding_duration"`
	EmbeddingTokens   int64         `json:"embedding_tokens"`
	RetrieverCalls    int64         `json:"retriever_calls"`
	RetrieverErrors   int64         `json:"retriever_errors"`
	RetrieverDuration time.Duration `json:"retriever_duration"`
	IndexerCalls      int64         `json:"indexer_calls"`
	IndexerErrors     int64         `json:"indexer_errors"`
	IndexerDuration   time.Duration `json:"indexer_duration"`
	PromptTokens      int64         `json:"prompt_tokens"`
	CachedTokens      int64         `json:"cached_tokens"`
	CompletionTokens  int64         `json:"completion_tokens"`
	TotalTokens       int64         `json:"total_tokens"`
}

type (
	modelStartTimeKey  struct{}
	promptStartTimeKey struct{}
	toolMetaKey        struct{}
	embeddingMetaKey   struct{}
	retrieverMetaKey   struct{}
	indexerMetaKey     struct{}
	graphMetaKey       struct{}
)

type modelCallMeta struct {
	startTime time.Time
	model     string
	delegated *atomic.Bool // 标记是否已委派给内层真实模型调用，防止 ADK/Compose 外层节点重复计数
}

type componentCallMeta struct {
	startTime time.Time
	name      string
	typ       string
}

type graphCallMeta struct {
	startTime time.Time
	name      string
}

// Observability 统一封装 Eino 全局回调切面与原子指标统计
type Observability struct {
	log               *logrus.Logger
	alert             AlertSender
	handler           callbacks.Handler
	modelCalls        atomic.Int64
	modelErrors       atomic.Int64
	modelDuration     atomic.Int64
	promptCalls       atomic.Int64
	promptErrors      atomic.Int64
	promptDuration    atomic.Int64
	toolCalls         atomic.Int64
	toolErrors        atomic.Int64
	toolSlowCalls     atomic.Int64
	toolDuration      atomic.Int64
	embeddingCalls    atomic.Int64
	embeddingErrors   atomic.Int64
	embeddingDuration atomic.Int64
	embeddingTokens   atomic.Int64
	retrieverCalls    atomic.Int64
	retrieverErrors   atomic.Int64
	retrieverDuration atomic.Int64
	indexerCalls      atomic.Int64
	indexerErrors     atomic.Int64
	indexerDuration   atomic.Int64
	promptTokens      atomic.Int64
	cachedTokens      atomic.Int64
	completionTokens  atomic.Int64
	totalTokens       atomic.Int64
}

// NewObservability 初始化可观测性切面实例
func NewObservability(log *logrus.Logger, alert AlertSender) *Observability {
	o := &Observability{
		log:   log,
		alert: alert,
	}
	o.handler = o.buildHandler()
	return o
}

// NewObservabilityHandler 构建可直接注入 AppendGlobalHandlers 的全局 Handler
func NewObservabilityHandler(log *logrus.Logger, alert AlertSender) callbacks.Handler {
	return NewObservability(log, alert).Handler()
}

// Handler 返回 Eino callbacks.Handler
func (o *Observability) Handler() callbacks.Handler {
	return o.handler
}

// Stats 返回累计调用与 Token 消耗快照
func (o *Observability) Stats() ObservabilityStats {
	return ObservabilityStats{
		ModelCalls:        o.modelCalls.Load(),
		ModelErrors:       o.modelErrors.Load(),
		ModelDuration:     time.Duration(o.modelDuration.Load()),
		PromptCalls:       o.promptCalls.Load(),
		PromptErrors:      o.promptErrors.Load(),
		PromptDuration:    time.Duration(o.promptDuration.Load()),
		ToolCalls:         o.toolCalls.Load(),
		ToolErrors:        o.toolErrors.Load(),
		ToolSlowCalls:     o.toolSlowCalls.Load(),
		ToolDuration:      time.Duration(o.toolDuration.Load()),
		EmbeddingCalls:    o.embeddingCalls.Load(),
		EmbeddingErrors:   o.embeddingErrors.Load(),
		EmbeddingDuration: time.Duration(o.embeddingDuration.Load()),
		EmbeddingTokens:   o.embeddingTokens.Load(),
		RetrieverCalls:    o.retrieverCalls.Load(),
		RetrieverErrors:   o.retrieverErrors.Load(),
		RetrieverDuration: time.Duration(o.retrieverDuration.Load()),
		IndexerCalls:      o.indexerCalls.Load(),
		IndexerErrors:     o.indexerErrors.Load(),
		IndexerDuration:   time.Duration(o.indexerDuration.Load()),
		PromptTokens:      o.promptTokens.Load(),
		CachedTokens:      o.cachedTokens.Load(),
		CompletionTokens:  o.completionTokens.Load(),
		TotalTokens:       o.totalTokens.Load(),
	}
}

func (o *Observability) buildHandler() callbacks.Handler {
	return ucb.NewHandlerHelper().
		ChatModel(&ucb.ModelCallbackHandler{
			OnStart: func(ctx context.Context, info *callbacks.RunInfo, input *model.CallbackInput) context.Context {
				// 若外层已开启计时，标记其委派给内层真实调用（含 Retry/Failover 各次尝试），避免重复统计
				if parent, ok := ctx.Value(modelStartTimeKey{}).(modelCallMeta); ok && parent.delegated != nil {
					parent.delegated.Store(true)
				}
				role, modelName := resolveModelMeta(info, "")
				var msgCount, toolCount int
				if input != nil {
					msgCount = len(input.Messages)
					toolCount = len(input.Tools)
					if input.Config != nil && input.Config.Model != "" {
						modelName = input.Config.Model
					}
				}
				if o.log != nil {
					o.log.Debugf("[Eino][ChatModel] 开始调用 role=%s model=%s messages=%d tools=%d", role, modelName, msgCount, toolCount)
				}
				return context.WithValue(ctx, modelStartTimeKey{}, modelCallMeta{
					startTime: time.Now(),
					model:     modelName,
					delegated: &atomic.Bool{},
				})
			},
			OnEnd: func(ctx context.Context, info *callbacks.RunInfo, output *model.CallbackOutput) context.Context {
				meta, _ := ctx.Value(modelStartTimeKey{}).(modelCallMeta)
				if meta.delegated != nil && meta.delegated.Load() {
					return ctx
				}
				var modelName string
				var toolCount int
				if output != nil {
					if output.Config != nil {
						modelName = output.Config.Model
					}
					if output.Message != nil {
						toolCount = len(output.Message.ToolCalls)
					}
				}
				o.recordModelEnd(meta, info, modelName, toolCount, extractTokenUsage(output))
				return ctx
			},
			OnEndWithStreamOutput: func(ctx context.Context, info *callbacks.RunInfo, output *schema.StreamReader[*model.CallbackOutput]) context.Context {
				meta, _ := ctx.Value(modelStartTimeKey{}).(modelCallMeta)
				if meta.delegated != nil && meta.delegated.Load() {
					if output != nil {
						output.Close()
					}
					return ctx
				}
				if output == nil {
					o.recordModelEnd(meta, info, "", 0, nil)
					return ctx
				}
				// 异步消费并关闭流副本，避免阻塞主链路或引发 goroutine/内存泄漏
				go func() {
					defer func() {
						if p := recover(); p != nil && o.log != nil {
							o.log.Errorf("[Eino][ChatModel] 流式回调统计 panic: %v", p)
						}
						output.Close()
					}()

					var (
						modelName string
						toolCount int
						lastUsage *model.TokenUsage
					)
					for {
						chunk, err := output.Recv()
						if err != nil {
							if errors.Is(err, io.EOF) {
								o.recordModelEnd(meta, info, modelName, toolCount, lastUsage)
								return
							}
							o.recordModelError(ctx, meta, info, err)
							return
						}
						if chunk == nil {
							continue
						}
						if chunk.Config != nil && chunk.Config.Model != "" {
							modelName = chunk.Config.Model
						}
						if chunk.Message != nil && len(chunk.Message.ToolCalls) > 0 {
							toolCount += len(chunk.Message.ToolCalls)
						}
						if u := extractTokenUsage(chunk); u != nil && (u.TotalTokens > 0 || u.PromptTokens > 0 || u.CompletionTokens > 0) {
							lastUsage = u
						}
					}
				}()
				return ctx
			},
			OnError: func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
				if err == nil {
					return ctx
				}
				meta, _ := ctx.Value(modelStartTimeKey{}).(modelCallMeta)
				if err == nil || (meta.delegated != nil && meta.delegated.Load()) {
					return ctx
				}
				o.recordModelError(ctx, meta, info, err)
				return ctx
			},
		}).
		Prompt(&ucb.PromptCallbackHandler{
			OnStart: func(ctx context.Context, info *callbacks.RunInfo, input *prompt.CallbackInput) context.Context {
				varCount := 0
				if input != nil {
					varCount = len(input.Variables)
				}
				if o.log != nil {
					o.log.Debugf("[Eino][ChatTemplate] 开始渲染 name=%s vars=%d", resolvePromptName(info), varCount)
				}
				return context.WithValue(ctx, promptStartTimeKey{}, time.Now())
			},
			OnEnd: func(ctx context.Context, info *callbacks.RunInfo, output *prompt.CallbackOutput) context.Context {
				startTime, _ := ctx.Value(promptStartTimeKey{}).(time.Time)
				duration := durationFrom(startTime)
				o.promptCalls.Add(1)
				o.promptDuration.Add(int64(duration))

				msgCount := 0
				if output != nil {
					msgCount = len(output.Result)
				}
				if o.log != nil {
					o.log.Debugf("[Eino][ChatTemplate] 渲染完成 name=%s 耗时=%s messages=%d", resolvePromptName(info), duration, msgCount)
				}
				return ctx
			},
			OnError: func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
				if err == nil {
					return ctx
				}
				startTime, _ := ctx.Value(promptStartTimeKey{}).(time.Time)
				duration := durationFrom(startTime)
				name := resolvePromptName(info)

				if isCanceled(ctx, err) {
					if o.log != nil {
						o.log.Debugf("[Eino][ChatTemplate] 渲染已取消 name=%s 耗时=%s", name, duration)
					}
					return ctx
				}

				o.promptErrors.Add(1)
				o.promptDuration.Add(int64(duration))
				if o.log != nil {
					o.log.Errorf("[Eino][ChatTemplate] 渲染异常 name=%s 耗时=%s err=%v", name, duration, err)
				}
				o.sendAlert(ctx, "prompt_format_"+name, fmt.Sprintf("🚨 Prompt模板渲染异常 [%s]: %v", name, err))
				return ctx
			},
		}).
		Tool(&ucb.ToolCallbackHandler{
			OnStart: func(ctx context.Context, info *callbacks.RunInfo, input *tool.CallbackInput) context.Context {
				name, typ := resolveComponentMeta(info, "", "")
				var args string
				if input != nil {
					args = input.ArgumentsInJSON
				}
				if o.log != nil {
					o.log.Debugf("[Eino][Tool] 开始调用 name=%s type=%s args=%s", name, typ, args)
				}
				return context.WithValue(ctx, toolMetaKey{}, componentCallMeta{
					startTime: time.Now(),
					name:      name,
					typ:       typ,
				})
			},
			OnEnd: func(ctx context.Context, info *callbacks.RunInfo, output *tool.CallbackOutput) context.Context {
				meta, _ := ctx.Value(toolMetaKey{}).(componentCallMeta)
				respSize := 0
				if output != nil {
					respSize = len(output.Response)
				}
				o.recordToolEnd(meta, info, respSize)
				return ctx
			},
			OnEndWithStreamOutput: func(ctx context.Context, info *callbacks.RunInfo, output *schema.StreamReader[*tool.CallbackOutput]) context.Context {
				meta, _ := ctx.Value(toolMetaKey{}).(componentCallMeta)
				if output == nil {
					o.recordToolEnd(meta, info, 0)
					return ctx
				}
				go func() {
					defer func() {
						if p := recover(); p != nil && o.log != nil {
							o.log.Errorf("[Eino][Tool] 流式回调统计 panic: %v", p)
						}
						output.Close()
					}()

					var respSize int
					for {
						chunk, err := output.Recv()
						if err != nil {
							if errors.Is(err, io.EOF) {
								o.recordToolEnd(meta, info, respSize)
								return
							}
							o.recordToolError(ctx, meta, info, err)
							return
						}
						if chunk != nil {
							respSize += len(chunk.Response)
						}
					}
				}()
				return ctx
			},
			OnError: func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
				if err == nil {
					return ctx
				}
				meta, _ := ctx.Value(toolMetaKey{}).(componentCallMeta)
				o.recordToolError(ctx, meta, info, err)
				return ctx
			},
		}).
		Embedding(&ucb.EmbeddingCallbackHandler{
			OnStart: func(ctx context.Context, info *callbacks.RunInfo, input *einoembedding.CallbackInput) context.Context {
				var modelName string
				var textCount int
				if input != nil {
					textCount = len(input.Texts)
					if input.Config != nil {
						modelName = input.Config.Model
					}
				}
				name, modelName := resolveComponentMeta(info, "", modelName)
				if o.log != nil {
					o.log.Debugf("[Eino][Embedding] 开始向量化 name=%s model=%s texts=%d", name, modelName, textCount)
				}
				return context.WithValue(ctx, embeddingMetaKey{}, modelCallMeta{
					startTime: time.Now(),
					model:     modelName,
				})
			},
			OnEnd: func(ctx context.Context, info *callbacks.RunInfo, output *einoembedding.CallbackOutput) context.Context {
				meta, _ := ctx.Value(embeddingMetaKey{}).(modelCallMeta)
				duration := durationFrom(meta.startTime)
				o.embeddingCalls.Add(1)
				o.embeddingDuration.Add(int64(duration))

				var modelName string
				var vecCount, dim int
				var usage *einoembedding.TokenUsage
				if output != nil {
					vecCount = len(output.Embeddings)
					if vecCount > 0 {
						dim = len(output.Embeddings[0])
					}
					if output.Config != nil {
						modelName = output.Config.Model
					}
					usage = output.TokenUsage
				}
				name, modelName := resolveComponentMeta(info, "", cmp.Or(modelName, meta.model))
				if usage != nil {
					tokens := cmp.Or(usage.TotalTokens, usage.PromptTokens)
					o.embeddingTokens.Add(int64(tokens))
					if o.log != nil {
						o.log.Debugf("[Eino][Embedding] 向量化完成 name=%s model=%s 耗时=%s vectors=%d dim=%d tokens(prompt=%d, total=%d)",
							name, modelName, duration, vecCount, dim, usage.PromptTokens, tokens)
					}
				} else if o.log != nil {
					o.log.Debugf("[Eino][Embedding] 向量化完成 name=%s model=%s 耗时=%s vectors=%d dim=%d tokens=unknown",
						name, modelName, duration, vecCount, dim)
				}
				return ctx
			},
			OnError: func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
				if err == nil {
					return ctx
				}
				meta, _ := ctx.Value(embeddingMetaKey{}).(modelCallMeta)
				duration := durationFrom(meta.startTime)
				name, modelName := resolveComponentMeta(info, "", meta.model)

				if isCanceled(ctx, err) {
					if o.log != nil {
						o.log.Debugf("[Eino][Embedding] 向量化已取消 name=%s model=%s 耗时=%s", name, modelName, duration)
					}
					return ctx
				}

				o.embeddingErrors.Add(1)
				o.embeddingDuration.Add(int64(duration))
				if o.log != nil {
					o.log.Errorf("[Eino][Embedding] 向量化异常 name=%s model=%s 耗时=%s err=%v", name, modelName, duration, err)
				}
				o.sendAlert(ctx, "embedding_down", fmt.Sprintf("🚨 Embedding向量化服务宕机/不可用 [model=%s]: %v", modelName, err))
				return ctx
			},
		}).
		Retriever(&ucb.RetrieverCallbackHandler{
			OnStart: func(ctx context.Context, info *callbacks.RunInfo, input *retriever.CallbackInput) context.Context {
				name, typ := resolveComponentMeta(info, "", "")
				var topK int
				var threshold float64
				if input != nil {
					topK = input.TopK
					if input.ScoreThreshold != nil {
						threshold = *input.ScoreThreshold
					}
				}
				if o.log != nil {
					o.log.Debugf("[Eino][Retriever] 开始检索 name=%s type=%s topK=%d threshold=%.2f", name, typ, topK, threshold)
				}
				return context.WithValue(ctx, retrieverMetaKey{}, componentCallMeta{
					startTime: time.Now(),
					name:      name,
					typ:       typ,
				})
			},
			OnEnd: func(ctx context.Context, info *callbacks.RunInfo, output *retriever.CallbackOutput) context.Context {
				meta, _ := ctx.Value(retrieverMetaKey{}).(componentCallMeta)
				duration := durationFrom(meta.startTime)
				o.retrieverCalls.Add(1)
				o.retrieverDuration.Add(int64(duration))

				name, typ := resolveComponentMeta(info, meta.name, meta.typ)
				docCount := 0
				var scores []float64
				if output != nil {
					docCount = len(output.Docs)
					if docCount > 0 {
						scores = make([]float64, 0, docCount)
						for _, doc := range output.Docs {
							if doc != nil {
								scores = append(scores, doc.Score())
							}
						}
					}
				}
				if o.log != nil {
					o.log.Debugf("[Eino][Retriever] 检索完成 name=%s type=%s 耗时=%s docs=%d scores=%s",
						name, typ, duration, docCount, formatScores(scores))
				}
				return ctx
			},
			OnError: func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
				if err == nil {
					return ctx
				}
				meta, _ := ctx.Value(retrieverMetaKey{}).(componentCallMeta)
				duration := durationFrom(meta.startTime)
				name, typ := resolveComponentMeta(info, meta.name, meta.typ)

				if isCanceled(ctx, err) {
					if o.log != nil {
						o.log.Debugf("[Eino][Retriever] 检索已取消 name=%s type=%s 耗时=%s", name, typ, duration)
					}
					return ctx
				}

				o.retrieverErrors.Add(1)
				o.retrieverDuration.Add(int64(duration))
				if o.log != nil {
					o.log.Errorf("[Eino][Retriever] 检索异常 name=%s type=%s 耗时=%s err=%v", name, typ, duration, err)
				}
				// Embedding 下游失败已在 Embedding 切面告警，避免误报向量库宕机
				if !errors.Is(err, internalembedding.ErrEmbeddingDown) {
					o.sendAlert(ctx, "vector_db_down", fmt.Sprintf("🚨 向量数据库查询失败(可能离线) [name=%s, type=%s]: %v", name, typ, err))
				}
				return ctx
			},
		}).
		Indexer(&ucb.IndexerCallbackHandler{
			OnStart: func(ctx context.Context, info *callbacks.RunInfo, input *indexer.CallbackInput) context.Context {
				name, typ := resolveComponentMeta(info, "", "")
				docCount := 0
				if input != nil {
					docCount = len(input.Docs)
				}
				if o.log != nil {
					o.log.Debugf("[Eino][Indexer] 开始写入索引 name=%s type=%s docs=%d", name, typ, docCount)
				}
				return context.WithValue(ctx, indexerMetaKey{}, componentCallMeta{
					startTime: time.Now(),
					name:      name,
					typ:       typ,
				})
			},
			OnEnd: func(ctx context.Context, info *callbacks.RunInfo, output *indexer.CallbackOutput) context.Context {
				meta, _ := ctx.Value(indexerMetaKey{}).(componentCallMeta)
				duration := durationFrom(meta.startTime)
				o.indexerCalls.Add(1)
				o.indexerDuration.Add(int64(duration))

				name, typ := resolveComponentMeta(info, meta.name, meta.typ)
				idCount := 0
				if output != nil {
					idCount = len(output.IDs)
				}
				if o.log != nil {
					o.log.Debugf("[Eino][Indexer] 索引写入完成 name=%s type=%s 耗时=%s ids=%d", name, typ, duration, idCount)
				}
				return ctx
			},
			OnError: func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
				if err == nil {
					return ctx
				}
				meta, _ := ctx.Value(indexerMetaKey{}).(componentCallMeta)
				duration := durationFrom(meta.startTime)
				name, typ := resolveComponentMeta(info, meta.name, meta.typ)

				if isCanceled(ctx, err) {
					if o.log != nil {
						o.log.Debugf("[Eino][Indexer] 索引写入已取消 name=%s type=%s 耗时=%s", name, typ, duration)
					}
					return ctx
				}

				o.indexerErrors.Add(1)
				o.indexerDuration.Add(int64(duration))
				if o.log != nil {
					o.log.Errorf("[Eino][Indexer] 索引写入异常 name=%s type=%s 耗时=%s err=%v", name, typ, duration, err)
				}
				if !errors.Is(err, internalembedding.ErrEmbeddingDown) {
					o.sendAlert(ctx, "vector_db_down", fmt.Sprintf("🚨 向量数据库写入失败(可能离线) [name=%s, type=%s]: %v", name, typ, err))
				}
				return ctx
			},
		}).
		Graph(o.buildGraphHandler()).Handler()
}

func resolveComponentMeta(info *callbacks.RunInfo, fallbackName, fallbackType string) (name, typ string) {
	if info != nil {
		name = cmp.Or(info.Name, fallbackName, info.Type)
		typ = cmp.Or(info.Type, fallbackType)
	} else {
		name = cmp.Or(fallbackName, fallbackType)
		typ = fallbackType
	}
	return cmp.Or(name, "unknown"), cmp.Or(typ, "unknown")
}

func (o *Observability) sendAlert(ctx context.Context, key, message string) {
	if o.alert == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// 脱离上游超时/取消状态，避免组件超时导致 Redis 防抖冷却写入失败
	alertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	o.alert.SendAlert(alertCtx, key, message, defaultAlertCooldown)
}

func extractTokenUsage(output *model.CallbackOutput) *model.TokenUsage {
	if output == nil {
		return nil
	}
	if output.TokenUsage != nil {
		return output.TokenUsage
	}
	if output.Message != nil && output.Message.ResponseMeta != nil && output.Message.ResponseMeta.Usage != nil {
		u := output.Message.ResponseMeta.Usage
		return &model.TokenUsage{
			PromptTokens: u.PromptTokens,
			PromptTokenDetails: model.PromptTokenDetails{
				CachedTokens: u.PromptTokenDetails.CachedTokens,
			},
			CompletionTokens: u.CompletionTokens,
			TotalTokens:      u.TotalTokens,
		}
	}
	return nil
}

func resolveModelMeta(info *callbacks.RunInfo, fallbackModel string) (role, modelName string) {
	if info != nil {
		role = info.Name
		modelName = cmp.Or(fallbackModel, info.Type)
	} else {
		modelName = fallbackModel
	}
	return cmp.Or(role, "unknown"), cmp.Or(modelName, "unknown")
}

func resolvePromptName(info *callbacks.RunInfo) string {
	if info == nil {
		return "unknown"
	}
	return cmp.Or(info.Name, info.Type, "unknown")
}

func durationFrom(start time.Time) time.Duration {
	if start.IsZero() {
		return 0
	}
	return time.Since(start)
}

func isCanceled(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled))
}

func (o *Observability) recordModelEnd(meta modelCallMeta, info *callbacks.RunInfo, modelName string, toolCount int, usage *model.TokenUsage) {
	duration := durationFrom(meta.startTime)
	o.modelCalls.Add(1)
	o.modelDuration.Add(int64(duration))

	role, resolvedModel := resolveModelMeta(info, cmp.Or(modelName, meta.model))
	if usage != nil {
		o.promptTokens.Add(int64(usage.PromptTokens))
		o.cachedTokens.Add(int64(usage.PromptTokenDetails.CachedTokens))
		o.completionTokens.Add(int64(usage.CompletionTokens))
		o.totalTokens.Add(int64(usage.TotalTokens))
		if o.log != nil {
			o.log.Infof("[Eino][ChatModel] 调用完成 role=%s model=%s 耗时=%s tools=%d tokens(prompt=%d, cached=%d, completion=%d, total=%d)",
				role, resolvedModel, duration, toolCount,
				usage.PromptTokens, usage.PromptTokenDetails.CachedTokens, usage.CompletionTokens, usage.TotalTokens)
		}
		return
	}
	if o.log != nil {
		o.log.Infof("[Eino][ChatModel] 调用完成 role=%s model=%s 耗时=%s tools=%d tokens=unknown",
			role, resolvedModel, duration, toolCount)
	}
}

func (o *Observability) recordModelError(ctx context.Context, meta modelCallMeta, info *callbacks.RunInfo, err error) {
	duration := durationFrom(meta.startTime)
	role, modelName := resolveModelMeta(info, meta.model)

	// 主动取消（如新消息顶替旧任务）属于正常业务流转，不计入异常也不触发告警
	if isCanceled(ctx, err) {
		if o.log != nil {
			o.log.Debugf("[Eino][ChatModel] 调用已取消 role=%s model=%s 耗时=%s", role, modelName, duration)
		}
		return
	}

	o.modelErrors.Add(1)
	o.modelDuration.Add(int64(duration))
	if o.log != nil {
		o.log.Errorf("[Eino][ChatModel] 调用异常 role=%s model=%s 耗时=%s err=%v", role, modelName, duration, err)
	}
	o.sendAlert(ctx, "llm_down", fmt.Sprintf("🚨 LLM服务异常 [role=%s, model=%s]: %v", role, modelName, err))
}

func (o *Observability) recordToolEnd(meta componentCallMeta, info *callbacks.RunInfo, respSize int) {
	duration := durationFrom(meta.startTime)
	o.toolCalls.Add(1)
	o.toolDuration.Add(int64(duration))

	name, typ := resolveComponentMeta(info, meta.name, meta.typ)
	if duration > defaultSlowToolThreshold {
		o.toolSlowCalls.Add(1)
		if o.log != nil {
			o.log.Warnf("[Eino][Tool] 调用耗时过长(慢调用) name=%s type=%s 耗时=%s size=%d bytes", name, typ, duration, respSize)
		}
	} else if o.log != nil {
		o.log.Debugf("[Eino][Tool] 调用完成 name=%s type=%s 耗时=%s size=%d bytes", name, typ, duration, respSize)
	}
}

func (o *Observability) recordToolError(ctx context.Context, meta componentCallMeta, info *callbacks.RunInfo, err error) {
	duration := durationFrom(meta.startTime)
	name, typ := resolveComponentMeta(info, meta.name, meta.typ)

	if isCanceled(ctx, err) {
		if o.log != nil {
			o.log.Debugf("[Eino][Tool] 调用已取消 name=%s type=%s 耗时=%s", name, typ, duration)
		}
		return
	}

	o.toolErrors.Add(1)
	o.toolDuration.Add(int64(duration))
	// 区分上游业务错误（如商品下架/单号不存在）与真实通道故障，避免告警风暴
	if strings.Contains(err.Error(), "[工具响应错误]") {
		if o.log != nil {
			o.log.Warnf("[Eino][Tool] 响应业务错误 name=%s type=%s 耗时=%s err=%v", name, typ, duration, err)
		}
		return
	}
	if o.log != nil {
		o.log.Errorf("[Eino][Tool] 调用异常 name=%s type=%s 耗时=%s err=%v", name, typ, duration, err)
	}
	o.sendAlert(ctx, "tool_down_"+typ, fmt.Sprintf("🚨 工具调用异常 [%s.%s]: %v", typ, name, err))
}

func formatScores(scores []float64) string {
	if len(scores) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.Grow(len(scores)*8 + 2)
	b.WriteByte('[')
	for i, s := range scores {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%.4f", s)
	}
	b.WriteByte(']')
	return b.String()
}

func (o *Observability) buildGraphHandler() callbacks.Handler {
	onStart := func(ctx context.Context, info *callbacks.RunInfo) context.Context {
		name := resolveGraphName(info, "")
		if o.log != nil {
			o.log.Debugf("[Eino][Graph] 开始执行 name=%s", name)
		}
		return context.WithValue(ctx, graphMetaKey{}, graphCallMeta{
			startTime: time.Now(),
			name:      name,
		})
	}

	return callbacks.NewHandlerBuilder().
		OnStartFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackInput) context.Context {
			return onStart(ctx, info)
		}).
		OnStartWithStreamInputFn(func(ctx context.Context, info *callbacks.RunInfo, input *schema.StreamReader[callbacks.CallbackInput]) context.Context {
			if input != nil {
				input.Close()
			}
			return onStart(ctx, info)
		}).
		OnEndFn(func(ctx context.Context, info *callbacks.RunInfo, _ callbacks.CallbackOutput) context.Context {
			meta, _ := ctx.Value(graphMetaKey{}).(graphCallMeta)
			o.recordGraphEnd(meta, info)
			return ctx
		}).
		OnEndWithStreamOutputFn(func(ctx context.Context, info *callbacks.RunInfo, output *schema.StreamReader[callbacks.CallbackOutput]) context.Context {
			meta, _ := ctx.Value(graphMetaKey{}).(graphCallMeta)
			if output == nil {
				o.recordGraphEnd(meta, info)
				return ctx
			}
			// 异步消费流副本并关闭，避免阻塞主链路或泄漏流资源
			go func() {
				defer func() {
					if p := recover(); p != nil && o.log != nil {
						o.log.Errorf("[Eino][Graph] 流式回调统计 panic: %v", p)
					}
					output.Close()
				}()

				for {
					if _, err := output.Recv(); err != nil {
						if errors.Is(err, io.EOF) {
							o.recordGraphEnd(meta, info)
							return
						}
						o.recordGraphError(ctx, meta, info, err)
						return
					}
				}
			}()
			return ctx
		}).
		OnErrorFn(func(ctx context.Context, info *callbacks.RunInfo, err error) context.Context {
			if err == nil {
				return ctx
			}
			meta, _ := ctx.Value(graphMetaKey{}).(graphCallMeta)
			o.recordGraphError(ctx, meta, info, err)
			return ctx
		}).
		Build()
}

func resolveGraphName(info *callbacks.RunInfo, fallback string) string {
	if info != nil {
		if name := cmp.Or(info.Name, fallback, string(info.Component)); name != "" {
			return name
		}
	}
	return cmp.Or(fallback, "unknown")
}

func (o *Observability) recordGraphEnd(meta graphCallMeta, info *callbacks.RunInfo) {
	duration := durationFrom(meta.startTime)
	name := resolveGraphName(info, meta.name)
	if o.log == nil {
		return
	}
	if duration > defaultSlowGraphThreshold {
		o.log.Warnf("[Eino][Graph] 执行耗时过长(慢执行) name=%s 耗时=%s", name, duration)
		return
	}
	o.log.Infof("[Eino][Graph] 执行完成 name=%s 耗时=%s", name, duration)
}

func (o *Observability) recordGraphError(ctx context.Context, meta graphCallMeta, info *callbacks.RunInfo, err error) {
	duration := durationFrom(meta.startTime)
	name := resolveGraphName(info, meta.name)
	if isCanceled(ctx, err) {
		if o.log != nil {
			o.log.Debugf("[Eino][Graph] 执行已取消 name=%s 耗时=%s", name, duration)
		}
		return
	}
	if o.log != nil {
		o.log.Errorf("[Eino][Graph] 执行异常 name=%s 耗时=%s err=%v", name, duration, err)
	}
}
