package user

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/embedding"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/model/enum"
	"github.com/twbworld/agent/utils"
)

const (
	nodeInit           = "init_state"
	nodeVectorSearch   = "vector_search"
	nodeFetchHistory   = "fetch_history"
	nodePrepareContext = "prepare_context"
	nodeTriage         = "triage"
	nodeReActAgent     = "react_agent"

	outputKeyVector  = "vector"
	outputKeyHistory = "history"
)

var errHistoryFetch = errors.New("获取会话历史失败")

type workflowAction uint8

const (
	workflowActionContinue workflowAction = iota
	workflowActionAbort
	workflowActionReply
	workflowActionTransfer
)

// WorkflowInput 定义纯 Eino 工作流的入参（通过 FetchHistory 闭包解耦 channel.Adapter）
type WorkflowInput struct {
	SessionID    string
	Content      string
	Sender       common.Sender
	FetchHistory func(ctx context.Context) ([]*schema.Message, error)
}

// WorkflowOutput 定义编排图的统一输出信封，由外层渠道层执行实际发送或转人工
type WorkflowOutput struct {
	Action           workflowAction
	Reply            string
	Intermediates    []*schema.Message
	TransferReason   enum.TransferToHuman
	TransferReply    string
	UseWithoutCancel bool
	ResetPending     bool
	Triage           *common.TriageResult
}

// workflowState 保存图执行期共享状态，替代隐式 context.WithValue 透传
type workflowState struct {
	Input           WorkflowInput
	VectorResults   []dao.SearchResult
	History         []*schema.Message
	RefDocs         []dao.SearchResult
	TriageQuestions []string
	Triage          *common.TriageResult
}

// buildWorkflowGraph 构建并编译客服 AI 主链路 DAG
func (s *chatService) buildWorkflowGraph() (compose.Runnable[WorkflowInput, WorkflowOutput], error) {
	g := compose.NewGraph[WorkflowInput, WorkflowOutput](
		compose.WithGenLocalState(func(_ context.Context) *workflowState {
			return &workflowState{}
		}),
	)

	// 入口状态写入节点：将只读入参沉淀到图状态，供后续并发/分支节点读取
	if err := g.AddLambdaNode(nodeInit,
		compose.InvokableLambda(func(ctx context.Context, in WorkflowInput) (WorkflowInput, error) {
			if err := compose.ProcessState(ctx, func(_ context.Context, st *workflowState) error {
				st.Input = in
				return nil
			}); err != nil {
				return WorkflowInput{}, err
			}
			return in, nil
		}),
	); err != nil {
		return nil, err
	}

	// 并发双路 I/O 节点，通过 OutputKey 汇聚为 map[string]any
	if err := g.AddLambdaNode(nodeVectorSearch,
		compose.InvokableLambda(s.runVectorSearchNode),
		compose.WithOutputKey(outputKeyVector),
	); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode(nodeFetchHistory,
		compose.InvokableLambda(s.runFetchHistoryNode),
		compose.WithOutputKey(outputKeyHistory),
	); err != nil {
		return nil, err
	}

	if err := g.AddLambdaNode(nodePrepareContext, compose.InvokableLambda(s.runPrepareContextNode)); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode(nodeTriage, compose.InvokableLambda(s.runTriageNode)); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode(nodeReActAgent, compose.InvokableLambda(s.runReActAgentNode)); err != nil {
		return nil, err
	}

	// 构建有向边与条件分支
	if err := g.AddEdge(compose.START, nodeInit); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeInit, nodeVectorSearch); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeInit, nodeFetchHistory); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeVectorSearch, nodePrepareContext); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeFetchHistory, nodePrepareContext); err != nil {
		return nil, err
	}

	if err := g.AddBranch(nodePrepareContext, compose.NewGraphBranch(
		func(_ context.Context, out WorkflowOutput) (string, error) {
			if out.Action != workflowActionContinue {
				return compose.END, nil
			}
			return nodeTriage, nil
		},
		map[string]bool{
			compose.END: true,
			nodeTriage:  true,
		},
	)); err != nil {
		return nil, err
	}

	if err := g.AddBranch(nodeTriage, compose.NewGraphBranch(
		func(_ context.Context, out WorkflowOutput) (string, error) {
			if out.Action != workflowActionContinue {
				return compose.END, nil
			}
			return nodeReActAgent, nil
		},
		map[string]bool{
			compose.END:    true,
			nodeReActAgent: true,
		},
	)); err != nil {
		return nil, err
	}

	if err := g.AddEdge(nodeReActAgent, compose.END); err != nil {
		return nil, err
	}

	// AllPredecessor 确保并发双路均完成后才汇聚，并正确传播 Branch 的 skip 状态
	return g.Compile(
		context.Background(),
		compose.WithGraphName("customer_service_workflow"),
		compose.WithNodeTriggerMode(compose.AllPredecessor),
	)
}

func (s *chatService) executeWorkflow(ctx context.Context, in WorkflowInput) (WorkflowOutput, error) {
	runnable, err := s.workflowOnce()
	if err != nil {
		return WorkflowOutput{}, fmt.Errorf("初始化工作流编排图失败: %w", err)
	}
	return runnable.Invoke(ctx, in)
}

func (s *chatService) runVectorSearchNode(ctx context.Context, in WorkflowInput) ([]dao.SearchResult, error) {
	if s.vector == nil {
		return nil, nil
	}
	results, err := s.vector.Search(ctx, in.Content)
	if err != nil {
		if errors.Is(err, embedding.ErrEmbeddingDown) {
			return nil, err
		}
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, cmp.Or(ctx.Err(), err)
		}
		// 非服务中断类检索异常降级放行，继续由 LLM 处理
		if global.Log != nil {
			global.Log.Warnf("会话 %s 向量检索失败，降级继续: %v", in.SessionID, err)
		}
		return nil, nil
	}
	return results, nil
}

func (s *chatService) runFetchHistoryNode(ctx context.Context, in WorkflowInput) ([]*schema.Message, error) {
	if s.history == nil {
		return nil, nil
	}
	fetcher := in.FetchHistory
	if fetcher == nil {
		fetcher = func(context.Context) ([]*schema.Message, error) {
			return nil, nil
		}
	}
	history, err := s.history.GetOrFetch(ctx, in.SessionID, fetcher)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return nil, cmp.Or(ctx.Err(), err)
		}
		return nil, fmt.Errorf("%w: %w", errHistoryFetch, err)
	}
	return history, nil
}

func (s *chatService) runPrepareContextNode(ctx context.Context, in map[string]any) (WorkflowOutput, error) {
	vectorResults, _ := in[outputKeyVector].([]dao.SearchResult)
	history, _ := in[outputKeyHistory].([]*schema.Message)

	var input WorkflowInput
	if err := compose.ProcessState(ctx, func(_ context.Context, st *workflowState) error {
		input = st.Input
		return nil
	}); err != nil {
		return WorkflowOutput{}, err
	}

	cfg := global.Config()

	// 向量高相似度置信度命中：跳过大模型直接回复
	if cfg != nil && len(vectorResults) > 0 && vectorResults[0].Similarity >= cfg.Ai.VectorSimilarityThreshold {
		hitAnswer := vectorResults[0].Answer
		if global.Log != nil {
			global.Log.Debugf("会话 %s 向量相似度命中直接回答: %.4f", input.SessionID, vectorResults[0].Similarity)
		}
		return WorkflowOutput{
			Action:       workflowActionReply,
			Reply:        hitAnswer,
			ResetPending: true,
		}, nil
	}

	// 未启用自动摘要时，沿用按轮次硬截断作为兜底保护；启用后保留完整历史交由 ADK summarization 中间件治理
	if !s.isSummarizationEnabled(cfg) && cfg != nil && cfg.Ai.ChatMaxHistoryRounds != nil && *cfg.Ai.ChatMaxHistoryRounds > 0 {
		history = s.trimHistory(history, int(*cfg.Ai.ChatMaxHistoryRounds))
	}

	if !s.isLLMEnabled() {
		if global.Log != nil {
			global.Log.Debugf("会话 %s: LLM服务未启用，平滑转接人工客服", input.SessionID)
		}
		return WorkflowOutput{
			Action:         workflowActionTransfer,
			TransferReason: enum.TransferToHuman2,
			TransferReply:  string(enum.ReplyMsgTransferError),
		}, nil
	}

	// 统一过滤并构造 RAG 候选集（同时供给分诊台参考与后续 ReAct 循环）
	var (
		minSimilarity float32
		triageLimit   int
	)
	if cfg != nil {
		minSimilarity = cfg.Ai.VectorSearchMinSimilarity
		if cfg.Ai.TriageContextQuestions != nil {
			triageLimit = int(*cfg.Ai.TriageContextQuestions)
		}
	}

	var refDocs []dao.SearchResult
	for _, v := range vectorResults {
		if v.Similarity >= minSimilarity {
			refDocs = append(refDocs, v)
		}
	}
	if global.Log != nil {
		global.Log.Debugf("向量高相关结果====%+v", refDocs)
	}

	limit := min(len(refDocs), triageLimit)
	triageQuestions := make([]string, 0, limit)
	for _, v := range refDocs[:limit] {
		triageQuestions = append(triageQuestions, v.Question)
	}

	if err := compose.ProcessState(ctx, func(_ context.Context, st *workflowState) error {
		st.VectorResults = vectorResults
		st.History = history
		st.RefDocs = refDocs
		st.TriageQuestions = triageQuestions
		return nil
	}); err != nil {
		return WorkflowOutput{}, err
	}

	return WorkflowOutput{Action: workflowActionContinue}, nil
}

func (s *chatService) runTriageNode(ctx context.Context, _ WorkflowOutput) (WorkflowOutput, error) {
	var (
		input           WorkflowInput
		history         []*schema.Message
		refDocs         []dao.SearchResult
		triageQuestions []string
	)
	if err := compose.ProcessState(ctx, func(_ context.Context, st *workflowState) error {
		input = st.Input
		history = st.History
		refDocs = st.RefDocs
		triageQuestions = st.TriageQuestions
		return nil
	}); err != nil {
		return WorkflowOutput{}, err
	}

	cfg := global.Config()
	var triageHistory []*schema.Message
	if len(history) > 0 && cfg != nil && cfg.Ai.TriageMaxHistoryRounds != nil {
		triageHistory = s.trimHistory(history, int(*cfg.Ai.TriageMaxHistoryRounds))
	}

	// 分诊台独立的超时控制，防止小模型阻塞主链路
	triageCtx := ctx
	if cfg != nil && cfg.LLM.Triage.Timeout > 0 {
		var triageCancel context.CancelFunc
		triageCtx, triageCancel = context.WithTimeout(ctx, time.Duration(cfg.LLM.Triage.Timeout)*time.Second)
		defer triageCancel()
	}

	triage, err := s.llm.Triage(triageCtx, input.Content, triageHistory, triageQuestions, input.Sender)
	if global.Log != nil {
		if err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(ctx.Err(), context.Canceled) && !errors.Is(err, llm.ErrLLMDown) {
				global.Log.Warnf("会话 %s 分诊台降级跳过: %v", input.SessionID, err)
			}
		} else {
			global.Log.Debugf("分诊台结果====%+v", triage)
		}
	}

	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return WorkflowOutput{Action: workflowActionAbort}, cmp.Or(ctx.Err(), err)
	}
	if errors.Is(err, llm.ErrLLMDown) {
		return WorkflowOutput{
			Action:           workflowActionTransfer,
			TransferReason:   enum.TransferToHuman2,
			TransferReply:    string(enum.ReplyMsgTransferError),
			UseWithoutCancel: true,
		}, nil
	}

	if err == nil && triage != nil {
		if stateErr := compose.ProcessState(ctx, func(_ context.Context, st *workflowState) error {
			st.Triage = triage
			return nil
		}); stateErr != nil {
			return WorkflowOutput{}, stateErr
		}

		// 用户明确转人工、负向激动情绪、极端紧急情况或闲聊拦截
		switch {
		case enum.TriageIntent(triage.Intent) == enum.TriageIntentRequestHuman:
			return WorkflowOutput{
				Action:         workflowActionTransfer,
				TransferReason: enum.TransferToHuman1,
				Triage:         triage,
			}, nil
		case enum.TriageEmotion(triage.Emotion) == enum.TriageEmotionNegative:
			return WorkflowOutput{
				Action:         workflowActionTransfer,
				TransferReason: enum.TransferToHuman4,
				Triage:         triage,
			}, nil
		case enum.TriageUrgency(triage.Urgency) == enum.TriageUrgencyHigh:
			return WorkflowOutput{
				Action:         workflowActionTransfer,
				TransferReason: enum.TransferToHuman6,
				Triage:         triage,
			}, nil
		case enum.TriageIntent(triage.Intent) == enum.TriageIntentOffTopic:
			return WorkflowOutput{
				Action: workflowActionReply,
				Reply:  string(enum.ReplyMsgOffTopic),
				Triage: triage,
			}, nil
		case triage.MatchedQuestionIndex > 0 && triage.MatchedQuestionIndex <= len(triageQuestions):
			hitAnswer := refDocs[triage.MatchedQuestionIndex-1].Answer
			if global.Log != nil {
				global.Log.Debugf("[%s] 分诊台置信命中相关问题直接回答: [%s]", input.Content, hitAnswer)
			}
			return WorkflowOutput{
				Action:       workflowActionReply,
				Reply:        hitAnswer,
				ResetPending: true,
				Triage:       triage,
			}, nil
		}
	}

	return WorkflowOutput{
		Action: workflowActionContinue,
		Triage: triage,
	}, nil
}

func (s *chatService) runReActAgentNode(ctx context.Context, _ WorkflowOutput) (WorkflowOutput, error) {
	var (
		input   WorkflowInput
		refDocs []dao.SearchResult
		history []*schema.Message
		triage  *common.TriageResult
	)
	if err := compose.ProcessState(ctx, func(_ context.Context, st *workflowState) error {
		input = st.Input
		refDocs = st.RefDocs
		history = st.History
		triage = st.Triage
		return nil
	}); err != nil {
		return WorkflowOutput{}, err
	}

	llmResp, intermediates, err := s.llm.RunReActLoop(
		ctx,
		&common.ChatRequest{
			Content:      input.Content,
			Conversation: common.Conversation{ID: utils.ParseUint(input.SessionID)},
		},
		refDocs,
		history,
		input.Sender,
	)

	if err != nil || llmResp == nil {
		// 如果任务被新消息取代（Canceled），静默退出，不发错误兜底转人工
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			if global.Log != nil {
				global.Log.Debugf("会话 %s 的AI任务被主动取消，静默退出", input.SessionID)
			}
			return WorkflowOutput{Action: workflowActionAbort}, nil
		}

		reason := enum.TransferToHuman2
		if err == nil {
			reason = enum.TransferToHuman5
		}
		return WorkflowOutput{
			Action:           workflowActionTransfer,
			TransferReason:   reason,
			TransferReply:    string(enum.ReplyMsgTransferError),
			UseWithoutCancel: true,
			Triage:           triage,
		}, nil
	}

	// ReAct 主动触发转人工工具
	if llmResp.TransferToHuman {
		return WorkflowOutput{
			Action:         workflowActionTransfer,
			TransferReason: cmp.Or(llmResp.TransferReason, enum.TransferToHuman5),
			Triage:         triage,
		}, nil
	}

	// LLM 幻觉/空回复兜底拦截
	if llmResp.Reply == "" {
		if global.Log != nil {
			global.Log.Warnf("会话 %s LLM返回空回复，兜底转人工", input.SessionID)
		}
		return WorkflowOutput{
			Action:           workflowActionTransfer,
			TransferReason:   enum.TransferToHuman5,
			TransferReply:    string(enum.ReplyMsgTransferError),
			UseWithoutCancel: true,
			Triage:           triage,
		}, nil
	}

	return WorkflowOutput{
		Action:        workflowActionReply,
		Reply:         llmResp.Reply,
		Intermediates: intermediates,
		ResetPending:  true,
		Triage:        triage,
	}, nil
}

func (s *chatService) isLLMEnabled() bool {
	if s.llm == nil {
		return false
	}
	if s.llmAvailable != nil {
		return s.llmAvailable()
	}
	return global.LLMService != nil
}

func (s *chatService) isSummarizationEnabled(cfg *config.Config) bool {
	if !s.isLLMEnabled() || cfg == nil || cfg.Ai.SummarizationEnabled == nil {
		return false
	}
	return *cfg.Ai.SummarizationEnabled
}
