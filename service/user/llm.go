package user

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/middlewares/patchtoolcalls"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	serviceCommon "github.com/twbworld/agent/service/common"

	"github.com/cloudwego/eino/adk/filesystem"
	"github.com/cloudwego/eino/adk/middlewares/reduction"
	"github.com/cloudwego/eino/adk/middlewares/summarization"
	"sync"
)

var setADKLangOnce sync.Once

type LLMService interface {
	Triage(ctx context.Context, content string, history []*schema.Message, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error)
	// RunReActLoop 控制着LLM进行"思考-调用-观察"的多轮循环，并处理最终响应
	RunReActLoop(ctx context.Context, req *common.ChatRequest, referenceDocs []dao.SearchResult, history []*schema.Message, sender common.Sender) (*common.LLMComplexResponse, []*schema.Message, error)
}

type llmService struct {
	prompts      llm.PromptManager
	tools        ToolManager
	triageRunner *llm.StructuredRunner[common.TriageResult]
}

func NewLLMService(_ serviceCommon.AlertService, prompts llm.PromptManager, tools ToolManager) LLMService {
	setADKLangOnce.Do(func() {
		adk.SetLanguage(adk.LanguageChinese)
	})
	triageParser := schema.NewMessageJSONParser[common.TriageResult](&schema.MessageJSONParseConfig{
		ParseFrom: schema.MessageParseFromContent,
	})
	return &llmService{
		prompts: prompts,
		tools:   tools,
		triageRunner: llm.NewStructuredRunner(
			enum.LLMRoleTriage,
			triageParser,
			llm.WithStructuredRetries[common.TriageResult](1),
			llm.WithStructuredLogger[common.TriageResult](global.Log),
			// 拦截空 JSON 对象等缺少必填字段的异常输出，触发重试或 Failover
			llm.WithPostProcess(func(_ context.Context, res common.TriageResult) (common.TriageResult, error) {
				if res.Intent == "" || res.Emotion == "" || res.Urgency == "" {
					return res, errors.New("分诊结果缺少必填字段")
				}
				return res, nil
			}),
		),
	}
}

func (s *llmService) Triage(ctx context.Context, content string, history []*schema.Message, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error) {
	if global.LLMService == nil {
		return nil, fmt.Errorf("LLM客户端未初始化")
	}
	if s.prompts == nil {
		return nil, errors.New("Prompt服务未初始化")
	}

	// 按 Context(键已排序) -> RAG问题 -> 用户输入 的确定性顺序格式化提示词
	messages, err := s.prompts.FormatTriage(ctx, llm.TriagePromptInput{
		Content:            content,
		History:            history,
		RetrievedQuestions: retrievedQuestions,
		Sender:             sender,
	})
	if err != nil {
		return nil, fmt.Errorf("格式化分诊台提示词失败: %w", err)
	}

	// 通过 Eino Chain 执行结构化输出（含代码块清洗、MessageParser 与容灾重试）
	triageResult, err := s.triageRunner.Run(
		ctx,
		global.LLMService,
		messages,
		llm.WithDisableThinking(),
		llm.WithStructuredOutput(enum.SchemaNameTriage, buildTriageSchema(len(retrievedQuestions)), true),
	)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("分诊台LLM调用失败: %w", err)
	}

	return &triageResult, nil
}

// buildTriageSchema 通过结构体反射生成基础 Schema，并绑定 enum 枚举与动态候选索引
func buildTriageSchema(questionCount int) *jsonschema.Schema {
	r := jsonschema.Reflector{
		AllowAdditionalProperties: false,
		DoNotReference:            true,
	}
	s := r.Reflect(&common.TriageResult{})
	if s.Properties == nil {
		return s
	}

	if prop, ok := s.Properties.Get("intent"); ok {
		prop.Description = string(enum.TriageDescIntent)
		prop.Enum = []any{
			string(enum.TriageIntentBusiness),
			string(enum.TriageIntentRequestHuman),
			string(enum.TriageIntentOffTopic),
		}
	}
	if prop, ok := s.Properties.Get("emotion"); ok {
		prop.Description = string(enum.TriageDescEmotion)
		prop.Enum = []any{
			string(enum.TriageEmotionNegative),
			string(enum.TriageEmotionNeutral),
			string(enum.TriageEmotionPositive),
		}
	}
	if prop, ok := s.Properties.Get("urgency"); ok {
		prop.Description = string(enum.TriageDescUrgency)
		prop.Enum = []any{
			string(enum.TriageUrgencyHigh),
			string(enum.TriageUrgencyNormal),
		}
	}
	if prop, ok := s.Properties.Get("matched_question_index"); ok {
		allowedIndices := make([]any, 0, questionCount+1)
		for i := range questionCount + 1 {
			allowedIndices = append(allowedIndices, i)
		}
		prop.Description = string(enum.TriageDescAnswerID)
		prop.Enum = allowedIndices
	}
	return s
}

func (s *llmService) RunReActLoop(ctx context.Context, req *common.ChatRequest, referenceDocs []dao.SearchResult, history []*schema.Message, sender common.Sender) (*common.LLMComplexResponse, []*schema.Message, error) {
	if global.LLMService == nil {
		return nil, nil, fmt.Errorf("LLM客户端未初始化")
	}
	if s.prompts == nil {
		return nil, nil, errors.New("Prompt服务未初始化")
	}
	if s.tools == nil {
		return nil, nil, errors.New("ToolManager未初始化")
	}
	if req == nil {
		return nil, nil, errors.New("请求参数不能为空")
	}

	// 1. 准备上下文与基础组件
	// 将会话 ID 写入 ctx，供 add_private_note 等工具内部读取，无需暴露给大模型
	if req.Conversation.ID != 0 {
		ctx = WithConversationID(ctx, req.Conversation.ID)
	}

	// 获取主模型（agent 角色）
	chatModel, err := global.LLMService.ChatModel(enum.LLMRoleAgent)
	if err != nil {
		return nil, nil, fmt.Errorf("获取Agent模型实例失败: %w", err)
	}

	// 装配本地+MCP工具；若启用 reduction 截断，额外挂载基于单次请求内存后端的只读 read_file 工具
	tools, err := s.tools.BuildAgentTools(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("装配工具列表失败: %w", err)
	}

	reductionMW, memBackend := s.buildReductionMiddleware(ctx)
	if reductionMW != nil && memBackend != nil {
		maxReadRunes := 8192
		if cfg := global.Config(); cfg != nil && cfg.Ai.ReductionMaxToolResultLength != nil && *cfg.Ai.ReductionMaxToolResultLength > 0 {
			maxReadRunes = max(maxReadRunes, *cfg.Ai.ReductionMaxToolResultLength*2)
		}
		tools = append(tools, s.tools.NewReadFileTool(memBackend, maxReadRunes))
	}
	tnCfg := s.tools.BuildToolsNodeConfig(ctx, tools)

	// 最大循环轮数
	maxRounds := 5
	if cfg := global.Config(); cfg != nil && cfg.Ai.MaxReActRounds != nil && *cfg.Ai.MaxReActRounds > 0 {
		maxRounds = int(*cfg.Ai.MaxReActRounds)
	}

	// 2. 格式化提示词（保留 KV Cache 前缀顺序：System -> 历史记录 -> 当前输入）
	messages, err := s.prompts.FormatAgent(ctx, llm.AgentPromptInput{
		Content:       req.Content,
		History:       history,
		ReferenceDocs: toReferenceDocs(referenceDocs),
		Sender:        sender,
		Location:      global.Tz,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("格式化Agent提示词失败: %w", err)
	}

	// 3. 配置高可用中间件与上下文治理链路
	// 挂载顺序：patchMW(修补悬空工具调用) -> reductionMW(工具截断/清理) -> securityMW(参数防注入与完整JSON越权校验) -> summarizationMW(长对话摘要)
	patchMW, err := patchtoolcalls.New(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("初始化PatchToolCalls中间件失败: %w", err)
	}

	handlers := make([]adk.ChatModelAgentMiddleware, 0, 4)
	handlers = append(handlers, patchMW)
	if reductionMW != nil {
		handlers = append(handlers, reductionMW)
	}
	handlers = append(handlers, s.tools.BuildSecurityMiddleware(ctx, tools, sender))
	if summaryMW := s.buildSummarizationMiddleware(ctx); summaryMW != nil {
		handlers = append(handlers, summaryMW)
	}

	// 故障转移（Failover）：主模型彻底不可用时，按优先级依次切换备选模型
	var failoverCfg *adk.ModelFailoverConfig[*schema.Message]
	if failoverModels := global.LLMService.FailoverModels(enum.LLMRoleAgent); len(failoverModels) > 0 {
		failoverCfg = &adk.ModelFailoverConfig[*schema.Message]{
			MaxRetries: uint(len(failoverModels)),
			ShouldFailover: func(ctx context.Context, outputMessage *schema.Message, outputErr error) bool {
				// 如果是业务主动取消（如用户发新消息顶替旧任务），不切换模型，直接结束
				if ctx.Err() != nil || errors.Is(outputErr, context.Canceled) {
					return false
				}
				// 主模型报错或返回空内容时，触发切换
				return outputErr != nil || isEmptyModelOutput(outputMessage)
			},
			GetFailoverModel: func(_ context.Context, failoverCtx *adk.FailoverContext[*schema.Message]) (model.BaseModel[*schema.Message], []*schema.Message, error) {
				// FailoverAttempt 从 1 开始计数，减 1 对应备选列表下标
				idx := int(failoverCtx.FailoverAttempt) - 1
				if idx < 0 || idx >= len(failoverModels) {
					return nil, nil, failoverCtx.LastErr
				}
				return failoverModels[idx], nil, nil
			},
		}
	}

	// 4. 组装 ADK ReAct Agent 并启动执行
	agent, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:        "customer_service_agent",
		Description: "面向商城用户的智能客服 ReAct Agent",
		Model:       chatModel,
		// 注意：这里故意不填 Instruction，直接把上面 FormatAgent 拼好的 messages 喂给模型，
		// 避免 ADK 二次修改或解析提示词，保证 KV Cache 缓存结构不变
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: tnCfg,
			// 声明“直返工具”：一旦模型调用 transfer_to_human，工具执行完后立刻终止循环，
			// 不再把工具结果送回给模型继续思考
			ReturnDirectly: map[string]bool{
				string(enum.ToolTransferToHuman): true,
			},
		},
		MaxIterations: maxRounds,
		Handlers:      handlers,
		// 单次同模型重试策略：瞬时报错或模型抽风返回空内容时，最多重试 2 次
		ModelRetryConfig: &adk.ModelRetryConfig{
			MaxRetries: 2,
			ShouldRetry: func(ctx context.Context, retryCtx *adk.TypedRetryContext[*schema.Message]) *adk.TypedRetryDecision[*schema.Message] {
				// 主动取消不重试
				if ctx.Err() != nil || errors.Is(retryCtx.Err, context.Canceled) {
					return &adk.TypedRetryDecision[*schema.Message]{Retry: false}
				}
				if retryCtx.Err != nil {
					return &adk.TypedRetryDecision[*schema.Message]{
						Retry:        true,
						RejectReason: retryCtx.Err.Error(),
					}
				}
				if isEmptyModelOutput(retryCtx.OutputMessage) {
					return &adk.TypedRetryDecision[*schema.Message]{
						Retry:        true,
						RejectReason: "empty model output",
					}
				}
				return &adk.TypedRetryDecision[*schema.Message]{Retry: false}
			},
		},
		// 当主模型彻底失败（包括 ModelRetryConfig 重试耗尽抛出 RetryExhaustedError 后仍失败）时，按优先级切换成备选模型继续执行。
		ModelFailoverConfig: failoverCfg,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("初始化ChatModelAgent失败: %w", err)
	}

	// 用 Runner 驱动 Agent 运行（关闭流式，等待每步完整产出）
	runner := adk.NewRunner(ctx, adk.RunnerConfig{
		Agent:           agent,
		EnableStreaming: false,
	})

	// 5. 消费 Runner 产出的事件流（每步模型回复、工具执行结果都会作为事件吐出）
	iter := runner.Run(ctx, messages)
	var (
		intermediates     []*schema.Message // 只记录本轮 ReAct 新产生的中间消息（不含输入的 prompt/history）
		transferTriggered bool
		transferReason    enum.TransferToHuman
		runErr            error
	)

	for {
		event, ok := iter.Next()
		if !ok {
			break // 必须读到迭代器彻底关闭，防止内部后台协程泄漏
		}
		if event == nil {
			continue
		}
		if event.Err != nil {
			// WillRetryError 只是“即将重试”的状态通知，不是最终报错，记日志后跳过即可
			var willRetry *adk.WillRetryError
			if errors.As(event.Err, &willRetry) {
				if global.Log != nil {
					global.Log.Warnf("会话 %d LLM调用触发重试: %v", req.Conversation.ID, event.Err)
				}
				continue
			}
			// 记录首个真正致命的错误，继续把迭代器排空后再处理
			if runErr == nil {
				runErr = event.Err
			}
			continue
		}
		if event.Output == nil || event.Output.MessageOutput == nil {
			continue
		}

		// 从事件中提取新产生的单条消息（可能是 Assistant 调用工具，也可能是 Tool 返回结果）
		mv := event.Output.MessageOutput
		msg, msgErr := mv.GetMessage()
		if msgErr != nil {
			if runErr == nil {
				runErr = msgErr
			}
			continue
		}
		if msg == nil {
			continue
		}

		intermediates = append(intermediates, msg)

		// 如果该条消息是转人工工具的直接返回结果，记录触发标志并解析具体原因
		if mv.Role == schema.Tool && cmp.Or(msg.ToolName, mv.ToolName) == string(enum.ToolTransferToHuman) {
			transferTriggered = true
			transferReason = extractTransferReason(msg.Content)
		}
	}

	// 6. 汇总最终结果并返回给 chat.go
	// 超出最大思考轮数仍未完成，按“无法处理”兜底转人工
	if errors.Is(runErr, adk.ErrExceedMaxIterations) {
		if global.Log != nil {
			global.Log.Warnf("会话 %d 超出了 ReAct 循环最大次数，强制兜底转人工。", req.Conversation.ID)
		}
		return &common.LLMComplexResponse{
			TransferToHuman: true,
			TransferReason:  enum.TransferToHuman5,
		}, intermediates, nil
	}
	if runErr != nil {
		return nil, intermediates, fmt.Errorf("调用LLM失败: %w", runErr)
	}

	// 命中转人工工具，直接通知外层执行转接
	if transferTriggered {
		return &common.LLMComplexResponse{
			TransferToHuman: true,
			TransferReason:  cmp.Or(transferReason, enum.TransferToHuman5),
		}, intermediates, nil
	}

	// 正常回复：把最后一条纯文本助手消息拆出来作为 Reply，并从 intermediates 末尾移除；
	// 这样 chat.go 后续把 [用户提问 + intermediates + Reply] 写入历史时，最终回复不会重复存两遍
	var finalReply string
	if n := len(intermediates); n > 0 {
		lastMsg := intermediates[n-1]
		if lastMsg != nil && lastMsg.Role == schema.Assistant && len(lastMsg.ToolCalls) == 0 {
			finalReply = lastMsg.Content
			intermediates[n-1] = nil
			intermediates = intermediates[:n-1]
		}
	}

	return &common.LLMComplexResponse{
		TransferToHuman: false,
		Reply:           finalReply,
	}, intermediates, nil
}

// isEmptyModelOutput 判断模型是否返回了无意义的空消息（既没说话，也没调用工具）
func isEmptyModelOutput(msg *schema.Message) bool {
	return msg == nil || (strings.TrimSpace(msg.Content) == "" && len(msg.ToolCalls) == 0)
}

// extractTransferReason 从转人工工具返回的 JSON 字符串中解析具体转人工原因
func extractTransferReason(content string) enum.TransferToHuman {
	var res struct {
		Reason enum.TransferToHuman `json:"reason"`
	}
	if err := json.Unmarshal([]byte(content), &res); err == nil && res.Reason != "" {
		return res.Reason
	}
	return enum.TransferToHuman5
}

func toReferenceDocs(docs []dao.SearchResult) []llm.ReferenceDoc {
	if len(docs) == 0 {
		return nil
	}
	res := make([]llm.ReferenceDoc, len(docs))
	for i, doc := range docs {
		res[i] = llm.ReferenceDoc{
			Question: doc.Question,
			Answer:   doc.Answer,
		}
	}
	return res
}
func (s *llmService) buildReductionMiddleware(ctx context.Context) (adk.ChatModelAgentMiddleware, filesystem.Backend) {
	maxLengthForTrunc := 4096
	maxTokensForClear := 12000
	if cfg := global.Config(); cfg != nil {
		if cfg.Ai.ReductionMaxToolResultLength != nil {
			maxLengthForTrunc = *cfg.Ai.ReductionMaxToolResultLength
		}
		if cfg.Ai.ReductionClearTokens != nil {
			maxTokensForClear = *cfg.Ai.ReductionClearTokens
		}
	}

	skipTrunc := maxLengthForTrunc <= 0
	skipClear := maxTokensForClear <= 0
	if skipTrunc && skipClear {
		return nil, nil
	}

	var memBackend filesystem.Backend
	if !skipTrunc {
		memBackend = filesystem.NewInMemoryBackend()
	}

	excludeTools := []string{
		readFileToolName,
		string(enum.ToolTransferToHuman),
		string(enum.ToolAddPrivateNote),
	}

	mw, err := reduction.New(ctx, &reduction.Config{
		Backend:                   memBackend,
		ReadFileToolName:          readFileToolName,
		SkipTruncation:            skipTrunc,
		MaxLengthForTrunc:         maxLengthForTrunc,
		TruncExcludeTools:         excludeTools,
		SkipClear:                 skipClear,
		MaxTokensForClear:         int64(maxTokensForClear),
		ClearRetentionSuffixLimit: 2,
		ClearAtLeastTokens:        1000,
		ClearExcludeTools:         excludeTools,
	})
	if err != nil {
		if global.Log != nil {
			global.Log.Warnf("初始化 ADK reduction 中间件失败，已降级跳过: %v", err)
		}
		return nil, nil
	}
	return mw, memBackend
}

func (s *llmService) buildSummarizationMiddleware(ctx context.Context) adk.ChatModelAgentMiddleware {
	cfg := global.Config()
	if cfg == nil || cfg.Ai.SummarizationEnabled == nil || !*cfg.Ai.SummarizationEnabled || global.LLMService == nil {
		return nil
	}

	summaryModel, err := global.LLMService.ChatModel(enum.LLMRoleSummary)
	if err != nil || summaryModel == nil {
		if global.Log != nil {
			global.Log.Warnf("获取摘要模型(LLMRoleSummary)失败，已跳过自动摘要中间件: %v", err)
		}
		return nil
	}

	triggerTokens := 16000
	triggerMessages := 20
	if cfg.Ai.SummarizationTriggerTokens != nil && *cfg.Ai.SummarizationTriggerTokens > 0 {
		triggerTokens = *cfg.Ai.SummarizationTriggerTokens
	}
	if cfg.Ai.SummarizationTriggerMessages != nil && *cfg.Ai.SummarizationTriggerMessages > 0 {
		triggerMessages = *cfg.Ai.SummarizationTriggerMessages
	}

	// 不覆盖 UserInstruction 与 Finalize，沿用 ADK 内建中文摘要指令及默认的近期用户原话回填后处理
	sumCfg := &summarization.Config{
		Model:        summaryModel,
		ModelOptions: []model.Option{llm.WithDisableThinking()},
		Trigger: &summarization.TriggerCondition{
			ContextTokens:   triggerTokens,
			ContextMessages: triggerMessages,
		},
		Retry: &summarization.RetryConfig{
			MaxRetries: new(1),
			ShouldRetry: func(ctx context.Context, _ *schema.Message, err error) bool {
				return err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled)
			},
		},
		Callback: func(_ context.Context, before, after adk.ChatModelAgentState) error {
			if global.Log != nil {
				global.Log.Debugf("对话历史摘要压缩完成: messages %d -> %d", len(before.Messages), len(after.Messages))
			}
			return nil
		},
	}

	if failovers := global.LLMService.FailoverModels(enum.LLMRoleSummary); len(failovers) > 0 {
		sumCfg.Failover = &summarization.FailoverConfig{
			MaxRetries: new(len(failovers)),
			ShouldFailover: func(ctx context.Context, _ *schema.Message, err error) bool {
				return err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled)
			},
			GetFailoverModel: func(ctx context.Context, fctx *summarization.FailoverContext) (model.BaseModel[*schema.Message], []*schema.Message, error) {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				idx := fctx.Attempt - 1
				if idx < 0 || idx >= len(failovers) {
					return nil, nil, fctx.LastErr
				}
				inputMsgs := make([]*schema.Message, 0, len(fctx.OriginalMessages)+2)
				if fctx.SystemInstruction != nil {
					inputMsgs = append(inputMsgs, fctx.SystemInstruction)
				}
				inputMsgs = append(inputMsgs, fctx.OriginalMessages...)
				if fctx.UserInstruction != nil {
					inputMsgs = append(inputMsgs, fctx.UserInstruction)
				}
				return failovers[idx], inputMsgs, nil
			},
		}
	}

	mw, err := summarization.New(ctx, sumCfg)
	if err != nil {
		if global.Log != nil {
			global.Log.Warnf("初始化 ADK summarization 中间件失败，已降级跳过: %v", err)
		}
		return nil
	}
	return mw
}
