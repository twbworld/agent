package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sashabaranov/go-openai"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/model/config"
)

// Service 定义了与MCP服务交互的接口
type Service interface {
	// Close 关闭所有MCP会话
	Close() error
	// GetAvailableTools 返回所有已连接的MCP服务提供的工具列表
	GetAvailableTools() []mcp.Tool
	// GetAvailableToolsWithClient 返回按客户端名称分组的工具列表
	GetAvailableToolsWithClient() map[string][]mcp.Tool
	// GetToolDescriptions 返回一个从工具全名到其描述的映射
	GetToolDescriptions() map[string]string
	// ExecuteTool 解析并执行来自LLM的工具调用请求
	ExecuteTool(ctx context.Context, clientName string, toolName string, arguments jsontext.Value) (string, error)
	// AddOrUpdateClient 添加或更新一个MCP客户端配置，并执行一次性连接以发现工具
	AddOrUpdateClient(ctx context.Context, name string, cfg config.MCP) error
	// RemoveClient 移除一个MCP客户端
	RemoveClient(name string) error
}

// client 是 Service 接口的实现
type client struct {
	log         *logrus.Logger
	clients     map[string]*mcp.Client
	configs     map[string]config.MCP
	tools       map[string]map[string]mcp.Tool // 按客户端和服务名称存储工具，便于快速查找
	mu          sync.RWMutex
	appVersion  string
	projectName string
}

// transportWithAuth 是一个自定义的 http.RoundTripper，用于在每个请求中添加认证头
type transportWithAuth struct {
	http.RoundTripper
	token string
}

func (t *transportWithAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	// 克隆请求以避免并发问题
	req2 := req.Clone(req.Context())
	req2.Header.Set("Authorization", "Bearer "+t.token)
	return t.RoundTripper.RoundTrip(req2)
}

// toolCallMetricsMiddleware 统一监控并记录 tools/call 的耗时、错误与大小
func (c *client) toolCallMetricsMiddleware(next mcp.MethodHandler) mcp.MethodHandler {
	const slowThreshold = 3 * time.Second
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method != "tools/call" {
			return next(ctx, method, req)
		}

		toolName := "unknown"
		if req != nil {
			if params, ok := req.GetParams().(*mcp.CallToolParams); ok && params != nil {
				toolName = params.Name
			} else if callReq, ok := req.(*mcp.CallToolRequest); ok && callReq.Params != nil {
				toolName = callReq.Params.Name
			}
		}

		start := time.Now()
		res, err := next(ctx, method, req)
		elapsed := time.Since(start)

		if err != nil {
			c.log.WithError(err).Warnf("[MCP指标] 工具 [%s] 传输失败, 耗时: %v", toolName, elapsed)
			return res, err
		}

		var size int
		var isError bool
		if callRes, ok := res.(*mcp.CallToolResult); ok {
			isError = callRes.IsError
			// 优先计算 StructuredContent 字节数，回退计算 TextContent
			if callRes.StructuredContent != nil {
				if b, e := json.Marshal(callRes.StructuredContent); e == nil {
					size = len(b)
				}
			} else {
				for _, content := range callRes.Content {
					if text, ok := content.(*mcp.TextContent); ok {
						size += len(text.Text)
					}
				}
			}
		}

		if isError {
			c.log.Warnf("[MCP指标] 工具 [%s] 响应业务错误, 耗时: %v, 返回大小: %d bytes", toolName, elapsed, size)
		} else if elapsed > slowThreshold {
			c.log.Warnf("[MCP指标] 工具 [%s] 调用耗时过长(慢调用), 耗时: %v, 返回大小: %d bytes", toolName, elapsed, size)
		} else {
			c.log.Debugf("[MCP指标] 工具 [%s] 调用完成, 耗时: %v, 返回大小: %d bytes", toolName, elapsed, size)
		}

		return res, nil
	}
}

// NewClient 创建并初始化一个新的MCP服务客户端
func NewClient(ctx context.Context, log *logrus.Logger, mcpConfigs map[string]config.MCP, appVersion, projectName string) (Service, error) {
	c := &client{
		log:         log,
		clients:     make(map[string]*mcp.Client),
		configs:     make(map[string]config.MCP),
		tools:       make(map[string]map[string]mcp.Tool),
		appVersion:  appVersion,
		projectName: projectName,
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
	c.mu.Lock()
	defer c.mu.Unlock()

	// 1. 初始化客户端并挂载中间件 (Client 侧 tools/call 出站请求必须注册至 SendingMiddleware)
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: c.projectName, Version: c.appVersion}, nil)
	mcpClient.AddSendingMiddleware(c.toolCallMetricsMiddleware)
	mcpClient.AddReceivingMiddleware(c.toolCallMetricsMiddleware)

	c.clients[name] = mcpClient
	c.configs[name] = cfg

	// 2. 为一次性工具发现配置无状态 Streamable HTTP Transport
	httpClient := &http.Client{
		Transport: &transportWithAuth{
			RoundTripper: http.DefaultTransport,
			token:        cfg.Auth,
		},
	}
	transport := &mcp.StreamableClientTransport{
		Endpoint:             cfg.Url,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true, // MCP2.0 2026-07-28规范无状态模式，跳过独立SSE流
		MaxRetries:           -1,   // MCP2.0 2026-07-28规范无状态模式：禁用重试
	}

	// 使用带超时的上下文执行一次性连接
	connCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	session, err := c.clients[name].Connect(connCtx, transport, nil)
	if err != nil {
		delete(c.tools, name) // 确保没有旧的工具信息
		return fmt.Errorf("连接失败: %w", err)
	}
	defer session.Close()

	loadedTools := make(map[string]mcp.Tool)
	for tool, err := range session.Tools(connCtx, nil) {
		if err != nil {
			delete(c.tools, name)
			return fmt.Errorf("获取工具列表出错: %w", err)
		}
		loadedTools[tool.Name] = *tool
	}

	c.tools[name] = loadedTools
	c.log.Infof("成功为MCP服务 '%s' 发现 %d 个工具", name, len(loadedTools))
	return nil
}

func (c *client) RemoveClient(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.clients, name)
	delete(c.configs, name)
	delete(c.tools, name)
	c.log.Infof("已移除MCP客户端: %s", name)
	return nil
}

// removeClientUnderLock 是一个内部函数，在持有锁的情况下移除客户端
func (c *client) removeClientUnderLock(name string) {
	delete(c.clients, name)
	delete(c.configs, name)
	delete(c.tools, name)
}

func (c *client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name := range c.clients {
		c.removeClientUnderLock(name)
	}
	return nil
}

func (c *client) GetAvailableTools() []mcp.Tool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var allTools []mcp.Tool
	for _, clientTools := range c.tools {
		for _, tool := range clientTools {
			allTools = append(allTools, tool)
		}
	}
	return allTools
}

func (c *client) GetAvailableToolsWithClient() map[string][]mcp.Tool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// 返回一个副本以保证并发安全
	toolsCopy := make(map[string][]mcp.Tool, len(c.tools))
	for clientName, tools := range c.tools {
		clientToolsList := make([]mcp.Tool, 0, len(tools))
		for _, tool := range tools {
			clientToolsList = append(clientToolsList, tool)
		}
		toolsCopy[clientName] = clientToolsList
	}
	return toolsCopy
}

func (c *client) GetToolDescriptions() map[string]string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	descriptions := make(map[string]string)
	for clientName, clientTools := range c.tools {
		for toolName, tool := range clientTools {
			fullName := fmt.Sprintf("%s.%s", clientName, toolName)
			descriptions[fullName] = tool.Description
		}
	}
	return descriptions
}

// coerceArguments 尝试根据工具的 schema 转换参数类型。
// 例如，如果 schema 要求一个整数，它会将字符串 "123" 转换为数字 123。
func (c *client) coerceArguments(arguments jsontext.Value, schema *jsonschema.Schema) (jsontext.Value, error) {
	if len(arguments) == 0 || string(arguments) == "null" {
		return arguments, nil
	}

	var argsMap map[string]any
	if err := json.Unmarshal(arguments, &argsMap); err != nil {
		return nil, fmt.Errorf("无法将参数解码为map: %w", err)
	}

	if schema.Properties == nil {
		return arguments, nil // 没有属性可供校验
	}

	for key, value := range argsMap {
		propSchema, ok := schema.Properties[key]
		if !ok {
			continue // 此属性没有对应的 schema
		}

		// go-sdk 中的 jsonschema.Schema 使用单个 `Type` 字段
		expectedType := propSchema.Type
		if expectedType == "" {
			continue
		}

		// 只处理从 string 到其他基本类型的转换，这是 LLM 最常见的错误
		if valStr, ok := value.(string); ok {
			switch expectedType {
			case "integer":
				if intVal, err := strconv.ParseInt(valStr, 10, 64); err == nil {
					argsMap[key] = intVal
				}
			case "number":
				if floatVal, err := strconv.ParseFloat(valStr, 64); err == nil {
					argsMap[key] = floatVal
				}
			case "boolean":
				if boolVal, err := strconv.ParseBool(valStr); err == nil {
					argsMap[key] = boolVal
				}
			}
		}
	}

	coercedJSON, err := json.Marshal(argsMap)
	if err != nil {
		return nil, fmt.Errorf("无法将修正后的参数重新编码为JSON: %w", err)
	}

	return coercedJSON, nil
}

func (c *client) ExecuteTool(ctx context.Context, clientName string, toolName string, arguments jsontext.Value) (string, error) {
	c.mu.RLock()
	cfg, cfgOk := c.configs[clientName]
	mcpClient, clientOk := c.clients[clientName]
	clientTools, toolsOk := c.tools[clientName]
	var tool mcp.Tool
	var toolOk bool
	if toolsOk {
		tool, toolOk = clientTools[toolName]
	}
	c.mu.RUnlock()

	if !cfgOk {
		return "", fmt.Errorf("未找到名为 '%s' 的MCP客户端配置", clientName)
	}
	if !clientOk {
		return "", fmt.Errorf("未找到名为 '%s' 的MCP逻辑客户端", clientName)
	}

	// 对LLM生成的参数进行类型矫正
	finalArguments := arguments
	if toolOk && tool.InputSchema != nil {
		schemaBytes, err := json.Marshal(tool.InputSchema)
		if err != nil {
			c.log.Warnf("无法序列化工具 '%s' 的InputSchema: %v。将尝试使用原始参数。", toolName, err)
		} else {
			var inputSchema jsonschema.Schema
			if err := json.Unmarshal(schemaBytes, &inputSchema); err != nil {
				c.log.Warnf("无法反序列化工具 '%s' 的InputSchema为jsonschema.Schema: %v。将尝试使用原始参数。", toolName, err)
			} else {
				correctedArgs, err := c.coerceArguments(arguments, &inputSchema)
				if err != nil {
					c.log.Warnf("MCP工具 '%s' 的参数类型转换失败: %v。将尝试使用原始参数。", toolName, err)
				} else {
					finalArguments = correctedArgs
				}
			}
		}
	}

	// 为本次调用配置无状态 Streamable HTTP Transport
	httpClient := &http.Client{
		Transport: &transportWithAuth{
			RoundTripper: http.DefaultTransport,
			token:        cfg.Auth,
		},
	}
	transport := &mcp.StreamableClientTransport{
		Endpoint:             cfg.Url,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true, // MCP2.0 2026-07-28规范无状态模式，跳过独立SSE流
		MaxRetries:           -1,   // MCP2.0 2026-07-28规范无状态模式：禁用重试
	}

	// 按需执行 连接-调用-关闭
	session, err := mcpClient.Connect(ctx, transport, nil)
	if err != nil {
		return "", fmt.Errorf("[连接工具错误]%w", err)
	}
	defer session.Close()

	params := mcp.CallToolParams{
		Name:      toolName,
		Arguments: finalArguments,
	}

	res, err := session.CallTool(ctx, &params)
	if err != nil {
		return "", fmt.Errorf("[调用工具错误]%w", err)
	}

	if res.IsError {
		// 优先提取面向Assistant(AI)的错误信息，避免拼接冗长的用户提示语
		var assistantErr, userErr, defaultErr strings.Builder
		for _, content := range res.Content {
			if textContent, ok := content.(*mcp.TextContent); ok {
				isAssistant := false
				isUser := false
				// 解析受众(Audience)标签
				if textContent.Annotations != nil {
					for _, role := range textContent.Annotations.Audience {
						switch role {
						case openai.ChatMessageRoleAssistant:
							isAssistant = true
						case openai.ChatMessageRoleUser:
							isUser = true
						}
					}
				}
				if isAssistant {
					assistantErr.WriteString(textContent.Text)
				} else if isUser {
					userErr.WriteString(textContent.Text)
				} else {
					defaultErr.WriteString(textContent.Text)
				}
			}
		}

		// 按优先级返回: Assistant > User > Default
		// Assistant信息通常包含具体的技术错误细节，最适合LLM进行自我修正或判断
		if assistantErr.Len() > 0 {
			return "", fmt.Errorf("[工具响应错误] %s", assistantErr.String())
		}
		if userErr.Len() > 0 {
			return "", fmt.Errorf("[工具响应错误] %s", userErr.String())
		}
		if defaultErr.Len() > 0 {
			return "", fmt.Errorf("[工具响应错误] %s", defaultErr.String())
		}

		return "", fmt.Errorf("[工具响应错误] 未知错误")
	}

	// MCP2.0 2026-07-28规范: 优先读取 StructuredContent，兼容服务端 outputSchema
	if res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			return string(b), nil
		}
	}

	// 回退至 TextContent
	var resultBuilder strings.Builder
	for _, content := range res.Content {
		if textContent, ok := content.(*mcp.TextContent); ok {
			resultBuilder.WriteString(textContent.Text)
		}
	}
	return resultBuilder.String(), nil
}
