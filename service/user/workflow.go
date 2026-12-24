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
	UserMsgCached    bool
	Triage           *common.TriageResult
}

// workflowState 保存图执行期共享状态，替代隐式 context.WithValue 透传
type workflowState struct {
	Input           WorkflowInput
	VectorResults   []dao.SearchResult
	History         []*schema.Message
	UserMsgCached   bool
	RefDocs         []dao.SearchResult
	TriageQuestions []string
	Triage          *common.TriageResult
}

type fetchHistoryOutput struct {
	History       []*schema.Message
	UserMsgCached bool
}

// buildWorkflowGraph 定义并编译 AI 客服主处理流程的有向无环图（DAG）。
// 整体执行顺序为：
// 1. init_state 保存输入参数
// 2. 并发执行 vector_search（向量检索）和 fetch_history（获取历史消息）
// 3. prepare_context 汇总前两步结果，判断能否直接回复或转人工
// 4. triage 调用小模型判断意图、情绪和紧急程度，判断能否直接回复或转人工
// 5. react_agent 调用大模型和工具生成最终回复
func (s *chatService) buildWorkflowGraph() (compose.Runnable[WorkflowInput, WorkflowOutput], error) {
	// 创建一个入参为 WorkflowInput、出参为 WorkflowOutput 的图。
	// WithGenLocalState 会在每次执行该图时，自动创建一个独立的 workflowState 结构体，
	// 供当前这一次执行里的各个节点读写共享数据（不同请求之间互相隔离）。
	g := compose.NewGraph[WorkflowInput, WorkflowOutput](
		compose.WithGenLocalState(func(_ context.Context) *workflowState {
			return &workflowState{}
		}),
	)

	// 节点 1：入口节点，把外部传入的 WorkflowInput 存进当前请求的 workflowState 里，
	// 方便后面的节点（尤其是跳过中间入参的节点）随时读取原始请求信息。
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

	// 节点 2 与节点 3：两个需要请求外部服务的节点（向量检索、拉取会话历史）。
	// WithOutputKey 的作用是：当这两个节点并发执行并汇聚到下一个节点时，
	// 框架会自动把它们的返回值放进一个 map[string]any 里，分别对应 "vector" 和 "history" 两个键。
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

	// 节点 4：上下文准备节点，接收上面并发节点汇总出来的 map[string]any。
	if err := g.AddLambdaNode(nodePrepareContext, compose.InvokableLambda(s.runPrepareContextNode)); err != nil {
		return nil, err
	}
	// 节点 5：意图与情绪识别节点（分诊）。
	if err := g.AddLambdaNode(nodeTriage, compose.InvokableLambda(s.runTriageNode)); err != nil {
		return nil, err
	}
	// 节点 6：ReAct 大模型推理与工具调用节点。
	if err := g.AddLambdaNode(nodeReActAgent, compose.InvokableLambda(s.runReActAgentNode)); err != nil {
		return nil, err
	}

	// 下面开始连接各节点的执行路径：
	// 起点 -> 入口节点
	if err := g.AddEdge(compose.START, nodeInit); err != nil {
		return nil, err
	}
	// 入口节点同时连向 vector_search 和 fetch_history，框架会并发执行这两个节点
	if err := g.AddEdge(nodeInit, nodeVectorSearch); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeInit, nodeFetchHistory); err != nil {
		return nil, err
	}
	// vector_search 和 fetch_history 都连向 prepare_context
	if err := g.AddEdge(nodeVectorSearch, nodePrepareContext); err != nil {
		return nil, err
	}
	if err := g.AddEdge(nodeFetchHistory, nodePrepareContext); err != nil {
		return nil, err
	}

	// 条件分支 1：prepare_context 执行完后，如果已经得出直接回复或转人工的结论（Action != Continue），
	// 就直接跳到 END 结束整张图；只有需要继续判断时，才进入 triage 节点。
	// 第二个参数 map 用来向框架声明这个分支允许跳往的所有目标节点。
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

	// 条件分支 2：triage 执行完后，如果已经决定直接回复、拒答或转人工，就直接跳到 END 结束；
	// 只有需要大模型进一步推理或查工具时，才进入 react_agent 节点。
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

	// react_agent 执行完后直接结束流程
	if err := g.AddEdge(nodeReActAgent, compose.END); err != nil {
		return nil, err
	}

	// 编译生成可执行对象：
	// AllPredecessor 表示某个节点必须等它前面的所有前置节点都完成后才能开始执行
	// （比如 prepare_context 必须等 vector_search 和 fetch_history 两个都跑完才会触发）。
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

func (s *chatService) runFetchHistoryNode(ctx context.Context, in WorkflowInput) (fetchHistoryOutput, error) {
	if s.history == nil {
		return fetchHistoryOutput{}, nil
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
			return fetchHistoryOutput{}, cmp.Or(ctx.Err(), err)
		}
		return fetchHistoryOutput{}, fmt.Errorf("%w: %w", errHistoryFetch, err)
	}

	// 当前用户消息可能已由 handleMessage 预写或经由 FetchRemoteHistory 回源带出；
	// 在内存中剥离末尾与当前输入一致的 User 消息，避免向 LLM 重复注入“用户最新输入”
	var userMsgCached bool
	if n := len(history); n > 0 && history[n-1] != nil && history[n-1].Role == schema.User && history[n-1].Content == in.Content {
		userMsgCached = true
		history = history[:n-1]
	}
	return fetchHistoryOutput{
		History:       history,
		UserMsgCached: userMsgCached,
	}, nil
}

func (s *chatService) runPrepareContextNode(ctx context.Context, in map[string]any) (WorkflowOutput, error) {
	vectorResults, _ := in[outputKeyVector].([]dao.SearchResult)
	histOut, _ := in[outputKeyHistory].(fetchHistoryOutput)
	history := histOut.History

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
			Action:        workflowActionReply,
			Reply:         hitAnswer,
			ResetPending:  true,
			UserMsgCached: histOut.UserMsgCached,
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
		st.UserMsgCached = histOut.UserMsgCached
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
		userMsgCached   bool
	)
	if err := compose.ProcessState(ctx, func(_ context.Context, st *workflowState) error {
		input = st.Input
		history = st.History
		refDocs = st.RefDocs
		triageQuestions = st.TriageQuestions
		userMsgCached = st.UserMsgCached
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
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			return WorkflowOutput{Action: workflowActionAbort}, cmp.Or(ctx.Err(), err)
		}
		// 仅当上游主上下文已结束或全模型均报服务不可用(ErrLLMDown)时直接转人工；
		// 分诊台自身超时(triageCtx DeadlineExceeded)、4xx请求错误或JSON解析异常则降级跳过分诊继续走 ReAct
		if ctx.Err() != nil || errors.Is(err, llm.ErrLLMDown) {
			return WorkflowOutput{
				Action:           workflowActionTransfer,
				TransferReason:   enum.TransferToHuman2,
				TransferReply:    string(enum.ReplyMsgTransferError),
				UseWithoutCancel: true,
			}, nil
		}
		if global.Log != nil {
			global.Log.Warnf("会话 %s 分诊台降级跳过: %v", input.SessionID, err)
		}
		return WorkflowOutput{Action: workflowActionContinue}, nil
	}

	if global.Log != nil {
		global.Log.Debugf("分诊台结果====%+v", triage)
	}

	if triage != nil {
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
				Action:        workflowActionReply,
				Reply:         string(enum.ReplyMsgOffTopic),
				Triage:        triage,
				UserMsgCached: userMsgCached,
			}, nil
		case triage.MatchedQuestionIndex > 0 && triage.MatchedQuestionIndex <= len(triageQuestions):
			hitAnswer := refDocs[triage.MatchedQuestionIndex-1].Answer
			if global.Log != nil {
				global.Log.Debugf("[%s] 分诊台置信命中相关问题直接回答: [%s]", input.Content, hitAnswer)
			}
			return WorkflowOutput{
				Action:        workflowActionReply,
				Reply:         hitAnswer,
				ResetPending:  true,
				Triage:        triage,
				UserMsgCached: userMsgCached,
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
		input         WorkflowInput
		refDocs       []dao.SearchResult
		history       []*schema.Message
		triage        *common.TriageResult
		userMsgCached bool
	)
	if err := compose.ProcessState(ctx, func(_ context.Context, st *workflowState) error {
		input = st.Input
		refDocs = st.RefDocs
		history = st.History
		triage = st.Triage
		userMsgCached = st.UserMsgCached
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
		UserMsgCached: userMsgCached,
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
