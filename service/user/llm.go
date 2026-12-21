package user

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/sashabaranov/go-openai"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	serviceCommon "github.com/twbworld/agent/service/common"
)

type LLMService interface {
	Triage(ctx context.Context, content string, history []common.LLMMessage, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error)
	// RunReActLoop 控制着LLM进行"思考-调用-观察"的多轮循环，并处理最终响应
	RunReActLoop(ctx context.Context, req *common.ChatRequest, referenceDocs []dao.SearchResult, history []common.LLMMessage, sender common.Sender) (*common.LLMComplexResponse, []common.LLMMessage, error)
}

type llmService struct {
	alert        serviceCommon.AlertService
	prompts      llm.PromptManager
	tools        ToolManager
	triageParser schema.MessageParser[common.TriageResult]
}

func NewLLMService(alert serviceCommon.AlertService, prompts llm.PromptManager, tools ToolManager) LLMService {
	return &llmService{
		alert:   alert,
		prompts: prompts,
		tools:   tools,
		triageParser: schema.NewMessageJSONParser[common.TriageResult](&schema.MessageJSONParseConfig{
			ParseFrom: schema.MessageParseFromContent,
		}),
	}
}

func (s *llmService) Triage(ctx context.Context, content string, history []common.LLMMessage, retrievedQuestions []string, sender common.Sender) (*common.TriageResult, error) {
	if global.LLMService == nil {
		return nil, fmt.Errorf("LLM客户端未初始化")
	}
	if s.prompts == nil {
		return nil, errors.New("Prompt服务未初始化")
	}

	// 按 Context(键已排序) -> RAG问题 -> 用户输入 的确定性顺序格式化提示词
	messages, err := s.prompts.FormatTriage(ctx, llm.TriagePromptInput{
		Content:            content,
		History:            toSchemaMessages(history),
		RetrievedQuestions: retrievedQuestions,
		Sender:             sender,
	})
	if err != nil {
		return nil, fmt.Errorf("格式化分诊台提示词失败: %w", err)
	}

	// 调用小模型,使用结构化输出
	respMsg, err := global.LLMService.Chat(ctx, &llm.ChatRequest{
		Role:            enum.LLMRoleTriage,
		Messages:        messages,
		SchemaName:      enum.SchemaNameTriage,
		Schema:          buildTriageSchema(len(retrievedQuestions)),
		Strict:          true,
		DisableThinking: true,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("分诊台LLM调用失败: %w", err)
	}

	triageResult, err := llm.ParseStructuredOutput(ctx, s.triageParser, respMsg)
	if err != nil {
		return nil, fmt.Errorf("解析分诊台返回的JSON失败: %w, 原始返回: %s", err, respMsg.Content)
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

func (s *llmService) RunReActLoop(ctx context.Context, req *common.ChatRequest, referenceDocs []dao.SearchResult, history []common.LLMMessage, sender common.Sender) (*common.LLMComplexResponse, []common.LLMMessage, error) {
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

	if req.Conversation.ID != 0 {
		ctx = WithConversationID(ctx, req.Conversation.ID)
	}
	ctx, transferSignal := WithTransferSignal(ctx)

	tools, err := s.tools.BuildAgentTools(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("装配工具列表失败: %w", err)
	}
	tnCfg := s.tools.BuildToolsNodeConfig(ctx, tools, sender)

	maxRounds := int(*global.Config().Ai.MaxReActRounds)

	// 能够确保后续工具调用的 N 个回合之间始终保持绝对连贯且越来越长的 KV 前缀，实现 100% 缓存命中。
	messages, err := s.prompts.FormatAgent(ctx, llm.AgentPromptInput{
		Content:       req.Content,
		History:       toSchemaMessages(history),
		ReferenceDocs: toReferenceDocs(referenceDocs),
		Sender:        sender,
		Location:      global.Tz,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("格式化Agent提示词失败: %w", err)
	}

	chatReq := &llm.ChatRequest{
		Role:            enum.LLMRoleAgent,
		Messages:        messages,
		Tools:           tools,
		ToolsNodeConfig: &tnCfg,
		MaxRounds:       maxRounds,
		ShouldStop: func(_ context.Context, _ []*schema.Message) bool {
			return transferSignal.IsTriggered()
		},
	}

	finalMsgs, err := global.LLMService.ChatAuto(ctx, chatReq)
	originalLen := len(messages)
	intermediates := toCommonMessages(finalMsgs[min(originalLen, len(finalMsgs)):])

	// 处理兜底强制退出
	if errors.Is(err, llm.ErrMaxRoundsExceeded) {
		global.Log.Warnf("会话 %d 超出了 ReAct 循环最大次数，强制兜底转人工。", req.Conversation.ID)
		return &common.LLMComplexResponse{
			TransferToHuman: true,
			TransferReason:  enum.TransferToHuman5,
		}, intermediates, nil
	} else if err != nil {
		return nil, intermediates, fmt.Errorf("调用LLM失败: %w", err)
	}

	if transferSignal.IsTriggered() {
		return &common.LLMComplexResponse{
			TransferToHuman: true,
			TransferReason:  transferSignal.Reason(),
		}, intermediates, nil
	}

	// 提取最终回复并剥离末尾助手消息，避免与 chat.go 追加逻辑重复写入历史
	var finalReply string
	end := len(finalMsgs)
	if end > originalLen {
		lastMsg := finalMsgs[end-1]
		if lastMsg != nil && lastMsg.Role == schema.Assistant && len(lastMsg.ToolCalls) == 0 {
			finalReply = lastMsg.Content
			end--
		}
	}

	var intermediateMsgs []common.LLMMessage
	if end > originalLen {
		intermediateMsgs = toCommonMessages(finalMsgs[originalLen:end])
	}

	return &common.LLMComplexResponse{
		TransferToHuman: false,
		Reply:           finalReply,
	}, intermediateMsgs, nil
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

func toSchemaMessages(msgs []common.LLMMessage) []*schema.Message {
	if len(msgs) == 0 {
		return nil
	}
	res := make([]*schema.Message, len(msgs))
	for i, msg := range msgs {
		sm := &schema.Message{
			Role:       schema.RoleType(msg.Role),
			Content:    msg.Content,
			Name:       msg.Name,
			ToolCallID: msg.ToolCallID,
			ToolCalls:  toSchemaToolCalls(msg.ToolCalls),
		}
		if sm.Role == schema.Tool {
			sm.ToolName = msg.Name
		}
		res[i] = sm
	}
	return res
}

func toCommonMessages(msgs []*schema.Message) []common.LLMMessage {
	if len(msgs) == 0 {
		return nil
	}
	res := make([]common.LLMMessage, 0, len(msgs))
	for _, msg := range msgs {
		if msg == nil {
			continue
		}
		name := msg.Name
		if msg.Role == schema.Tool {
			name = cmp.Or(msg.ToolName, msg.Name)
		}
		res = append(res, common.LLMMessage{
			Role:       string(msg.Role),
			Content:    msg.Content,
			ToolCalls:  toOpenAIToolCalls(msg.ToolCalls),
			ToolCallID: msg.ToolCallID,
			Name:       name,
		})
	}
	return res
}

func toSchemaToolCalls(calls []openai.ToolCall) []schema.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	res := make([]schema.ToolCall, len(calls))
	for i, tc := range calls {
		res[i] = schema.ToolCall{
			Index: tc.Index,
			ID:    tc.ID,
			Type:  string(tc.Type),
			Function: schema.FunctionCall{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		}
	}
	return res
}

func toOpenAIToolCalls(calls []schema.ToolCall) []openai.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	res := make([]openai.ToolCall, len(calls))
	for i, tc := range calls {
		res[i] = openai.ToolCall{
			Index: tc.Index,
			ID:    tc.ID,
			Type:  openai.ToolType(tc.Type),
			Function: openai.FunctionCall{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		}
	}
	return res
}
