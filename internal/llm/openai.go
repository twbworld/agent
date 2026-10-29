package llm

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/sashabaranov/go-openai"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/model/enum"
)

type CtxKey string

const DisableThinkingKey CtxKey = "disable_thinking"

var (
	ErrLLMDown           = errors.New("LLM服务异常或不可用")
	ErrStopAuto          = errors.New("stop auto chat")
	ErrMaxRoundsExceeded = errors.New("超出LLM最大调用次数")
)

type ChatRequest struct {
	Role            enum.LLMRole // 指定模型角色以区分不同的任务槽位(Triage/Agent/Summary)
	SystemPrompt    enum.Prompt
	Messages        []common.LLMMessage // 包含上下文历史以及当前最新输入/工具反馈
	Tools           []openai.Tool       // 可选：如果不为空，则启用原生 Tool Calling 工具调用
	SchemaName      enum.SchemaName     // 可选：如果不为空，则启用 Structured Outputs(结构化输出)
	Schema          any                 // 对应的 JSON Schema 定义
	Strict          bool                // Structured Outputs 的严格模式开关(约束Response的`message.content`文本格式, 如json)
	Temperature     *float32            // LLM热度
	DisableThinking bool                // 是否在底层API关闭LLM思考过程(thinking模式)
	MaxRounds       int                 // 自动调用的最大轮数
}

type Service interface {
	Chat(ctx context.Context, req *ChatRequest) (*openai.ChatCompletionMessage, error)
	ChatAuto(ctx context.Context, req *ChatRequest, toolHandler func(context.Context, string, string) (string, error)) ([]common.LLMMessage, error)
}

type client struct {
	llmClients map[enum.LLMRole]*openai.Client
	llmConfigs map[enum.LLMRole]*config.LLM
}

func NewClient(log *logrus.Logger, clients map[enum.LLMRole]*openai.Client, configs map[enum.LLMRole]*config.LLM) Service {
	return &client{
		llmClients: clients,
		llmConfigs: configs,
	}
}

func (c *client) Chat(ctx context.Context, req *ChatRequest) (*openai.ChatCompletionMessage, error) {
	// O(1) 哈希查找配置
	llmConfig, ok := c.llmConfigs[req.Role]
	if !ok {
		// 容错：没找到对应Role，尝试取任意一个
		for _, v := range c.llmConfigs {
			llmConfig = v
			break
		}
		if llmConfig == nil {
			return nil, errors.New("未找到LLM配置")
		}
	}

	if req.DisableThinking {
		ctx = context.WithValue(ctx, DisableThinkingKey, true)
	}

	messages := make([]openai.ChatCompletionMessage, 0, len(req.Messages)+1)
	if req.SystemPrompt != "" {
		messages = append(messages, openai.ChatCompletionMessage{
			Role:    openai.ChatMessageRoleSystem,
			Content: string(req.SystemPrompt),
		})
	}
	for _, msg := range req.Messages {
		messages = append(messages, openai.ChatCompletionMessage{
			Role:       msg.Role,
			Content:    msg.Content,
			ToolCalls:  msg.ToolCalls,
			ToolCallID: msg.ToolCallID,
			Name:       msg.Name,
		})
	}

	openaiReq := openai.ChatCompletionRequest{
		Model:    llmConfig.Model,
		Messages: messages,
	}

	// 装载 Tool Calling
	if len(req.Tools) > 0 {
		openaiReq.Tools = req.Tools
	}

	if temp := cmp.Or(req.Temperature, llmConfig.Temperature); temp != nil && *temp > 0 {
		openaiReq.Temperature = *temp
	}
	// 装载 Structured Outputs
	if req.SchemaName != "" && req.Schema != nil {
		var schemaMarshaler json.Marshaler
		switch s := req.Schema.(type) {
		case json.Marshaler:
			schemaMarshaler = s
		case []byte:
			schemaMarshaler = jsontext.Value(s)
		case string:
			schemaMarshaler = jsontext.Value(s)
		default:
			b, err := json.Marshal(req.Schema)
			if err != nil {
				return nil, fmt.Errorf("序列化 JSON Schema 失败: %w", err)
			}
			schemaMarshaler = jsontext.Value(b)
		}

		openaiReq.ResponseFormat = &openai.ChatCompletionResponseFormat{
			Type: openai.ChatCompletionResponseFormatTypeJSONSchema,
			JSONSchema: &openai.ChatCompletionResponseFormatJSONSchema{
				Name:   string(req.SchemaName),
				Schema: schemaMarshaler,
				Strict: req.Strict,
			},
		}
	}

	llmClient, ok := c.llmClients[req.Role]
	if !ok {
		// 容错：没找到客户端则回退任意可用实例
		for _, v := range c.llmClients {
			llmClient = v
			break
		}
		if llmClient == nil {
			return nil, errors.New("未找到指定角色的LLM实例")
		}
	}

	resp, err := llmClient.CreateChatCompletion(ctx, openaiReq)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrLLMDown, err)
	}
	if len(resp.Choices) == 0 {
		return nil, errors.New("LLM返回空结果")
	}

	msg := resp.Choices[0].Message
	// 纯工具调用时 Content 为空
	if msg.Content != "" {
		// 有些LLM平台在Content内用<think>标签装思维链, 去除
		// 有些平台如DeepSeek/百炼则支持单独属性装思维链, 用msg.ReasoningContent取
		msg.Content = filterContent(msg.Content)
	}

	return &msg, nil
}

func (c *client) ChatAuto(ctx context.Context, req *ChatRequest, toolHandler func(context.Context, string, string) (string, error)) ([]common.LLMMessage, error) {
	maxRounds := req.MaxRounds
	if maxRounds <= 0 {
		maxRounds = 5
	}

	reqClone := *req
	reqClone.Messages = make([]common.LLMMessage, len(req.Messages), len(req.Messages)+maxRounds*2)
	copy(reqClone.Messages, req.Messages)

	for i := 0; i < maxRounds; i++ {
		msg, err := c.Chat(ctx, &reqClone)
		if err != nil {
			return reqClone.Messages, err
		}

		if len(msg.ToolCalls) == 0 {
			if msg.Content != "" {
				reqClone.Messages = append(reqClone.Messages, common.LLMMessage{
					Role:    openai.ChatMessageRoleAssistant,
					Content: msg.Content,
				})
			}
			return reqClone.Messages, nil
		}

		reqClone.Messages = append(reqClone.Messages, common.LLMMessage{
			Role:      openai.ChatMessageRoleAssistant,
			Content:   msg.Content,
			ToolCalls: msg.ToolCalls,
		})

		var stop bool
		var mu sync.Mutex
		toolMsgs := make([]common.LLMMessage, len(msg.ToolCalls))

		// 并发执行所有 Tool Calling
		g, gCtx := errgroup.WithContext(ctx)
		for idx, toolCall := range msg.ToolCalls {
			g.Go(func() error {
				result, err := toolHandler(gCtx, toolCall.Function.Name, toolCall.Function.Arguments)

				// 业务端要求提前中止循环 (如触发了转人工)
				if errors.Is(err, ErrStopAuto) {
					mu.Lock()
					stop = true
					mu.Unlock()
					return nil
				}

				toolMsg := common.LLMMessage{
					Role:       openai.ChatMessageRoleTool,
					Content:    result,
					ToolCallID: toolCall.ID,
					Name:       toolCall.Function.Name,
				}
				if err != nil {
					toolMsg.Content = fmt.Sprintf("执行出错：%v", err)
				}

				mu.Lock()
				toolMsgs[idx] = toolMsg
				mu.Unlock()
				return nil
			})
		}
		_ = g.Wait()

		// 顺序追加合法的工具返回消息
		for _, tm := range toolMsgs {
			if tm.ToolCallID != "" {
				reqClone.Messages = append(reqClone.Messages, tm)
			}
		}

		// 匹配到业务终止指令，携带最新历史直接返回
		if stop {
			return reqClone.Messages, nil
		}
	}

	return reqClone.Messages, ErrMaxRoundsExceeded
}

func filterContent(rawAnswer string) string {
	startTag, endTag := "<think>", "</think>"
	sIdx := strings.Index(rawAnswer, startTag)
	eIdx := strings.Index(rawAnswer, endTag)

	if sIdx != -1 && eIdx != -1 && eIdx > sIdx {
		return strings.TrimSpace(rawAnswer[:sIdx] + rawAnswer[eIdx+len(endTag):])
	}
	if parts := strings.SplitN(rawAnswer, startTag, 2); len(parts) > 1 {
		return strings.TrimSpace(parts[1])
	}
	return strings.TrimSpace(rawAnswer)
}
