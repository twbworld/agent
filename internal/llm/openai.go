package llm

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"

	einoopenai "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/model/enum"
)

var (
	ErrLLMDown = errors.New("LLM服务异常或不可用")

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

type Service interface {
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

type roleModelOptions struct {
	disableThinking bool
	structured      *structuredOutputSpec
}

type structuredOutputSpec struct {
	name   enum.SchemaName
	schema any
	strict bool
}

// WithDisableThinking 关闭兼容端点的思考过程（enable_thinking=false）
func WithDisableThinking() model.Option {
	return model.WrapImplSpecificOptFn(func(o *roleModelOptions) {
		o.disableThinking = true
	})
}

// WithStructuredOutput 为单次请求启用 Structured Outputs（response_format=json_schema）
func WithStructuredOutput(name enum.SchemaName, jsonSchema any, strict bool) model.Option {
	return model.WrapImplSpecificOptFn(func(o *roleModelOptions) {
		o.structured = &structuredOutputSpec{
			name:   name,
			schema: jsonSchema,
			strict: strict,
		}
	})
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

// StructuredRunnerOption 定义结构化输出编排执行器的可选配置
type StructuredRunnerOption[T any] func(*StructuredRunner[T])

// WithPostProcess 追加结构化结果后处理/校验 Lambda（入参 T，出参 T）
func WithPostProcess[T any](fn func(context.Context, T) (T, error)) StructuredRunnerOption[T] {
	return func(r *StructuredRunner[T]) {
		if fn != nil {
			r.post = compose.InvokableLambda(fn)
		}
	}
}

// WithStructuredRetries 设置主模型调用或解析失败时的重试次数（默认 1）
func WithStructuredRetries[T any](maxRetries int) StructuredRunnerOption[T] {
	return func(r *StructuredRunner[T]) {
		if maxRetries >= 0 {
			r.maxRetries = maxRetries
		}
	}
}

// WithStructuredLogger 注入日志器，用于记录重试与 Failover 告警
func WithStructuredLogger[T any](log *logrus.Logger) StructuredRunnerOption[T] {
	return func(r *StructuredRunner[T]) {
		r.log = log
	}
}

// StructuredRunner 基于 Eino compose.Chain 封装结构化输出链路（ChatModel -> 输出清洗 -> MessageParser -> 后处理），
// 并提供主模型重试与跨模型 Failover 容灾能力
type StructuredRunner[T any] struct {
	role       enum.LLMRole
	parser     schema.MessageParser[T]
	post       *compose.Lambda
	maxRetries int
	log        *logrus.Logger

	mu     sync.RWMutex
	chains map[model.BaseChatModel]compose.Runnable[[]*schema.Message, T]
}

// NewStructuredRunner 创建结构化输出编排执行器
func NewStructuredRunner[T any](role enum.LLMRole, parser schema.MessageParser[T], opts ...StructuredRunnerOption[T]) *StructuredRunner[T] {
	r := &StructuredRunner[T]{
		role:       role,
		parser:     parser,
		maxRetries: 1,
		chains:     make(map[model.BaseChatModel]compose.Runnable[[]*schema.Message, T], 4),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// Run 执行结构化输出链路；当主模型调用失败、输出为空或 JSON 解析异常时自动重试并按优先级 Failover
func (r *StructuredRunner[T]) Run(ctx context.Context, svc Service, messages []*schema.Message, opts ...model.Option) (T, error) {
	var zero T
	if r == nil || r.parser == nil {
		return zero, errors.New("StructuredRunner未初始化")
	}
	if svc == nil {
		return zero, errors.New("LLM客户端未初始化")
	}
	if len(messages) == 0 {
		return zero, errors.New("LLM请求消息不能为空")
	}

	primary, err := svc.ChatModel(r.role)
	if err != nil {
		return zero, err
	}
	failovers := svc.FailoverModels(r.role)

	candidates := make([]model.ToolCallingChatModel, 0, 1+len(failovers))
	candidates = append(candidates, primary)
	candidates = append(candidates, failovers...)

	var invokeOpts []compose.Option
	if len(opts) > 0 {
		invokeOpts = []compose.Option{compose.WithChatModelOption(opts...)}
	}

	var lastErr error
	for idx, cm := range candidates {
		attempts := 1
		if idx == 0 {
			attempts += r.maxRetries
		}
		for attempt := 1; attempt <= attempts; attempt++ {
			if ctx.Err() != nil {
				return zero, ctx.Err()
			}
			runnable, compileErr := r.getOrCompile(cm)
			if compileErr != nil {
				return zero, fmt.Errorf("编译结构化Chain失败: %w", compileErr)
			}

			out, runErr := runnable.Invoke(ctx, messages, invokeOpts...)
			if runErr == nil {
				return out, nil
			}
			if errors.Is(runErr, context.Canceled) || ctx.Err() != nil {
				return zero, runErr
			}
			lastErr = runErr

			if r.log != nil {
				if attempt < attempts {
					r.log.Warnf("[LLM][%s] 结构化生成异常，准备第%d次重试: %v", r.role, attempt, runErr)
				} else if idx+1 < len(candidates) {
					r.log.Warnf("[LLM][%s] 模型调用/解析失败，切换备选模型(%d/%d): %v", r.role, idx+1, len(failovers), runErr)
				}
			}
		}
	}

	return zero, lastErr
}

func (r *StructuredRunner[T]) getOrCompile(cm model.BaseChatModel) (compose.Runnable[[]*schema.Message, T], error) {
	r.mu.RLock()
	if cached, ok := r.chains[cm]; ok {
		r.mu.RUnlock()
		return cached, nil
	}
	r.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	if cached, ok := r.chains[cm]; ok {
		return cached, nil
	}

	chain := compose.NewChain[[]*schema.Message, T]()
	chain.
		AppendChatModel(cm).
		AppendLambda(compose.InvokableLambda(stripCodeFenceMessage), compose.WithNodeName("strip_code_fence")).
		AppendLambda(compose.MessageParser(r.parser), compose.WithNodeName("message_parser"))
	if r.post != nil {
		chain.AppendLambda(r.post, compose.WithNodeName("post_process"))
	}

	runnable, err := chain.Compile(context.Background(), compose.WithGraphName("structured_"+string(r.role)))
	if err != nil {
		return nil, err
	}
	// 防止配置热重载后旧模型实例长期滞留缓存
	if len(r.chains) >= 16 {
		clear(r.chains)
	}
	r.chains[cm] = runnable
	return runnable, nil
}

// roleChatModel 为底层 ChatModel 绑定角色 RunInfo 与输出清洗，确保直连 ADK/Chain 时切面与能力不丢失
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

func (m *roleChatModel) applyModelOptions(opts []model.Option) ([]model.Option, error) {
	custom := model.GetImplSpecificOptions(&roleModelOptions{}, opts...)
	if !custom.disableThinking && custom.structured == nil {
		return opts, nil
	}

	// 单次 WithExtraFields 调用合并扩展字段，避免多处覆盖
	extraFields := make(map[string]any, 2)
	if custom.disableThinking {
		extraFields["enable_thinking"] = false
	}
	if custom.structured != nil && custom.structured.name != "" && custom.structured.schema != nil {
		schemaVal, err := toSchemaValue(custom.structured.schema)
		if err != nil {
			return nil, fmt.Errorf("序列化 JSON Schema 失败: %w", err)
		}
		extraFields["response_format"] = map[string]any{
			"type": einoopenai.ChatCompletionResponseFormatTypeJSONSchema,
			"json_schema": map[string]any{
				"name":   string(custom.structured.name),
				"schema": schemaVal,
				"strict": custom.structured.strict,
			},
		}
	}
	if len(extraFields) == 0 {
		return opts, nil
	}

	merged := make([]model.Option, len(opts), len(opts)+1)
	copy(merged, opts)
	return append(merged, einoopenai.WithExtraFields(extraFields)), nil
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

	finalOpts, err := m.applyModelOptions(opts)
	if err != nil {
		if manualCB {
			callbacks.OnError(cbCtx, err)
		}
		return nil, err
	}

	msg, err := m.inner.Generate(cbCtx, input, finalOpts...)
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

	finalOpts, err := m.applyModelOptions(opts)
	if err != nil {
		if manualCB {
			callbacks.OnError(cbCtx, err)
		}
		return nil, err
	}

	sr, err := m.inner.Stream(cbCtx, input, finalOpts...)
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
	if err == nil {
		return nil
	}
	// 上下文取消/超时或网络超时属于调用方预算或单次请求超时，不包装为 ErrLLMDown，以便上层（如分诊台）按需降级
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (ctx != nil && ctx.Err() != nil) {
		return err
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return err
	}
	if errors.Is(err, ErrLLMDown) {
		return err
	}
	// 客户端请求参数/能力不兼容等 4xx 错误（排除 401/403 鉴权与 429 限流）不视为服务彻底不可用
	if isClientRequestError(err) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrLLMDown, err)
}

func isClientRequestError(err error) bool {
	const marker = "status code: "
	_, after, ok := strings.Cut(err.Error(), marker)
	if !ok {
		return false
	}
	codeStr := after
	if idx := strings.IndexAny(after, ", \r\n"); idx != -1 {
		codeStr = after[:idx]
	}
	code, convErr := strconv.Atoi(codeStr)
	if convErr != nil {
		return false
	}
	return code >= 400 && code < 500 && code != 401 && code != 403 && code != 429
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

func stripCodeFenceMessage(_ context.Context, msg *schema.Message) (*schema.Message, error) {
	if msg == nil {
		return nil, errors.New("LLM返回空消息")
	}
	cleaned := *msg
	cleaned.Content = stripCodeFence(filterContent(msg.Content))
	if cleaned.Content == "" {
		return nil, errors.New("LLM返回空内容")
	}
	return &cleaned, nil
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
