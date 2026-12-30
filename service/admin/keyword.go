package admin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	serviceCommon "github.com/twbworld/agent/service/common"
	"github.com/twbworld/agent/task"
	"github.com/twbworld/agent/utils"
	"golang.org/x/sync/errgroup"
)

// KeywordService 定义知识库条目管理接口。
type KeywordService interface {
	// ListItems 从 Chatwoot 获取所有预设回复，并归类为知识条目。
	ListItems(ctx context.Context) ([]*common.KnowledgeItem, error)
	// UpsertItem 创建或更新知识条目。
	UpsertItem(ctx context.Context, req *common.UpsertKnowledgeItemRequest) error
	// DeleteItem 删除与知识条目相关的所有预设回复。
	DeleteItem(ctx context.Context, itemID string) error
	// GenerateQuestions 调用 LLM 根据上下文生成问题。
	GenerateQuestions(ctx context.Context, req *common.GenerateQuestionRequest) (*common.GenerateQuestionResponse, error)
	// ForceSync 手动触发知识库同步任务。
	ForceSync(ctx context.Context) error
}

type keywordService struct {
	taskManager      *task.Manager
	async            serviceCommon.AsyncService
	prompts          llm.PromptManager
	conflictSearcher knowledgeConflictSearcher
	questionSchema   *jsonschema.Schema
	questionRunner   *llm.StructuredRunner[common.GenerateQuestionResponse]
}

// NewKeywordService 创建 KeywordService 实例。
func NewKeywordService(tm *task.Manager, async serviceCommon.AsyncService, prompts llm.PromptManager) KeywordService {
	r := jsonschema.Reflector{
		AllowAdditionalProperties: false,
		DoNotReference:            true,
	}
	questionParser := schema.NewMessageJSONParser[common.GenerateQuestionResponse](&schema.MessageJSONParseConfig{
		ParseFrom: schema.MessageParseFromContent,
	})
	return &keywordService{
		taskManager:      tm,
		async:            async,
		prompts:          prompts,
		conflictSearcher: &dao.VectorDB{},
		questionSchema:   r.Reflect(&common.GenerateQuestionResponse{}),
		questionRunner: llm.NewStructuredRunner(
			enum.LLMRoleSummary,
			questionParser,
			llm.WithStructuredRetries[common.GenerateQuestionResponse](1),
			llm.WithStructuredLogger[common.GenerateQuestionResponse](global.Log),
			llm.WithPostProcess(cleanGeneratedQuestions),
		),
	}
}

func (s *keywordService) ListItems(ctx context.Context) ([]*common.KnowledgeItem, error) {
	if global.ChatwootService == nil {
		return nil, errors.New("chatwoot 服务未初始化")
	}

	responses, err := global.ChatwootService.GetCannedResponses(ctx)
	if err != nil {
		return nil, fmt.Errorf("从 Chatwoot 获取预设回复失败: %w", err)
	}

	// 按答案内容的哈希值对问题进行分组，并记录最新的更新时间
	groupedItems := make(map[string]*common.KnowledgeItem)
	for _, resp := range responses {
		if resp.Content == "" {
			continue
		}

		qType, qText := s.parseShortCode(resp.ShortCode)
		if qText == "" {
			continue
		}

		// 解析更新时间
		updatedAt, ok := utils.ParseTime(resp.UpdatedAt, global.Tz)
		if !ok && global.Log != nil {
			global.Log.Warnf("解析预设回复 #%d 的更新时间 '%s' 失败", resp.Id, resp.UpdatedAt)
		}
		updatedAtUnix := updatedAt.Unix()

		// 使用内容的哈希值作为分组的键
		contentHash := utils.Hash(resp.Content)

		item, exists := groupedItems[contentHash]
		if !exists {
			item = &common.KnowledgeItem{
				ID:        contentHash,
				Answer:    resp.Content,
				Questions: []*common.Question{},
				UpdatedAt: updatedAtUnix,
			}
			groupedItems[contentHash] = item
		}

		// 追加问题
		item.Questions = append(item.Questions, &common.Question{
			ID:       resp.Id,
			Question: qText,
			Type:     string(qType),
		})

		// 更新该知识条目的最新时间戳
		if updatedAtUnix > item.UpdatedAt {
			item.UpdatedAt = updatedAtUnix
		}
	}

	// 将 map 转换为切片以便排序
	knowledgeItems := make([]*common.KnowledgeItem, 0, len(groupedItems))
	for _, item := range groupedItems {
		knowledgeItems = append(knowledgeItems, item)
	}

	// 按更新时间降序排序
	slices.SortFunc(knowledgeItems, func(a, b *common.KnowledgeItem) int {
		return cmp.Compare(b.UpdatedAt, a.UpdatedAt)
	})

	return knowledgeItems, nil
}

func (s *keywordService) UpsertItem(ctx context.Context, req *common.UpsertKnowledgeItemRequest) error {
	if global.ChatwootService == nil {
		return errors.New("chatwoot 服务未初始化")
	}
	if req == nil {
		return errors.New("请求不能为空")
	}

	const maxQuestionsPerItem = 20
	if len(req.Questions) > maxQuestionsPerItem {
		return fmt.Errorf("每个知识条目最多只能关联 %d 个问题", maxQuestionsPerItem)
	}

	// 1. 更新前读取旧条目，并在任何写入前完成冲突校验
	var oldResponses []chatwoot.CannedResponse
	if req.ID != "" {
		var err error
		oldResponses, err = s.findByGroupID(ctx, req.ID)
		if err != nil {
			return fmt.Errorf("更新时获取旧条目失败: %w", err)
		}
	}
	if err := s.validateKnowledgeConflicts(ctx, req, oldResponses); err != nil {
		return err
	}

	// 2. 校验通过后，才删除 Chatwoot 上的旧条目
	if len(oldResponses) > 0 {
		if err := s.deleteResponses(ctx, oldResponses); err != nil {
			return fmt.Errorf("更新时删除旧条目失败: %w", err)
		}
		// 异步执行旧条目的缓存清理
		s.async.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			s.purgeLocalCaches(bgCtx, oldResponses)
		})
	}

	// 3. 并发地在 Chatwoot 中创建所有新条目，并收集创建成功的结果
	var createdResponses []chatwoot.CannedResponse
	var mu sync.Mutex
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(10)

	for _, q := range req.Questions {
		g.Go(func() error {
			shortCode := s.buildShortCode(q.Type, q.Question)
			newResp, err := global.ChatwootService.CreateCannedResponse(gCtx, shortCode, req.Answer)
			if err != nil {
				return fmt.Errorf("为问题 '%s' 创建预设回复失败: %w", q.Question, err)
			}
			mu.Lock()
			createdResponses = append(createdResponses, *newResp)
			mu.Unlock()
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return err
	}

	// 4. 对刚刚创建的条目执行“实时精准更新”
	if len(createdResponses) > 0 {
		s.async.GoSafe(func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := s.taskManager.ProcessAndCacheResponses(bgCtx, createdResponses); err != nil {
				global.Log.Errorf("UpsertItem后执行实时精准缓存失败: %v", err)
			}
		})
	}

	// 5. 调度一个延迟后的“延迟重同步校准”任务
	var debounceDelay time.Duration
	if cfg := global.Config(); cfg != nil && cfg.Ai.KeywordReloadDebounce != nil {
		debounceDelay = time.Duration(*cfg.Ai.KeywordReloadDebounce) * time.Second
	}
	s.taskManager.DebounceKeywordReload(debounceDelay)

	return nil
}

func (s *keywordService) DeleteItem(ctx context.Context, itemID string) error {
	// 1. 从 Chatwoot 查找并删除条目，同时获取被删除条目的详细信息
	deletedResponses, err := s.findAndDeleteByGroupID(ctx, itemID)
	if err != nil {
		return err
	}
	if len(deletedResponses) == 0 {
		global.Log.Infof("DeleteItem: 未找到与 groupID %s 匹配的条目，无需操作", itemID)
		return nil
	}

	// 2. 对本地所有缓存进行精准清理
	if err := s.purgeLocalCaches(ctx, deletedResponses); err != nil {
		// 即便缓存清理失败，也不应阻塞主流程，因为有每日同步任务作为兜底
		global.Log.Errorf("精准清理缓存失败，等待每日同步任务修复: %v", err)
	}

	return nil
}

func (s *keywordService) GenerateQuestions(ctx context.Context, req *common.GenerateQuestionRequest) (*common.GenerateQuestionResponse, error) {
	if global.LLMService == nil || s.prompts == nil {
		return nil, errors.New("服务暂不可用, 请联系管理员")
	}

	messages, err := s.prompts.FormatQuestion(ctx, req.Type, req.Context)
	if err != nil {
		return nil, fmt.Errorf("格式化问题生成提示词失败: %w", err)
	}

	// 通过 Eino Chain 执行结构化输出（含代码块清洗、MessageParser、结果过滤与容灾重试）
	resp, err := s.questionRunner.Run(
		ctx,
		global.LLMService,
		messages,
		llm.WithDisableThinking(),
		llm.WithStructuredOutput(enum.SchemaNameGenerateQuestion, s.questionSchema, true),
	)
	if err != nil {
		return nil, fmt.Errorf("调用LLM生成问题失败: %w", err)
	}

	return &resp, nil
}

func cleanGeneratedQuestions(_ context.Context, resp common.GenerateQuestionResponse) (common.GenerateQuestionResponse, error) {
	// 保底过滤，剔除空字符串
	cleaned := make([]string, 0, len(resp.Questions))
	for _, q := range resp.Questions {
		if trimmed := strings.TrimSpace(q); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 {
		return common.GenerateQuestionResponse{}, errors.New("生成的问题列表为空")
	}
	return common.GenerateQuestionResponse{Questions: cleaned}, nil
}

func (s *keywordService) ForceSync(ctx context.Context) error {
	return s.taskManager.KeywordReloader(ctx)
}

// --- 辅助方法 ---

// findAndDeleteByGroupID 根据分组 ID 查找并删除所有关联的预设回复，并返回被删除的条目列表。
func (s *keywordService) findAndDeleteByGroupID(ctx context.Context, groupID string) ([]chatwoot.CannedResponse, error) {
	responses, err := s.findByGroupID(ctx, groupID)
	if err != nil {
		return nil, err
	}
	if err := s.deleteResponses(ctx, responses); err != nil {
		return nil, err
	}
	return responses, nil
}

func (s *keywordService) findByGroupID(ctx context.Context, groupID string) ([]chatwoot.CannedResponse, error) {
	if global.ChatwootService == nil {
		return nil, errors.New("chatwoot 服务未初始化")
	}
	allResponses, err := global.ChatwootService.GetCannedResponses(ctx)
	if err != nil {
		return nil, fmt.Errorf("删除时获取全量预设回复失败: %w", err)
	}

	var responsesToDelete []chatwoot.CannedResponse
	for _, resp := range allResponses {
		if utils.Hash(resp.Content) == groupID {
			responsesToDelete = append(responsesToDelete, resp)
		}
	}

	return responsesToDelete, nil
}

func (s *keywordService) deleteResponses(ctx context.Context, responses []chatwoot.CannedResponse) error {
	g, gCtx := errgroup.WithContext(ctx)
	g.SetLimit(10)
	for _, resp := range responses {
		g.Go(func() error {
			return global.ChatwootService.DeleteCannedResponse(gCtx, resp.Id)
		})
	}
	return g.Wait()
}

// purgeLocalCaches 对内存、Redis 和 VectorDB 进行精准的缓存清理。
func (s *keywordService) purgeLocalCaches(ctx context.Context, deletedResponses []chatwoot.CannedResponse) error {
	var shortCodesToDel []string
	var vectorIDsToDel []string

	for _, resp := range deletedResponses {
		qType, qText := s.parseShortCode(resp.ShortCode)
		if qText == "" {
			continue
		}

		// 收集用于精确匹配的 short code
		if qType == enum.KeywordTypeExact || qType == enum.KeywordTypeHybrid {
			shortCodesToDel = append(shortCodesToDel, strings.ToLower(qText))
		}

		// 收集用于语义匹配的 vector id
		if qType == enum.KeywordTypeSemantic || qType == enum.KeywordTypeHybrid {
			vectorIDsToDel = append(vectorIDsToDel, fmt.Sprintf("%s%d", dao.CannedResponseVectorIDPrefix, resp.Id))
		}
	}

	g, gCtx := errgroup.WithContext(ctx)

	// 清理 Redis 和内存
	if len(shortCodesToDel) > 0 {
		g.Go(func() error {
			// 清理内存 Map
			global.CannedResponses.Lock()
			for _, code := range shortCodesToDel {
				delete(global.CannedResponses.Data, code)
			}
			global.CannedResponses.Unlock()
			global.Log.Debugf("精准清理内存缓存: %v", shortCodesToDel)

			// 清理 Redis
			if global.RedisClient != nil {
				if _, err := dao.App.KeywordsDB.DeleteKeywordsFromRedis(gCtx, shortCodesToDel); err != nil {
					return fmt.Errorf("精准清理 Redis 失败: %w", err)
				}
				global.Log.Debugf("精准清理 Redis 缓存: %v", shortCodesToDel)
			}
			return nil
		})
	}

	// 清理 VectorDB
	if len(vectorIDsToDel) > 0 && global.VectorDB != nil {
		g.Go(func() error {
			if _, err := dao.App.VectorDB.DeleteByIDs(gCtx, vectorIDsToDel); err != nil {
				return fmt.Errorf("精准清理 VectorDB 失败: %w", err)
			}
			global.Log.Debugf("精准清理 VectorDB 缓存: %v", vectorIDsToDel)
			return nil
		})
	}

	return g.Wait()
}

// parseShortCode 从 short_code 字符串中解析类型和文本。
func (s *keywordService) parseShortCode(shortCode string) (qType enum.KeywordType, qText string) {
	if after, ok := strings.CutPrefix(shortCode, enum.HybridPrefix); ok {
		return enum.KeywordTypeHybrid, after
	}
	if after, ok := strings.CutPrefix(shortCode, enum.SemanticPrefix); ok {
		return enum.KeywordTypeSemantic, after
	}
	return enum.KeywordTypeExact, shortCode
}

// buildShortCode 从类型和文本构建 short_code 字符串。
func (s *keywordService) buildShortCode(qType string, qText string) string {
	switch enum.KeywordType(qType) {
	case enum.KeywordTypeHybrid:
		return enum.HybridPrefix + qText
	case enum.KeywordTypeSemantic:
		return enum.SemanticPrefix + qText
	default: // EXACT
		return qText
	}
}
