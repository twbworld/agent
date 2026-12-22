package llm

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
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

	// roleFallbackOrder 定义角色缺省或 Failover 时的确定性回退优先级
	roleFallbackOrder = map[enum.LLMRole][]enum.LLMRole{
		enum.LLMRoleAgent:   {enum.LLMRoleSummary, enum.LLMRoleTriage},
		enum.LLMRoleTriage:  {enum.LLMRoleSummary, enum.LLMRoleAgent},
		enum.LLMRoleSummary: {enum.LLMRoleAgent, enum.LLMRoleTriage},
	}

	_ model.ToolCallingChatModel = (*roleChatModel)(nil)
	_ components.Typer           = (*roleChatModel)(nil)
	_ components.Checker         = (*roleChatModel)(nil)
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
	// ChatModel 按角色获取已适配可观测性与输出清洗的 ToolCallingChatModel 实例
	ChatModel(role enum.LLMRole) (model.ToolCallingChatModel, error)
	// FailoverModels 获取指定角色可用的备选（Failover）模型列表（按优先级确定性排序）
	FailoverModels(role enum.LLMRole) []model.ToolCallingChatModel
}

// ClientOption 定义 LLM 客户端可选配置项
type ClientOption func(*client)

// WithFailoverModels 为指定角色追加显式备选模型列表（优先级高于跨角色兜底模型）
func WithFailoverModels(role enum.LLMRole, models ...model.ToolCallingChatModel) ClientOption {
	return func(c *client) {
		for _, m := range models {
			if m == nil {
				continue
			}
			c.failovers[role] = append(c.failovers[role], wrapRoleModel(role, m))
		}
	}
}

type client struct {
	chatModels map[enum.LLMRole]*roleChatModel
	failovers  map[enum.LLMRole][]*roleChatModel
}

func NewClient(chatModels map[enum.LLMRole]model.ToolCallingChatModel, opts ...ClientOption) Service {
	wrapped := make(map[enum.LLMRole]*roleChatModel, len(chatModels))
	for role, cm := range chatModels {
		if cm == nil {
			continue
		}
		wrapped[role] = wrapRoleModel(role, cm)
	}

	c := &client{
		chatModels: wrapped,
		failovers:  make(map[enum.LLMRole][]*roleChatModel),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

func (c *client) ChatModel(role enum.LLMRole) (model.ToolCallingChatModel, error) {
	return c.pickModel(role)
}

func (c *client) FailoverModels(role enum.LLMRole) []model.ToolCallingChatModel {
	if c == nil {
		return nil
	}

	primary, _ := c.pickModel(role)
	explicit := c.failovers[role]

	res := make([]model.ToolCallingChatModel, 0, len(explicit)+len(c.chatModels))
	seen := make(map[*roleChatModel]struct{}, len(explicit)+len(c.chatModels))
	if primary != nil {
		seen[primary] = struct{}{}
	}

	appendIfNew := func(m *roleChatModel) {
		if m == nil {
			return
		}
		if _, ok := seen[m]; ok {
			return
		}
		seen[m] = struct{}{}
		res = append(res, m)
	}

	// 1. 优先返回显式注册的备选模型
	for _, m := range explicit {
		appendIfNew(m)
	}

	// 2. 按预设优先级追加其他可用角色模型
	for _, fallbackRole := range roleFallbackOrder[role] {
		if m, ok := c.chatModels[fallbackRole]; ok {
			appendIfNew(m)
		}
	}

	// 3. 排序追加其余自定义角色模型，确保顺序确定
	if len(c.chatModels) > 0 {
		otherRoles := make([]enum.LLMRole, 0, len(c.chatModels))
		for r := range c.chatModels {
			otherRoles = append(otherRoles, r)
		}
		slices.Sort(otherRoles)
		for _, r := range otherRoles {
			appendIfNew(c.chatModels[r])
		}
	}

	return res
}

func (c *client) pickModel(role enum.LLMRole) (*roleChatModel, error) {
	if c == nil || (len(c.chatModels) == 0 && len(c.failovers) == 0) {
		return nil, errors.New("未找到LLM配置")
	}
	if cm, ok := c.chatModels[role]; ok && cm != nil {
		return cm, nil
	}
	// 容错：按确定性优先级回退可用角色模型
	for _, fallbackRole := range roleFallbackOrder[role] {
		if cm, ok := c.chatModels[fallbackRole]; ok && cm != nil {
			return cm, nil
		}
	}
	if len(c.chatModels) > 0 {
		roles := make([]enum.LLMRole, 0, len(c.chatModels))
		for r := range c.chatModels {
			roles = append(roles, r)
		}
		slices.Sort(roles)
		for _, r := range roles {
			if cm := c.chatModels[r]; cm != nil {
				return cm, nil
			}
		}
	}
	if list := c.failovers[role]; len(list) > 0 && list[0] != nil {
		return list[0], nil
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

	return chatModel.Generate(ctx, req.Messages, opts...)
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

// roleChatModel 为底层 ChatModel 绑定角色 RunInfo 与输出清洗，确保直连 ADK 时切面与能力不丢失
type roleChatModel struct {
	role  enum.LLMRole
	inner model.ToolCallingChatModel
}

func wrapRoleModel(role enum.LLMRole, inner model.ToolCallingChatModel) *roleChatModel {
	if existing, ok := inner.(*roleChatModel); ok {
		if existing.role == role {
			return existing
		}
		inner = existing.inner
	}
	return &roleChatModel{
		role:  role,
		inner: inner,
	}
}

func (m *roleChatModel) GetType() string {
	if m != nil {
		if typer, ok := m.inner.(components.Typer); ok {
			return typer.GetType()
		}
	}
	return "OpenAI"
}

// IsCallbacksEnabled 声明由适配器接管回调上下文，防止 Graph/ADK 节点名覆盖角色 RunInfo.Name
func (m *roleChatModel) IsCallbacksEnabled() bool {
	return true
}

func (m *roleChatModel) withRoleRunInfo(ctx context.Context) context.Context {
	// 继承外部/ADK Handlers 并重写 RunInfo.Name 为模型角色，使 callback.go 稳定识别 role
	return callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
		Name:      cmp.Or(string(m.role), "default"),
		Type:      m.GetType(),
		Component: components.ComponentOfChatModel,
	})
}

func (m *roleChatModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	if m == nil || m.inner == nil {
		return nil, errors.New("ChatModel实例未初始化")
	}

	cbCtx := m.withRoleRunInfo(ctx)
	manualCB := !components.IsCallbacksEnabled(m.inner)
	if manualCB {
		cbCtx = callbacks.OnStart(cbCtx, &model.CallbackInput{
			Messages: input,
		})
	}

	msg, err := m.inner.Generate(cbCtx, input, opts...)
	if err != nil {
		if manualCB {
			callbacks.OnError(cbCtx, err)
		}
		return nil, wrapLLMError(ctx, err)
	}
	if msg == nil {
		emptyErr := errors.New("LLM返回空结果")
		if manualCB {
			callbacks.OnError(cbCtx, emptyErr)
		}
		return nil, emptyErr
	}

	if manualCB {
		callbacks.OnEnd(cbCtx, &model.CallbackOutput{Message: msg})
	}

	// 纯工具调用时 Content 为空
	if msg.Content != "" {
		// 有些LLM平台在Content内用<think>标签装思维链, 去除
		// 有些平台如DeepSeek/百炼则支持单独属性装思维链, 用msg.ReasoningContent取
		out := *msg
		out.Content = filterContent(msg.Content)
		return &out, nil
	}
	return msg, nil
}

func (m *roleChatModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	if m == nil || m.inner == nil {
		return nil, errors.New("ChatModel实例未初始化")
	}

	cbCtx := m.withRoleRunInfo(ctx)
	manualCB := !components.IsCallbacksEnabled(m.inner)
	if manualCB {
		cbCtx = callbacks.OnStart(cbCtx, &model.CallbackInput{
			Messages: input,
		})
	}

	sr, err := m.inner.Stream(cbCtx, input, opts...)
	if err != nil {
		if manualCB {
			callbacks.OnError(cbCtx, err)
		}
		return nil, wrapLLMError(ctx, err)
	}

	if manualCB {
		var outStream *schema.StreamReader[*model.CallbackOutput]
		_, outStream = callbacks.OnEndWithStreamOutput(cbCtx, schema.StreamReaderWithConvert(sr, func(msg *schema.Message) (*model.CallbackOutput, error) {
			return &model.CallbackOutput{Message: msg}, nil
		}))
		sr = schema.StreamReaderWithConvert(outStream, func(out *model.CallbackOutput) (*schema.Message, error) {
			if out == nil || out.Message == nil {
				return nil, schema.ErrNoValue
			}
			return out.Message, nil
		})
	}

	return wrapThinkFilterStream(sr), nil
}

func (m *roleChatModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	if m == nil || m.inner == nil {
		return nil, errors.New("ChatModel实例未初始化")
	}
	bound, err := m.inner.WithTools(tools)
	if err != nil {
		return nil, err
	}
	if bound == nil {
		return nil, errors.New("绑定工具后的ChatModel为空")
	}
	// ADK 绑定工具后会使用新返回实例，必须重新包装以保留角色识别与 <think> 清洗
	return &roleChatModel{
		role:  m.role,
		inner: bound,
	}, nil
}

func wrapLLMError(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return err
	}
	if errors.Is(err, ErrLLMDown) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrLLMDown, err)
}

// wrapThinkFilterStream 在流式输出中跨分片剥离 <think>...</think> 思考块
func wrapThinkFilterStream(sr *schema.StreamReader[*schema.Message]) *schema.StreamReader[*schema.Message] {
	if sr == nil {
		return nil
	}
	outReader, outWriter := schema.Pipe[*schema.Message](16)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				outWriter.Send(nil, fmt.Errorf("stream filter panic: %v", p))
			}
			outWriter.Close()
			sr.Close()
		}()

		var (
			inThink               bool
			trimLeadingAfterThink bool
			buf                   string
		)

		for {
			chunk, err := sr.Recv()
			if err != nil {
				if errors.Is(err, io.EOF) {
					if !inThink && buf != "" {
						outWriter.Send(schema.AssistantMessage(buf, nil), nil)
					}
					return
				}
				outWriter.Send(nil, err)
				return
			}
			if chunk == nil {
				continue
			}

			// 无文本增量（如纯 ToolCalls、Usage 等元数据分片）直接透传
			if chunk.Content == "" {
				if outWriter.Send(chunk, nil) {
					return
				}
				continue
			}

			buf += chunk.Content
			var out strings.Builder
			for len(buf) > 0 {
				if inThink {
					if _, after, ok := strings.Cut(buf, "</think>"); ok {
						inThink = false
						trimLeadingAfterThink = true
						buf = after
						continue
					}
					keep := trailingPrefixLen(buf, "</think>")
					buf = buf[len(buf)-keep:]
					break
				}

				if trimLeadingAfterThink {
					buf = strings.TrimLeft(buf, " \t\r\n")
					if len(buf) == 0 {
						break
					}
					trimLeadingAfterThink = false
				}

				if before, after, ok := strings.Cut(buf, "<think>"); ok {
					out.WriteString(before)
					inThink = true
					buf = after
					continue
				}

				keep := trailingPrefixLen(buf, "<think>")
				if safeLen := len(buf) - keep; safeLen > 0 {
					out.WriteString(buf[:safeLen])
					buf = buf[safeLen:]
				}
				break
			}

			emitContent := out.String()
			if emitContent == "" && len(chunk.ToolCalls) == 0 && chunk.ResponseMeta == nil && chunk.ReasoningContent == "" && len(chunk.Extra) == 0 {
				continue
			}

			msgCopy := *chunk
			msgCopy.Content = emitContent
			if outWriter.Send(&msgCopy, nil) {
				return
			}
		}
	}()
	return outReader
}

func trailingPrefixLen(s, tag string) int {
	maxCheck := min(len(s), len(tag)-1)
	for k := maxCheck; k > 0; k-- {
		if strings.HasSuffix(s, tag[:k]) {
			return k
		}
	}
	return 0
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
