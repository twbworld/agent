package mcp

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino-ext/components/tool/mcp/officialmcp"
	"github.com/cloudwego/eino-ext/components/tool/mcp/officialmcp/session"
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/sashabaranov/go-openai"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/model/config"
)

// Service 定义了与 MCP 服务交互及生命周期管理的接口
type Service interface {
	// Close 关闭所有 MCP 会话并释放资源
	Close() error
	// GetTools 返回所有已连接 MCP 服务提供的 Eino 标准工具列表（确定性排序）
	GetTools(ctx context.Context) ([]tool.BaseTool, error)
	// GetToolDescriptions 返回从工具全名到其描述的映射
	GetToolDescriptions() map[string]string
	// ExecuteTool 直接执行指定客户端的工具（供 Dashboard 等后端调用）
	ExecuteTool(ctx context.Context, clientName, toolName string, arguments jsontext.Value) (string, error)
	// AddOrUpdateClient 添加或更新 MCP 客户端会话并刷新其工具集
	AddOrUpdateClient(ctx context.Context, name string, cfg config.MCP) error
	// RemoveClient 移除并关闭指定 MCP 客户端
	RemoveClient(name string) error
}

type clientEntry struct {
	config  config.MCP
	session interface{ Close() error }
	tools   []*mcpToolAdapter
	byName  map[string]*mcpToolAdapter
}

type client struct {
	log     *logrus.Logger
	entries map[string]*clientEntry
	mu      sync.RWMutex
	baseCtx context.Context
	cancel  context.CancelFunc
}

// NewClient 创建并初始化一个新的 MCP 服务客户端
func NewClient(ctx context.Context, log *logrus.Logger, mcpConfigs map[string]config.MCP, _, _ string) (Service, error) {
	baseCtx, cancel := context.WithCancel(context.Background())
	c := &client{
		log:     log,
		entries: make(map[string]*clientEntry, len(mcpConfigs)),
		baseCtx: baseCtx,
		cancel:  cancel,
	}

	if len(mcpConfigs) == 0 {
		return c, nil
	}

	successCount := 0
	for name, cfg := range mcpConfigs {
		if err := c.AddOrUpdateClient(ctx, name, cfg); err != nil {
			log.Warnf("初始化MCP客户端 '%s' 失败: %v", name, err)
		} else {
			successCount++
		}
	}
	if successCount == 0 {
		log.Warn("所有MCP客户端初次连接均失败")
	}

	return c, nil
}

func (c *client) AddOrUpdateClient(ctx context.Context, name string, cfg config.MCP) error {
	var headers map[string]string
	if cfg.Auth != "" {
		headers = map[string]string{"Authorization": "Bearer " + cfg.Auth}
	}

	// 网络连接与工具发现放在锁外执行，避免阻塞并发的工具调用
	sess, err := session.Connect(c.baseCtx, session.ServerConfig{
		Name: name,
		Transport: session.TransportConfig{
			Type:       session.TransportStreamableHTTP,
			URL:        cfg.Url,
			Headers:    headers,
			HTTPClient: &http.Client{Timeout: 60 * time.Second},
		},
	})
	if err != nil {
		c.dropEntry(name)
		return fmt.Errorf("连接失败: %w", err)
	}

	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	rawTools, err := officialmcp.GetTools(listCtx, &officialmcp.Config{
		Cli:           sess,
		ServerName:    name,
		ListToolsMode: officialmcp.ListToolsAllPages,
	})
	if err != nil {
		_ = sess.Close()
		c.dropEntry(name)
		return fmt.Errorf("获取工具列表出错: %w", err)
	}

	adapters := make([]*mcpToolAdapter, 0, len(rawTools))
	byName := make(map[string]*mcpToolAdapter, len(rawTools))
	for _, bt := range rawTools {
		invokable, ok := bt.(tool.InvokableTool)
		if !ok {
			continue
		}
		info, infoErr := bt.Info(listCtx)
		if infoErr != nil || info == nil {
			_ = sess.Close()
			c.dropEntry(name)
			return fmt.Errorf("读取工具元数据失败: %w", infoErr)
		}

		var jsSchema *jsonschema.Schema
		if info.ParamsOneOf != nil {
			if js, jsErr := info.ParamsOneOf.ToJSONSchema(); jsErr == nil {
				jsSchema = js
			}
		}

		adapter := &mcpToolAdapter{
			clientName:  name,
			tool:        invokable,
			info:        info,
			inputSchema: jsSchema,
			log:         c.log,
		}
		adapters = append(adapters, adapter)
		byName[info.Name] = adapter
	}

	// 按工具名确定性排序，保证上游组装顺序稳定以命中 KV Cache
	slices.SortFunc(adapters, func(a, b *mcpToolAdapter) int {
		return cmp.Compare(a.info.Name, b.info.Name)
	})

	c.mu.Lock()
	oldEntry := c.entries[name]
	c.entries[name] = &clientEntry{
		config:  cfg,
		session: sess,
		tools:   adapters,
		byName:  byName,
	}
	c.mu.Unlock()

	if oldEntry != nil && oldEntry.session != nil {
		_ = oldEntry.session.Close()
	}

	c.log.Infof("成功为MCP服务 '%s' 发现 %d 个工具", name, len(adapters))
	return nil
}

func (c *client) dropEntry(name string) {
	c.mu.Lock()
	oldEntry, ok := c.entries[name]
	if ok {
		delete(c.entries, name)
	}
	c.mu.Unlock()

	if ok && oldEntry.session != nil {
		_ = oldEntry.session.Close()
	}
}

func (c *client) RemoveClient(name string) error {
	c.dropEntry(name)
	c.log.Infof("已移除MCP客户端: %s", name)
	return nil
}

func (c *client) Close() error {
	c.cancel()

	c.mu.Lock()
	entries := make([]*clientEntry, 0, len(c.entries))
	for name, entry := range c.entries {
		entries = append(entries, entry)
		delete(c.entries, name)
	}
	c.mu.Unlock()

	var errs []error
	for _, entry := range entries {
		if entry.session != nil {
			if err := entry.session.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (c *client) GetTools(_ context.Context) ([]tool.BaseTool, error) {
	c.mu.RLock()
	clientNames := make([]string, 0, len(c.entries))
	snapshot := make(map[string][]*mcpToolAdapter, len(c.entries))
	total := 0
	for name, entry := range c.entries {
		clientNames = append(clientNames, name)
		snapshot[name] = entry.tools
		total += len(entry.tools)
	}
	c.mu.RUnlock()

	slices.Sort(clientNames)

	tools := make([]tool.BaseTool, 0, total)
	seen := make(map[string]struct{}, total)

	for _, clientName := range clientNames {
		for _, adapter := range snapshot[clientName] {
			safeName := adapter.info.Name
			if _, exists := seen[safeName]; exists {
				safeName = fmt.Sprintf("%s_%s", strings.ReplaceAll(clientName, "-", "_"), adapter.info.Name)
			}
			seen[safeName] = struct{}{}

			if safeName == adapter.info.Name {
				tools = append(tools, adapter)
				continue
			}

			// 仅在跨客户端同名冲突时克隆 ToolInfo 覆写名称，避免并发修改共享元数据
			infoCopy := *adapter.info
			infoCopy.Name = safeName
			tools = append(tools, &mcpToolAdapter{
				clientName:  adapter.clientName,
				tool:        adapter.tool,
				info:        &infoCopy,
				inputSchema: adapter.inputSchema,
				log:         adapter.log,
			})
		}
	}
	return tools, nil
}

func (c *client) GetToolDescriptions() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	descriptions := make(map[string]string)
	for clientName, entry := range c.entries {
		for toolName, adapter := range entry.byName {
			descriptions[fmt.Sprintf("%s.%s", clientName, toolName)] = adapter.info.Desc
		}
	}
	return descriptions
}

// 为 Dashboard 等直接调用注入 Tool RunInfo，走统一 Eino 切面
func (c *client) ExecuteTool(ctx context.Context, clientName, toolName string, arguments jsontext.Value) (string, error) {
	c.mu.RLock()
	entry, ok := c.entries[clientName]
	var adapter *mcpToolAdapter
	var toolOk bool
	if ok {
		adapter, toolOk = entry.byName[toolName]
	}
	c.mu.RUnlock()

	if !ok {
		return "", fmt.Errorf("未找到名为 '%s' 的MCP客户端配置", clientName)
	}
	if !toolOk {
		return "", fmt.Errorf("未找到MCP工具 '%s.%s'", clientName, toolName)
	}

	cbCtx := callbacks.ReuseHandlers(ctx, &callbacks.RunInfo{
		Name:      adapter.info.Name,
		Type:      adapter.GetType(),
		Component: components.ComponentOfTool,
	})
	return adapter.InvokableRun(cbCtx, string(arguments))
}

func (a *mcpToolAdapter) GetType() string {
	return cmp.Or(a.clientName, "MCP")
}

// IsCallbacksEnabled 声明由适配器接管回调，避免 ToolsNode 重复触发并同时覆盖 ExecuteTool 场景
func (a *mcpToolAdapter) IsCallbacksEnabled() bool {
	return true
}

// mcpToolAdapter 将 officialmcp 工具适配为统一规范的 Eino InvokableTool
type mcpToolAdapter struct {
	clientName  string
	tool        tool.InvokableTool
	info        *schema.ToolInfo
	inputSchema *jsonschema.Schema
	log         *logrus.Logger
}

func (a *mcpToolAdapter) Info(_ context.Context) (*schema.ToolInfo, error) {
	return a.info, nil
}

func (a *mcpToolAdapter) InvokableRun(ctx context.Context, argumentsInJSON string, opts ...tool.Option) (string, error) {
	args := cmp.Or(strings.TrimSpace(argumentsInJSON), "{}")
	if coerced, err := coerceArguments(args, a.inputSchema); err != nil {
		a.log.Warnf("MCP工具 '%s' 的参数类型转换失败: %v。将尝试使用原始参数。", a.info.Name, err)
	} else {
		args = coerced
	}

	manualCB := !components.IsCallbacksEnabled(a.tool)
	cbCtx := callbacks.EnsureRunInfo(ctx, a.GetType(), components.ComponentOfTool)
	if manualCB {
		cbCtx = callbacks.OnStart(cbCtx, &tool.CallbackInput{ArgumentsInJSON: args})
	}

	raw, err := a.tool.InvokableRun(cbCtx, args, opts...)
	if err != nil {
		wrappedErr := fmt.Errorf("[调用工具错误]%w", err)
		if manualCB {
			callbacks.OnError(cbCtx, wrappedErr)
		}
		return "", wrappedErr
	}

	result, err := unwrapCallToolResult(raw)
	if err != nil {
		if manualCB {
			callbacks.OnError(cbCtx, err)
		}
		return "", err
	}

	if manualCB {
		callbacks.OnEnd(cbCtx, &tool.CallbackOutput{Response: result})
	}
	return result, nil
}

// coerceArguments 依据 ToolInfo JSON Schema 将 LLM 误传的字符串数值/布尔转为目标基本类型
func coerceArguments(arguments string, jsSchema *jsonschema.Schema) (string, error) {
	if arguments == "" || arguments == "null" || jsSchema == nil || jsSchema.Properties == nil {
		return arguments, nil
	}

	var argsMap map[string]any
	if err := json.Unmarshal([]byte(arguments), &argsMap); err != nil {
		return "", fmt.Errorf("无法将参数解码为map: %w", err)
	}
	if len(argsMap) == 0 {
		return arguments, nil
	}

	changed := false
	for key, value := range argsMap {
		propSchema, ok := jsSchema.Properties.Get(key)
		if !ok || propSchema == nil || propSchema.Type == "" {
			continue
		}
		valStr, ok := value.(string)
		if !ok {
			continue
		}
		switch propSchema.Type {
		case "integer":
			if intVal, err := strconv.ParseInt(valStr, 10, 64); err == nil {
				argsMap[key] = intVal
				changed = true
			}
		case "number":
			if floatVal, err := strconv.ParseFloat(valStr, 64); err == nil {
				argsMap[key] = floatVal
				changed = true
			}
		case "boolean":
			if boolVal, err := strconv.ParseBool(valStr); err == nil {
				argsMap[key] = boolVal
				changed = true
			}
		}
	}

	if !changed {
		return arguments, nil
	}
	coercedJSON, err := json.Marshal(argsMap)
	if err != nil {
		return "", fmt.Errorf("无法将修正后的参数重新编码为JSON: %w", err)
	}
	return string(coercedJSON), nil
}

type mcpCallToolResult struct {
	IsError           bool           `json:"isError"`
	StructuredContent jsontext.Value `json:"structuredContent"`
	Content           []struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Annotations *struct {
			Audience []string `json:"audience"`
		} `json:"annotations"`
	} `json:"content"`
}

// unwrapCallToolResult 解包 officialmcp 序列化的 CallToolResult，提取结构化/文本结果并按受众优先级提取错误
func unwrapCallToolResult(raw string) (string, error) {
	var res mcpCallToolResult
	if json.Unmarshal([]byte(raw), &res) != nil {
		return raw, nil
	}

	hasStructured := len(res.StructuredContent) > 0 && string(res.StructuredContent) != "null"
	if !res.IsError && res.Content == nil && !hasStructured {
		return raw, nil
	}

	if res.IsError {
		var assistantErr, userErr, defaultErr strings.Builder
		for _, item := range res.Content {
			if item.Type != "" && item.Type != "text" {
				continue
			}
			var isAssistant, isUser bool
			if item.Annotations != nil {
				for _, role := range item.Annotations.Audience {
					switch role {
					case openai.ChatMessageRoleAssistant:
						isAssistant = true
					case openai.ChatMessageRoleUser:
						isUser = true
					}
				}
			}
			switch {
			case isAssistant:
				assistantErr.WriteString(item.Text)
			case isUser:
				userErr.WriteString(item.Text)
			default:
				defaultErr.WriteString(item.Text)
			}
		}

		// 按优先级返回: Assistant > User > Default
		errMsg := cmp.Or(assistantErr.String(), userErr.String(), defaultErr.String(), "未知错误")
		return "", fmt.Errorf("[工具响应错误] %s", errMsg)
	}

	if hasStructured {
		return string(res.StructuredContent), nil
	}

	var sb strings.Builder
	for _, item := range res.Content {
		if item.Type == "" || item.Type == "text" {
			sb.WriteString(item.Text)
		}
	}
	return sb.String(), nil
}
