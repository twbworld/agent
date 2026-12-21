package llm

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	einoopenai "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/twbworld/agent/model/enum"
)

var (
	ErrLLMDown           = errors.New("LLM服务异常或不可用")
	ErrMaxRoundsExceeded = errors.New("超出LLM最大调用次数")
)

type ChatRequest struct {
	Role            enum.LLMRole                                               // 指定模型角色以区分不同的任务槽位(Triage/Agent/Summary)
	Messages        []*schema.Message                                          // 包含系统提示词、上下文历史以及当前最新输入/工具反馈
	Tools           []tool.BaseTool                                            // 可选：如果不为空，则启用原生 Tool Calling 工具调用
	ToolsNodeConfig *compose.ToolsNodeConfig                                   // 可选：ToolsNode 配置（中间件、参数预处理、未知工具兜底等）
	ShouldStop      func(ctx context.Context, toolMsgs []*schema.Message) bool // 可选：工具执行后是否提前终止循环（如转人工）
	SchemaName      enum.SchemaName                                            // 可选：如果不为空，则启用 Structured Outputs(结构化输出)
	Schema          any                                                        // 对应的 JSON Schema 定义
	Strict          bool                                                       // Structured Outputs 的严格模式开关(约束Response的`message.content`文本格式, 如json)
	Temperature     *float32                                                   // LLM热度
	DisableThinking bool                                                       // 是否在底层API关闭LLM思考过程(thinking模式)
	MaxRounds       int                                                        // 自动调用的最大轮数
}

type Service interface {
	Chat(ctx context.Context, req *ChatRequest) (*schema.Message, error)
	ChatAuto(ctx context.Context, req *ChatRequest) ([]*schema.Message, error)
}

type client struct {
	chatModels map[enum.LLMRole]model.ToolCallingChatModel
}

func NewClient(chatModels map[enum.LLMRole]model.ToolCallingChatModel) Service {
	return &client{
		chatModels: chatModels,
	}
}

func (c *client) pickModel(role enum.LLMRole) (model.ToolCallingChatModel, error) {
	if len(c.chatModels) == 0 {
		return nil, errors.New("未找到LLM配置")
	}
	if cm, ok := c.chatModels[role]; ok && cm != nil {
		return cm, nil
	}
	// 容错：没找到对应 Role 的客户端则回退任意可用实例
	for _, cm := range c.chatModels {
		if cm != nil {
			return cm, nil
		}
	}
	return nil, errors.New("未找到指定角色的LLM实例")
}

func (c *client) Chat(ctx context.Context, req *ChatRequest) (*schema.Message, error) {
	if req == nil || len(req.Messages) == 0 {
		return nil, errors.New("LLM请求参数或消息不能为空")
	}

	chatModel, err := c.pickModel(req.Role)
	if err != nil {
		return nil, err
	}

	var opts []model.Option
	if req.Temperature != nil && *req.Temperature > 0 {
		opts = append(opts, model.WithTemperature(*req.Temperature))
	}

	// 装载 Tool Calling
	if len(req.Tools) > 0 {
		toolInfos := make([]*schema.ToolInfo, 0, len(req.Tools))
		for _, t := range req.Tools {
			if t == nil {
				continue
			}
			info, infoErr := t.Info(ctx)
			if infoErr != nil {
				return nil, fmt.Errorf("获取工具元数据失败: %w", infoErr)
			}
			toolInfos = append(toolInfos, info)
		}
		if len(toolInfos) > 0 {
			opts = append(opts, model.WithTools(toolInfos))
		}
	}

	// 合并扩展字段：单次 WithExtraFields 调用避免多处覆盖
	extraFields := make(map[string]any, 2)
	if req.DisableThinking {
		extraFields["enable_thinking"] = false
	}
	// 装载 Structured Outputs
	if req.SchemaName != "" && req.Schema != nil {
		schemaVal, err := toSchemaValue(req.Schema)
		if err != nil {
			return nil, fmt.Errorf("序列化 JSON Schema 失败: %w", err)
		}
		extraFields["response_format"] = map[string]any{
			"type": einoopenai.ChatCompletionResponseFormatTypeJSONSchema,
			"json_schema": map[string]any{
				"name":   string(req.SchemaName),
				"schema": schemaVal,
				"strict": req.Strict,
			},
		}
	}
	if len(extraFields) > 0 {
		opts = append(opts, einoopenai.WithExtraFields(extraFields))
	}

	modelType := "OpenAI"
	if typer, ok := chatModel.(components.Typer); ok {
		modelType = typer.GetType()
	}
	// 独立组件调用注入 RunInfo（保留外部/全局 Handlers），让可观测性切面识别模型角色
	ctx = callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
		Name:      cmp.Or(string(req.Role), "default"),
		Type:      modelType,
		Component: components.ComponentOfChatModel,
	})

	msg, err := chatModel.Generate(ctx, req.Messages, opts...)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %w", ErrLLMDown, err)
	}
	if msg == nil {
		return nil, errors.New("LLM返回空结果")
	}

	// 纯工具调用时 Content 为空
	if msg.Content != "" {
		// 有些LLM平台在Content内用<think>标签装思维链, 去除
		// 有些平台如DeepSeek/百炼则支持单独属性装思维链, 用msg.ReasoningContent取
		msg.Content = filterContent(msg.Content)
	}

	return msg, nil
}

func (c *client) ChatAuto(ctx context.Context, req *ChatRequest) ([]*schema.Message, error) {
	if req == nil || len(req.Messages) == 0 {
		return nil, errors.New("LLM请求参数或消息不能为空")
	}

	maxRounds := req.MaxRounds
	if maxRounds <= 0 {
		maxRounds = 5
	}

	var tnCfg compose.ToolsNodeConfig
	if req.ToolsNodeConfig != nil {
		tnCfg = *req.ToolsNodeConfig
	}
	if len(tnCfg.Tools) == 0 {
		tnCfg.Tools = req.Tools
	}

	var toolsNode *compose.ToolsNode
	if len(tnCfg.Tools) > 0 {
		var err error
		toolsNode, err = compose.NewToolNode(ctx, &tnCfg)
		if err != nil {
			return nil, fmt.Errorf("构建 ToolsNode 失败: %w", err)
		}
	}

	reqClone := *req
	reqClone.Tools = tnCfg.Tools
	reqClone.Messages = make([]*schema.Message, len(req.Messages), len(req.Messages)+maxRounds*2)
	copy(reqClone.Messages, req.Messages)

	for range maxRounds {
		msg, err := c.Chat(ctx, &reqClone)
		if err != nil {
			return reqClone.Messages, err
		}

		if len(msg.ToolCalls) == 0 {
			if msg.Content != "" {
				reqClone.Messages = append(reqClone.Messages, msg)
			}
			return reqClone.Messages, nil
		}

		reqClone.Messages = append(reqClone.Messages, msg)
		if toolsNode == nil {
			return reqClone.Messages, errors.New("LLM请求调用工具，但未配置ToolsNode")
		}

		toolMsgs, err := toolsNode.Invoke(ctx, msg)
		if err != nil {
			return reqClone.Messages, err
		}
		reqClone.Messages = append(reqClone.Messages, toolMsgs...)

		if req.ShouldStop != nil && req.ShouldStop(ctx, toolMsgs) {
			return reqClone.Messages, nil
		}
	}

	return reqClone.Messages, ErrMaxRoundsExceeded
}

func toSchemaValue(raw any) (any, error) {
	switch s := raw.(type) {
	case jsontext.Value:
		return s, nil
	case []byte:
		return jsontext.Value(s), nil
	case string:
		return jsontext.Value(s), nil
	default:
		b, err := json.Marshal(s, json.Deterministic(true))
		if err != nil {
			return nil, err
		}
		return jsontext.Value(b), nil
	}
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

// ParseStructuredOutput 清洗可能残留的 Markdown 代码块围栏，并通过 Eino MessageParser 解析结构化输出
func ParseStructuredOutput[T any](ctx context.Context, parser schema.MessageParser[T], msg *schema.Message) (T, error) {
	var zero T
	if msg == nil {
		return zero, errors.New("LLM返回空消息")
	}

	cleaned := *msg
	cleaned.Content = stripCodeFence(msg.Content)
	return parser.Parse(ctx, &cleaned)
}

func stripCodeFence(raw string) string {
	raw = strings.TrimSpace(raw)
	if after, ok := strings.CutPrefix(raw, "```json"); ok {
		return strings.TrimSpace(strings.TrimSuffix(after, "```"))
	}
	if after, ok := strings.CutPrefix(raw, "```"); ok {
		return strings.TrimSpace(strings.TrimSuffix(after, "```"))
	}
	return raw
}
