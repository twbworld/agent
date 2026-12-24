package user

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/filesystem"
	"github.com/cloudwego/eino/adk/middlewares/patchtoolcalls"
	"github.com/cloudwego/eino/adk/middlewares/reduction"
	"github.com/cloudwego/eino/adk/middlewares/summarization"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	serviceCommon "github.com/twbworld/agent/service/common"
)

// 确保 Eino ADK 内置中间件（如摘要、工具截断提示）使用中文指令，只设置一次
var setADKLangOnce sync.Once

type LLMService interface {
	// Triage 分析用户意图、情绪、紧急程度，并判断是否直接命中候选问题
	Triage(ctx context.Context, content string, history []*schema.Message, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error)
	// RunReActLoop 驱动大模型进行“思考 -> 调工具 -> 看结果 -> 再思考”的多轮循环，直到给出最终回复或转人工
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
			// 拦截空 JSON 对象等缺少必填字段的异常输出，触发重试或切换备选模型
			llm.WithPostProcess(func(_ context.Context, res common.TriageResult) (common.TriageResult, error) {
				if res.Intent == "" || res.Emotion == "" || res.Urgency == "" {
					return res, errors.New("分诊结果缺少必填字段")
				}
				return res, nil
			}),
		),
	}
}

// Triage 调用分诊(triage)角色模型，按严格 JSON Schema 输出结构化分诊结果
func (s *llmService) Triage(ctx context.Context, content string, history []*schema.Message, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error) {
	if global.LLMService == nil {
		return nil, fmt.Errorf("LLM客户端未初始化")
	}
	if s.prompts == nil {
		return nil, errors.New("Prompt服务未初始化")
	}

	// 按固定前缀顺序拼接分诊提示词，便于命中模型端缓存
	messages, err := s.prompts.FormatTriage(ctx, llm.TriagePromptInput{
		Content:            content,
		History:            history,
		RetrievedQuestions: retrievedQuestions,
		Sender:             sender,
	})
	if err != nil {
		return nil, fmt.Errorf("格式化分诊台提示词失败: %w", err)
	}

	// 执行结构化输出链（含清理代码块、JSON 解析、字段校验和重试/备选模型切换）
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

// buildTriageSchema 通过结构体反射生成基础 Schema，并动态限定意图/情绪/紧急度和匹配序号的合法取值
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

	// 1. 准备上下文与工具列表
	// 把会话 ID 放进 context，供 add_private_note 等本地工具内部读取，不暴露给大模型
	if req.Conversation.ID != 0 {
		ctx = WithConversationID(ctx, req.Conversation.ID)
	}

	chatModel, err := global.LLMService.ChatModel(enum.LLMRoleAgent)
	if err != nil {
		return nil, nil, fmt.Errorf("获取Agent模型实例失败: %w", err)
	}

	// 合并 MCP 工具和本地工具；如果启用了超长结果截断，额外挂载 read_file 工具供模型按需读取完整内容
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

	maxRounds := 5
	if cfg := global.Config(); cfg != nil && cfg.Ai.MaxReActRounds != nil && *cfg.Ai.MaxReActRounds > 0 {
		maxRounds = int(*cfg.Ai.MaxReActRounds)
	}

	// 2. 格式化提示词（固定顺序：System -> History -> Context -> Docs -> Time -> UserQuestion）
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

	// 3. 挂载中间件链路（顺序固定）：
	// patchMW(补全历史中成对缺失的工具调用) -> reductionMW(超长结果截断/清理旧工具结果)
	// -> securityMW(在截断前校验原始参数与返回值归属，防越权) -> summarizationMW(超长对话自动压缩)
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

	// 故障转移（Failover）：主模型重试耗尽或返回空内容时，依次切换备选模型
	var failoverCfg *adk.ModelFailoverConfig[*schema.Message]
	if failoverModels := global.LLMService.FailoverModels(enum.LLMRoleAgent); len(failoverModels) > 0 {
		failoverCfg = &adk.ModelFailoverConfig[*schema.Message]{
			MaxRetries: uint(len(failoverModels)),
			ShouldFailover: func(ctx context.Context, outputMessage *schema.Message, outputErr error) bool {
				// 如果是任务被新消息主动取消，不切换模型，直接退出
				if ctx.Err() != nil || errors.Is(outputErr, context.Canceled) {
					return false
				}
				return outputErr != nil || isEmptyModelOutput(outputMessage)
			},
			GetFailoverModel: func(_ context.Context, failoverCtx *adk.FailoverContext[*schema.Message]) (model.BaseModel[*schema.Message], []*schema.Message, error) {
				// FailoverAttempt 从 1 开始计数，减 1 对应备选切片下标
				idx := int(failoverCtx.FailoverAttempt) - 1
				if idx < 0 || idx >= len(failoverModels) {
					return nil, nil, failoverCtx.LastErr
				}
				return failoverModels[idx], nil, nil
			},
		}
	}

	// 4. 创建 ADK ChatModelAgent
	agent, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:        "customer_service_agent",
		Description: "面向商城用户的智能客服 ReAct Agent",
		Model:       chatModel,
		// 这里故意不传 Instruction，由上面的 FormatAgent 直接构造完整 messages，避免 ADK 改动提示词顺序影响缓存命中
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: tnCfg,
			// 声明“直返工具”：一旦模型调用 transfer_to_human，工具执行完后直接结束循环，不再继续生成回复
			ReturnDirectly: map[string]bool{
				string(enum.ToolTransferToHuman): true,
			},
		},
		MaxIterations: maxRounds,
		Handlers:      handlers,
		// 同模型瞬时重试：报错或输出为空时最多重试 2 次
		ModelRetryConfig: &adk.ModelRetryConfig{
			MaxRetries: 2,
			ShouldRetry: func(ctx context.Context, retryCtx *adk.TypedRetryContext[*schema.Message]) *adk.TypedRetryDecision[*schema.Message] {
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
		ModelFailoverConfig: failoverCfg,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("初始化ChatModelAgent失败: %w", err)
	}

	// 使用非流式 Runner 执行多轮循环
	runner := adk.NewRunner(ctx, adk.RunnerConfig{
		Agent:           agent,
		EnableStreaming: false,
	})

	// 5. 迭代读取本轮运行产生的所有事件（每次模型输出、每次工具返回都会产出事件）
	iter := runner.Run(ctx, messages)
	var (
		intermediates     []*schema.Message // 只存本轮新产生的助手工具调用与工具结果消息，不含入参历史
		transferTriggered bool
		transferReason    enum.TransferToHuman
		runErr            error
	)

	for {
		event, ok := iter.Next()
		if !ok {
			break // 必须读到迭代器彻底结束，防止后台协程泄漏
		}
		if event == nil {
			continue
		}
		if event.Err != nil {
			// WillRetryError 只是“即将触发重试”的通知事件，记日志后继续等后续结果
			if _, ok := errors.AsType[*adk.WillRetryError](event.Err); ok {
				if global.Log != nil {
					global.Log.Warnf("会话 %d LLM调用触发重试: %v", req.Conversation.ID, event.Err)
				}
				continue
			}
			// 记录首个真正致命的错误，并继续把剩余事件排空
			if runErr == nil {
				runErr = event.Err
			}
			continue
		}
		if event.Output == nil || event.Output.MessageOutput == nil {
			continue
		}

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

		// 检测是否触发了直返转人工工具，并从结果里解析转人工原因
		if mv.Role == schema.Tool && cmp.Or(msg.ToolName, mv.ToolName) == string(enum.ToolTransferToHuman) {
			transferTriggered = true
			transferReason = extractTransferReason(msg.Content)
		}
	}

	// 6. 汇总结果返回给 chat.go
	// 超出最大思考轮数仍未收敛，按“无法处理”转人工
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

	if transferTriggered {
		return &common.LLMComplexResponse{
			TransferToHuman: true,
			TransferReason:  cmp.Or(transferReason, enum.TransferToHuman5),
		}, intermediates, nil
	}

	// 正常生成回复时：把最后一条纯文本助手消息拆出来作为 Reply，并从 intermediates 末尾移除，
	// 防止 chat.go 将 [用户输入 + intermediates + Reply] 写入 Redis 时把最终回复存重复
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

// isEmptyModelOutput 判断模型是否既没返回文本，也没调用任何工具
func isEmptyModelOutput(msg *schema.Message) bool {
	return msg == nil || (strings.TrimSpace(msg.Content) == "" && len(msg.ToolCalls) == 0)
}

// extractTransferReason 从转人工工具返回的 JSON 中读取具体原因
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

// buildReductionMiddleware 构建工具结果缩减中间件，同时返回单轮有效的内存存储后端：
// - 单次结果超长：自动截断并写入内存文件，让模型通过 read_file 按需分段读取。
// - 历史累积超限：清理较早的工具返回内容，仅保留最近 2 轮工具记录，节省上下文 Token。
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

	// 这几个工具本身的返回简短或用于按需回读，不做截断与清理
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

// buildSummarizationMiddleware 构建长对话自动摘要中间件：
// 当消息数或 Token 数达到阈值时，使用 summary 模型把早期对话压缩成摘要，避免超出上下文长度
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

	// 不覆盖 UserInstruction 和 Finalize，沿用 ADK 默认中文摘要提示词及近期用户原话保留策略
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

	// summary 模型异常时，按优先级切换备选模型生成摘要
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
