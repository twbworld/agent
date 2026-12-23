package user

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/filesystem"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/sirupsen/logrus"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/config"
	"github.com/twbworld/agent/model/enum"
)

// --- llm_test 专用 Mock 与辅助工具 ---

type llmMockChatModel struct {
	generateFn func(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error)
	tools      []*schema.ToolInfo
}

func (m *llmMockChatModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	if m.generateFn != nil {
		return m.generateFn(ctx, input, opts...)
	}
	return schema.AssistantMessage("ok", nil), nil
}

func (m *llmMockChatModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("not implemented in unit test")
}

func (m *llmMockChatModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	// 返回新实例保持并发不可变契约，符合 Eino ToolCallingChatModel 规范
	return &llmMockChatModel{
		generateFn: m.generateFn,
		tools:      tools,
	}, nil
}

type llmMockService struct {
	chatModelFn func(role enum.LLMRole) (model.ToolCallingChatModel, error)
	failoverFn  func(role enum.LLMRole) []model.ToolCallingChatModel
}

func (m *llmMockService) ChatModel(role enum.LLMRole) (model.ToolCallingChatModel, error) {
	if m.chatModelFn != nil {
		return m.chatModelFn(role)
	}
	return nil, errors.New("missing model")
}

func (m *llmMockService) FailoverModels(role enum.LLMRole) []model.ToolCallingChatModel {
	if m.failoverFn != nil {
		return m.failoverFn(role)
	}
	return nil
}

type llmMockPromptManager struct {
	formatTriageFn func(ctx context.Context, in llm.TriagePromptInput) ([]*schema.Message, error)
	formatAgentFn  func(ctx context.Context, in llm.AgentPromptInput) ([]*schema.Message, error)
}

func (m *llmMockPromptManager) FormatQuestion(context.Context, string, string) ([]*schema.Message, error) {
	return nil, nil
}

func (m *llmMockPromptManager) FormatTriage(ctx context.Context, in llm.TriagePromptInput) ([]*schema.Message, error) {
	if m.formatTriageFn != nil {
		return m.formatTriageFn(ctx, in)
	}
	return []*schema.Message{schema.UserMessage(in.Content)}, nil
}

func (m *llmMockPromptManager) FormatAgent(ctx context.Context, in llm.AgentPromptInput) ([]*schema.Message, error) {
	if m.formatAgentFn != nil {
		return m.formatAgentFn(ctx, in)
	}
	msgs := make([]*schema.Message, 0, len(in.History)+1)
	msgs = append(msgs, in.History...)
	msgs = append(msgs, schema.UserMessage(in.Content))
	return msgs, nil
}

type llmMockToolManager struct {
	buildToolsFn func(ctx context.Context) ([]tool.BaseTool, error)
	readFileTool tool.BaseTool
}

func (m *llmMockToolManager) BuildAgentTools(ctx context.Context) ([]tool.BaseTool, error) {
	if m.buildToolsFn != nil {
		return m.buildToolsFn(ctx)
	}
	return nil, nil
}

func (m *llmMockToolManager) BuildToolsNodeConfig(_ context.Context, tools []tool.BaseTool) compose.ToolsNodeConfig {
	return compose.ToolsNodeConfig{Tools: tools}
}

func (m *llmMockToolManager) BuildSecurityMiddleware(context.Context, []tool.BaseTool, common.Sender) adk.ChatModelAgentMiddleware {
	// 返回非 nil 空中间件，避免 ADK 遍历 Handlers 时触发空指针异常
	return &adk.BaseChatModelAgentMiddleware{}
}

func (m *llmMockToolManager) NewReadFileTool(backend filesystem.Backend, maxRunes int) tool.BaseTool {
	if m.readFileTool != nil {
		return m.readFileTool
	}
	return NewToolManager(ToolManagerConfig{}).NewReadFileTool(backend, maxRunes)
}

func setupLLMTestEnv(t *testing.T, cfg *config.Config, svc llm.Service) {
	t.Helper()
	oldCfg := global.Config()
	oldLLM := global.LLMService
	oldLog := global.Log
	oldTz := global.Tz

	l := logrus.New()
	l.SetOutput(io.Discard)

	global.InitConfig(cfg)
	global.LLMService = svc
	global.Log = l
	global.Tz = time.UTC

	t.Cleanup(func() {
		global.InitConfig(oldCfg)
		global.LLMService = oldLLM
		global.Log = oldLog
		global.Tz = oldTz
	})
}

func newDefaultLLMTestConfig() *config.Config {
	return &config.Config{
		Ai: config.Ai{
			MaxReActRounds:               new(uint(5)),
			SummarizationEnabled:         new(false),
			ReductionMaxToolResultLength: new(0),
			ReductionClearTokens:         new(0),
		},
	}
}

// --- Triage 测试 ---

func TestLLMService_Triage_Guards(t *testing.T) {
	t.Run("全局LLMService未初始化返回错误", func(t *testing.T) {
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), nil)
		svc := NewLLMService(nil, &llmMockPromptManager{}, &llmMockToolManager{})

		_, err := svc.Triage(context.Background(), "hello", nil, nil, common.Sender{})
		if err == nil {
			t.Fatal("expected error when global.LLMService is nil")
		}
	})

	t.Run("PromptManager未初始化返回错误", func(t *testing.T) {
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), &llmMockService{})
		svc := NewLLMService(nil, nil, &llmMockToolManager{})

		_, err := svc.Triage(context.Background(), "hello", nil, nil, common.Sender{})
		if err == nil {
			t.Fatal("expected error when prompts is nil")
		}
	})

	t.Run("FormatTriage失败透传错误", func(t *testing.T) {
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), &llmMockService{})
		svc := NewLLMService(nil, &llmMockPromptManager{
			formatTriageFn: func(context.Context, llm.TriagePromptInput) ([]*schema.Message, error) {
				return nil, errors.New("template error")
			},
		}, &llmMockToolManager{})

		_, err := svc.Triage(context.Background(), "hello", nil, nil, common.Sender{})
		if err == nil || !strings.Contains(err.Error(), "格式化分诊台提示词失败") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("上下文取消时原样返回context.Canceled", func(t *testing.T) {
		mockSvc := &llmMockService{
			chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
				return &llmMockChatModel{
					generateFn: func(ctx context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
						return nil, context.Canceled
					},
				}, nil
			},
		}
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), mockSvc)
		svc := NewLLMService(nil, &llmMockPromptManager{}, &llmMockToolManager{})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := svc.Triage(ctx, "hello", nil, nil, common.Sender{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestLLMService_Triage_StructuredOutputRetryAndFailover(t *testing.T) {
	t.Run("带think标签和markdown代码块输出可正常解析", func(t *testing.T) {
		var gotInput llm.TriagePromptInput
		mockSvc := &llmMockService{
			chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
				return &llmMockChatModel{
					generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
						return schema.AssistantMessage("<think>思考中</think>\n```json\n{\"intent\":\"业务咨询\",\"emotion\":\"平稳中性\",\"urgency\":\"正常\",\"matched_question_index\":1}\n```", nil), nil
					},
				}, nil
			},
		}
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), mockSvc)
		svc := NewLLMService(nil, &llmMockPromptManager{
			formatTriageFn: func(_ context.Context, in llm.TriagePromptInput) ([]*schema.Message, error) {
				gotInput = in
				return []*schema.Message{schema.UserMessage(in.Content)}, nil
			},
		}, &llmMockToolManager{})

		res, err := svc.Triage(context.Background(), "什么时候发货", []*schema.Message{schema.UserMessage("hi")}, []string{"发货时间"}, common.Sender{ID: 7})
		if err != nil {
			t.Fatalf("Triage failed: %v", err)
		}
		if res.Intent != string(enum.TriageIntentBusiness) || res.MatchedQuestionIndex != 1 {
			t.Fatalf("unexpected triage result: %+v", res)
		}
		if gotInput.Content != "什么时候发货" || len(gotInput.RetrievedQuestions) != 1 || gotInput.Sender.ID != 7 {
			t.Fatalf("unexpected prompt input: %+v", gotInput)
		}
	})

	t.Run("缺失必填字段触发后置校验并重试成功", func(t *testing.T) {
		var attempts atomic.Int32
		mockSvc := &llmMockService{
			chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
				return &llmMockChatModel{
					generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
						if attempts.Add(1) == 1 {
							// 缺少 emotion / urgency，应被 WithPostProcess 拦截触发重试
							return schema.AssistantMessage(`{"intent":"业务咨询"}`, nil), nil
						}
						return schema.AssistantMessage(`{"intent":"业务咨询","emotion":"积极满意","urgency":"正常","matched_question_index":0}`, nil), nil
					},
				}, nil
			},
		}
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), mockSvc)
		svc := NewLLMService(nil, &llmMockPromptManager{}, &llmMockToolManager{})

		res, err := svc.Triage(context.Background(), "谢谢", nil, nil, common.Sender{})
		if err != nil {
			t.Fatalf("expected retry to succeed, got %v", err)
		}
		if attempts.Load() != 2 || res.Emotion != string(enum.TriageEmotionPositive) {
			t.Fatalf("expected 2 attempts and positive emotion, got attempts=%d res=%+v", attempts.Load(), res)
		}
	})

	t.Run("主模型连续失败自动切换Failover模型", func(t *testing.T) {
		var primaryCalls, backupCalls atomic.Int32
		mockSvc := &llmMockService{
			chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
				return &llmMockChatModel{
					generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
						primaryCalls.Add(1)
						return nil, errors.New("primary unavailable")
					},
				}, nil
			},
			failoverFn: func(enum.LLMRole) []model.ToolCallingChatModel {
				return []model.ToolCallingChatModel{
					&llmMockChatModel{
						generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
							backupCalls.Add(1)
							return schema.AssistantMessage(`{"intent":"转人工","emotion":"平稳中性","urgency":"正常","matched_question_index":0}`, nil), nil
						},
					},
				}
			},
		}
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), mockSvc)
		svc := NewLLMService(nil, &llmMockPromptManager{}, &llmMockToolManager{})

		res, err := svc.Triage(context.Background(), "转人工", nil, nil, common.Sender{})
		if err != nil {
			t.Fatalf("expected failover to succeed, got %v", err)
		}
		if primaryCalls.Load() != 2 || backupCalls.Load() != 1 {
			t.Fatalf("unexpected calls: primary=%d backup=%d", primaryCalls.Load(), backupCalls.Load())
		}
		if res.Intent != string(enum.TriageIntentRequestHuman) {
			t.Fatalf("unexpected triage intent: %s", res.Intent)
		}
	})
}

func TestBuildTriageSchema(t *testing.T) {
	s := buildTriageSchema(2)
	if s == nil || s.Properties == nil {
		t.Fatal("expected non-nil triage schema")
	}

	idxProp, ok := s.Properties.Get("matched_question_index")
	if !ok || len(idxProp.Enum) != 3 {
		t.Fatalf("expected matched_question_index enum len 3 ([0,1,2]), got ok=%v enum=%v", ok, idxProp)
	}
	for i := range 3 {
		if idxProp.Enum[i] != i {
			t.Fatalf("expected enum[%d]=%d, got %v", i, i, idxProp.Enum[i])
		}
	}

	for _, field := range []string{"intent", "emotion", "urgency"} {
		prop, exists := s.Properties.Get(field)
		if !exists || len(prop.Enum) == 0 {
			t.Fatalf("expected enum values for field %s", field)
		}
	}
}

// --- RunReActLoop 测试 ---

func TestLLMService_RunReActLoop_Guards(t *testing.T) {
	setupLLMTestEnv(t, newDefaultLLMTestConfig(), &llmMockService{
		chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
			return &llmMockChatModel{}, nil
		},
	})

	t.Run("参数和依赖空指针防护", func(t *testing.T) {
		svcNoPrompt := NewLLMService(nil, nil, &llmMockToolManager{})
		if _, _, err := svcNoPrompt.RunReActLoop(context.Background(), &common.ChatRequest{}, nil, nil, common.Sender{}); err == nil {
			t.Fatal("expected error when prompts is nil")
		}

		svcNoTools := NewLLMService(nil, &llmMockPromptManager{}, nil)
		if _, _, err := svcNoTools.RunReActLoop(context.Background(), &common.ChatRequest{}, nil, nil, common.Sender{}); err == nil {
			t.Fatal("expected error when tools is nil")
		}

		svc := NewLLMService(nil, &llmMockPromptManager{}, &llmMockToolManager{})
		if _, _, err := svc.RunReActLoop(context.Background(), nil, nil, nil, common.Sender{}); err == nil {
			t.Fatal("expected error when req is nil")
		}
	})

	t.Run("工具装配失败返回错误", func(t *testing.T) {
		svc := NewLLMService(nil, &llmMockPromptManager{}, &llmMockToolManager{
			buildToolsFn: func(context.Context) ([]tool.BaseTool, error) {
				return nil, errors.New("mcp error")
			},
		})
		_, _, err := svc.RunReActLoop(context.Background(), &common.ChatRequest{Content: "hi"}, nil, nil, common.Sender{})
		if err == nil || !strings.Contains(err.Error(), "装配工具列表失败") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestLLMService_RunReActLoop_DirectReplyAndToolCalling(t *testing.T) {
	t.Run("单轮直接回复不重复残留intermediates且正确转换RefDocs", func(t *testing.T) {
		var gotPromptIn llm.AgentPromptInput
		mockSvc := &llmMockService{
			chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
				return &llmMockChatModel{
					generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
						return schema.AssistantMessage("商品现货充足，欢迎下单。", nil), nil
					},
				}, nil
			},
		}
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), mockSvc)

		svc := NewLLMService(nil, &llmMockPromptManager{
			formatAgentFn: func(_ context.Context, in llm.AgentPromptInput) ([]*schema.Message, error) {
				gotPromptIn = in
				return []*schema.Message{schema.UserMessage(in.Content)}, nil
			},
		}, &llmMockToolManager{})

		resp, intermediates, err := svc.RunReActLoop(
			context.Background(),
			&common.ChatRequest{Content: "有货吗"},
			[]dao.SearchResult{{Question: "库存", Answer: "现货"}},
			[]*schema.Message{schema.UserMessage("上一句")},
			common.Sender{ID: 12},
		)
		if err != nil {
			t.Fatalf("RunReActLoop failed: %v", err)
		}
		if resp.TransferToHuman || resp.Reply != "商品现货充足，欢迎下单。" {
			t.Fatalf("unexpected resp: %+v", resp)
		}
		if len(intermediates) != 0 {
			t.Fatalf("expected final assistant message stripped from intermediates, got %d", len(intermediates))
		}
		if len(gotPromptIn.ReferenceDocs) != 1 || gotPromptIn.ReferenceDocs[0].Answer != "现货" || gotPromptIn.Location != time.UTC {
			t.Fatalf("unexpected FormatAgent input: %+v", gotPromptIn)
		}
	})

	t.Run("多轮工具调用透传ConversationID并完整保留中间轨迹", func(t *testing.T) {
		type queryInput struct {
			OrderID string `json:"order_id"`
		}
		var gotConvID uint
		var gotHasConvID bool

		queryTool, err := utils.InferTool("query_order", "查询订单", func(ctx context.Context, in queryInput) (string, error) {
			gotConvID, gotHasConvID = getConversationID(ctx)
			return "订单" + in.OrderID + "已发货", nil
		})
		if err != nil {
			t.Fatalf("create query tool failed: %v", err)
		}

		var step atomic.Int32
		mockSvc := &llmMockService{
			chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
				return &llmMockChatModel{
					generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
						if step.Add(1) == 1 {
							return &schema.Message{
								Role: schema.Assistant,
								ToolCalls: []schema.ToolCall{
									{
										ID:       "call_order_1",
										Function: schema.FunctionCall{Name: "query_order", Arguments: `{"order_id":"ORD99"}`},
									},
								},
							}, nil
						}
						return schema.AssistantMessage("您的订单 ORD99 已经发货啦。", nil), nil
					},
				}, nil
			},
		}
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), mockSvc)

		tm := &llmMockToolManager{
			buildToolsFn: func(context.Context) ([]tool.BaseTool, error) {
				return []tool.BaseTool{queryTool}, nil
			},
		}
		svc := NewLLMService(nil, &llmMockPromptManager{}, tm)

		resp, intermediates, err := svc.RunReActLoop(
			context.Background(),
			&common.ChatRequest{Content: "查下订单ORD99", Conversation: common.Conversation{ID: 888}},
			nil,
			nil,
			common.Sender{},
		)
		if err != nil {
			t.Fatalf("RunReActLoop failed: %v", err)
		}
		if !gotHasConvID || gotConvID != 888 {
			t.Fatalf("expected conversationID 888 inside tool ctx, got (%d, %v)", gotConvID, gotHasConvID)
		}
		if resp.Reply != "您的订单 ORD99 已经发货啦。" {
			t.Fatalf("unexpected reply: %s", resp.Reply)
		}
		// intermediates 应包含 [Assistant(ToolCall), Tool(Result)]，不含最终回复
		if len(intermediates) != 2 || intermediates[0].Role != schema.Assistant || intermediates[1].Role != schema.Tool {
			t.Fatalf("unexpected intermediates: %+v", intermediates)
		}
	})
}

func TestLLMService_RunReActLoop_TransferToolReturnDirectly(t *testing.T) {
	var modelCalls atomic.Int32
	mockSvc := &llmMockService{
		chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
			return &llmMockChatModel{
				generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
					modelCalls.Add(1)
					return &schema.Message{
						Role: schema.Assistant,
						ToolCalls: []schema.ToolCall{
							{
								ID: "call_transfer_1",
								Function: schema.FunctionCall{
									Name:      string(enum.ToolTransferToHuman),
									Arguments: `{"reason":"高风险业务/金额过大[转人工]"}`,
								},
							},
						},
					}, nil
				},
			}, nil
		},
	}
	setupLLMTestEnv(t, newDefaultLLMTestConfig(), mockSvc)

	// 复用真实 ToolManager 以验证本地 transfer_to_human 工具与 ReturnDirectly 契约
	realTM := NewToolManager(ToolManagerConfig{})
	svc := NewLLMService(nil, &llmMockPromptManager{}, realTM)

	resp, _, err := svc.RunReActLoop(
		context.Background(),
		&common.ChatRequest{Content: "大额退款", Conversation: common.Conversation{ID: 1}},
		nil,
		nil,
		common.Sender{},
	)
	if err != nil {
		t.Fatalf("RunReActLoop failed: %v", err)
	}
	if modelCalls.Load() != 1 {
		t.Fatalf("expected ReturnDirectly to stop after 1 model call, got %d", modelCalls.Load())
	}
	if !resp.TransferToHuman || resp.TransferReason != enum.TransferToHuman6 {
		t.Fatalf("unexpected transfer response: %+v", resp)
	}

	// 验证非法 JSON 时的转人工原因解析兜底
	if got := extractTransferReason("not-json"); got != enum.TransferToHuman5 {
		t.Fatalf("expected fallback TransferToHuman5, got %q", got)
	}
}

func TestLLMService_RunReActLoop_ExceedMaxIterations(t *testing.T) {
	cfg := newDefaultLLMTestConfig()
	cfg.Ai.MaxReActRounds = new(uint(2))

	echoTool, err := utils.InferTool("ping", "ping", func(_ context.Context, _ struct{}) (string, error) {
		return "pong", nil
	})
	if err != nil {
		t.Fatalf("create tool failed: %v", err)
	}

	mockSvc := &llmMockService{
		chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
			return &llmMockChatModel{
				generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
					return &schema.Message{
						Role: schema.Assistant,
						ToolCalls: []schema.ToolCall{
							{ID: "loop_call", Function: schema.FunctionCall{Name: "ping", Arguments: `{}`}},
						},
					}, nil
				},
			}, nil
		},
	}
	setupLLMTestEnv(t, cfg, mockSvc)

	svc := NewLLMService(nil, &llmMockPromptManager{}, &llmMockToolManager{
		buildToolsFn: func(context.Context) ([]tool.BaseTool, error) {
			return []tool.BaseTool{echoTool}, nil
		},
	})

	resp, _, runErr := svc.RunReActLoop(
		context.Background(),
		&common.ChatRequest{Content: "无限循环测试", Conversation: common.Conversation{ID: 9}},
		nil,
		nil,
		common.Sender{},
	)
	if runErr != nil {
		t.Fatalf("expected graceful fallback on ErrExceedMaxIterations, got err: %v", runErr)
	}
	if !resp.TransferToHuman || resp.TransferReason != enum.TransferToHuman5 {
		t.Fatalf("expected fallback transfer TransferToHuman5, got %+v", resp)
	}
}

func TestLLMService_RunReActLoop_RetryAndFailover(t *testing.T) {
	t.Run("空响应触发单模型重试后恢复", func(t *testing.T) {
		var calls atomic.Int32
		mockSvc := &llmMockService{
			chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
				return &llmMockChatModel{
					generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
						if calls.Add(1) == 1 {
							return schema.AssistantMessage("   ", nil), nil // 触发 isEmptyModelOutput 重试
						}
						return schema.AssistantMessage("重试成功回复", nil), nil
					},
				}, nil
			},
		}
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), mockSvc)
		svc := NewLLMService(nil, &llmMockPromptManager{}, &llmMockToolManager{})

		resp, _, err := svc.RunReActLoop(context.Background(), &common.ChatRequest{Content: "hi"}, nil, nil, common.Sender{})
		if err != nil {
			t.Fatalf("expected retry to recover, got %v", err)
		}
		if calls.Load() != 2 || resp.Reply != "重试成功回复" {
			t.Fatalf("unexpected calls=%d resp=%+v", calls.Load(), resp)
		}
	})

	t.Run("主模型重试耗尽后切换Failover模型成功", func(t *testing.T) {
		var primaryCalls, failoverCalls atomic.Int32
		mockSvc := &llmMockService{
			chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
				return &llmMockChatModel{
					generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
						primaryCalls.Add(1)
						return nil, errors.New("primary 503")
					},
				}, nil
			},
			failoverFn: func(enum.LLMRole) []model.ToolCallingChatModel {
				return []model.ToolCallingChatModel{
					&llmMockChatModel{
						generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
							failoverCalls.Add(1)
							return schema.AssistantMessage("备选模型回复", nil), nil
						},
					},
				}
			},
		}
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), mockSvc)
		svc := NewLLMService(nil, &llmMockPromptManager{}, &llmMockToolManager{})

		resp, _, err := svc.RunReActLoop(context.Background(), &common.ChatRequest{Content: "hi"}, nil, nil, common.Sender{})
		if err != nil {
			t.Fatalf("expected failover to succeed, got %v", err)
		}
		// MaxRetries=2 表示主模型共尝试 1+2=3 次后进入 Failover
		if primaryCalls.Load() != 3 || failoverCalls.Load() != 1 || resp.Reply != "备选模型回复" {
			t.Fatalf("unexpected counts primary=%d failover=%d resp=%+v", primaryCalls.Load(), failoverCalls.Load(), resp)
		}
	})

	t.Run("上下文取消时不触发重试与Failover", func(t *testing.T) {
		var primaryCalls, failoverCalls atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())

		mockSvc := &llmMockService{
			chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
				return &llmMockChatModel{
					generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
						primaryCalls.Add(1)
						cancel()
						return nil, context.Canceled
					},
				}, nil
			},
			failoverFn: func(enum.LLMRole) []model.ToolCallingChatModel {
				return []model.ToolCallingChatModel{
					&llmMockChatModel{
						generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
							failoverCalls.Add(1)
							return schema.AssistantMessage("不应执行", nil), nil
						},
					},
				}
			},
		}
		setupLLMTestEnv(t, newDefaultLLMTestConfig(), mockSvc)
		svc := NewLLMService(nil, &llmMockPromptManager{}, &llmMockToolManager{})

		_, _, err := svc.RunReActLoop(ctx, &common.ChatRequest{Content: "hi"}, nil, nil, common.Sender{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if primaryCalls.Load() != 1 || failoverCalls.Load() != 0 {
			t.Fatalf("expected no retry/failover on cancel, got primary=%d failover=%d", primaryCalls.Load(), failoverCalls.Load())
		}
	})
}

func TestLLMService_RunReActLoop_Middlewares(t *testing.T) {
	t.Run("启用Reduction截断后动态挂载read_file并卸载超长工具结果", func(t *testing.T) {
		cfg := newDefaultLLMTestConfig()
		cfg.Ai.ReductionMaxToolResultLength = new(80)

		longResult := strings.Repeat("商品详情信息_", 40) // 远超 80 字符
		detailTool, err := utils.InferTool("get_detail", "获取详情", func(context.Context, struct{}) (string, error) {
			return longResult, nil
		})
		if err != nil {
			t.Fatalf("create tool failed: %v", err)
		}

		var hasReadFileTool bool
		var observedToolMsg string
		var step atomic.Int32

		mockSvc := &llmMockService{
			chatModelFn: func(enum.LLMRole) (model.ToolCallingChatModel, error) {
				return &llmMockChatModel{
					generateFn: func(_ context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
						if step.Add(1) == 1 {
							return &schema.Message{
								Role: schema.Assistant,
								ToolCalls: []schema.ToolCall{
									{ID: "call_detail_1", Function: schema.FunctionCall{Name: "get_detail", Arguments: `{}`}},
								},
							}, nil
						}
						for _, m := range input {
							if m.Role == schema.Tool {
								observedToolMsg = m.Content
							}
						}
						return schema.AssistantMessage("已为您读取商品摘要", nil), nil
					},
				}, nil
			},
		}
		setupLLMTestEnv(t, cfg, mockSvc)

		baseTM := &llmMockToolManager{
			buildToolsFn: func(context.Context) ([]tool.BaseTool, error) {
				return []tool.BaseTool{detailTool}, nil
			},
		}
		svc := NewLLMService(nil, &llmMockPromptManager{}, &readFileCaptureToolManager{
			ToolManager: baseTM,
			onReadFile: func() {
				hasReadFileTool = true
			},
		})

		resp, _, runErr := svc.RunReActLoop(context.Background(), &common.ChatRequest{Content: "看详情"}, nil, nil, common.Sender{})
		if runErr != nil {
			t.Fatalf("RunReActLoop failed: %v", runErr)
		}
		if !hasReadFileTool {
			t.Fatal("expected read_file tool to be injected when reduction truncation enabled")
		}
		if observedToolMsg == "" || len([]rune(observedToolMsg)) >= len([]rune(longResult)) {
			t.Fatalf("expected truncated tool output (< %d runes), got %q", len([]rune(longResult)), observedToolMsg)
		}
		if resp.Reply != "已为您读取商品摘要" {
			t.Fatalf("unexpected reply: %s", resp.Reply)
		}
	})

	t.Run("启用Summarization达到消息阈值时触发摘要压缩", func(t *testing.T) {
		cfg := newDefaultLLMTestConfig()
		cfg.Ai.SummarizationEnabled = new(true)
		cfg.Ai.SummarizationTriggerTokens = new(16000)
		cfg.Ai.SummarizationTriggerMessages = new(3)

		var summaryCalls, agentCalls atomic.Int32
		var agentInputLen int

		mockSvc := &llmMockService{
			chatModelFn: func(role enum.LLMRole) (model.ToolCallingChatModel, error) {
				switch role {
				case enum.LLMRoleSummary:
					return &llmMockChatModel{
						generateFn: func(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
							summaryCalls.Add(1)
							return schema.AssistantMessage("摘要：用户此前咨询了物流进度。", nil), nil
						},
					}, nil
				default:
					return &llmMockChatModel{
						generateFn: func(_ context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
							agentCalls.Add(1)
							agentInputLen = len(input)
							return schema.AssistantMessage("为您继续查询中。", nil), nil
						},
					}, nil
				}
			},
		}
		setupLLMTestEnv(t, cfg, mockSvc)
		svc := NewLLMService(nil, &llmMockPromptManager{}, &llmMockToolManager{})

		longHistory := []*schema.Message{
			schema.UserMessage("问题1"),
			schema.AssistantMessage("回答1", nil),
			schema.UserMessage("问题2"),
			schema.AssistantMessage("回答2", nil),
			schema.UserMessage("问题3"),
			schema.AssistantMessage("回答3", nil),
		}

		resp, _, err := svc.RunReActLoop(context.Background(), &common.ChatRequest{Content: "最新问题"}, nil, longHistory, common.Sender{})
		if err != nil {
			t.Fatalf("RunReActLoop failed: %v", err)
		}
		if summaryCalls.Load() != 1 || agentCalls.Load() != 1 {
			t.Fatalf("expected summary=1 and agent=1, got summary=%d agent=%d", summaryCalls.Load(), agentCalls.Load())
		}
		if agentInputLen >= len(longHistory)+1 {
			t.Fatalf("expected compressed history (< %d msgs), got %d", len(longHistory)+1, agentInputLen)
		}
		if resp.Reply != "为您继续查询中。" {
			t.Fatalf("unexpected reply: %s", resp.Reply)
		}
	})
}

// readFileCaptureToolManager 用于在不侵入业务代码的前提下校验 read_file 挂载行为
type readFileCaptureToolManager struct {
	ToolManager
	onReadFile func()
}

func (m *readFileCaptureToolManager) NewReadFileTool(backend filesystem.Backend, maxRunes int) tool.BaseTool {
	if m.onReadFile != nil {
		m.onReadFile()
	}
	return m.ToolManager.NewReadFileTool(backend, maxRunes)
}
