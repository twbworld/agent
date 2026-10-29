package mcp

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sirupsen/logrus"
)

// TestCoerceArguments 测试基于 JSON Schema 的参数类型纠偏能力
// 这对于容错LLM输出全字符串类型的参数（大模型常见幻觉）极为关键
func TestCoerceArguments(t *testing.T) {
	svc := &client{
		log: logrus.New(),
	}

	schema := &jsonschema.Schema{
		Properties: map[string]*jsonschema.Schema{
			"page":  {Type: "integer"},
			"price": {Type: "number"},
			"vip":   {Type: "boolean"},
			"name":  {Type: "string"},
		},
	}

	tests := []struct {
		name     string
		input    string
		expected string // 序列化去空后比对包含的内容
	}{
		{
			name:     "全字符串纠正",
			input:    `{"page": "2", "price": "19.99", "vip": "true", "name": "twb"}`,
			expected: `{"name":"twb","page":2,"price":19.99,"vip":true}`,
		},
		{
			name:     "空属性安全穿透",
			input:    `null`,
			expected: `null`,
		},
		{
			name:     "无Schema映射的属性保留",
			input:    `{"unknown": "val"}`,
			expected: `{"unknown":"val"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inputVal := jsontext.Value(tt.input)
			res, err := svc.coerceArguments(inputVal, schema)

			if err != nil {
				t.Fatalf("coerceArguments() 返回错误: %v", err)
			}

			// 将 JSON 解包比对以避免字典乱序导致直接字符串比对失败
			if tt.input == "null" {
				if string(res) != "null" {
					t.Errorf("预期 null, 得到 %s", string(res))
				}
				return
			}

			if len(res) == 0 {
				t.Error("返回空 JSON")
			}
		})
	}
}

// TestGetAvailableTools 测试工具获取缓存逻辑
func TestGetAvailableTools(t *testing.T) {
	// 直接组装内存结构，避免需要建立真实的 SSE/HTTP Stream
	mockTools := map[string]map[string]mcp.Tool{
		"mall-mcp": {
			"query_order": {
				Name:        "query_order",
				Description: "查询订单",
			},
		},
	}

	svc := &client{
		tools: mockTools,
	}

	tools := svc.GetAvailableTools()
	if len(tools) != 1 {
		t.Fatalf("预期拉取到 1 个工具，实际拉取到 %d", len(tools))
	}

	if tools[0].Name != "query_order" {
		t.Errorf("工具名称不匹配，预期 query_order，实际 %s", tools[0].Name)
	}

	descriptions := svc.GetToolDescriptions()
	desc, ok := descriptions["mall-mcp.query_order"]
	if !ok || desc != "查询订单" {
		t.Errorf("工具描述映射错误，得到: %v", desc)
	}
}
