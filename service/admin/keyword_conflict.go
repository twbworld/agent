package admin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/twbworld/agent/dao"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/chatwoot"
	"github.com/twbworld/agent/model/common"
	"github.com/twbworld/agent/model/enum"
	"github.com/twbworld/agent/utils"
	"golang.org/x/sync/errgroup"
)

const (
	defaultKeywordConflictThreshold  = float32(0.92)
	keywordConflictSearchLimit       = int64(3)
	keywordConflictSearchConcurrency = 4
)

type knowledgeConflictSearcher interface {
	SearchExcludingIDs(ctx context.Context, query string, limit int64, scoreThreshold float32, excludeIDs []string) ([]dao.SearchResult, error)
}

type keywordConflictConfig struct {
	threshold float32
	failOpen  bool
	timeout   time.Duration
}

type keywordConflictSearchResult struct {
	hits []dao.SearchResult
	err  error
}

func readKeywordConflictConfig() keywordConflictConfig {
	cfg := keywordConflictConfig{
		threshold: defaultKeywordConflictThreshold,
		failOpen:  true,
		timeout:   5 * time.Second,
	}
	if current := global.Config(); current != nil {
		if current.Ai.KeywordConflictThreshold != nil &&
			*current.Ai.KeywordConflictThreshold >= 0 && *current.Ai.KeywordConflictThreshold <= 1 {
			cfg.threshold = *current.Ai.KeywordConflictThreshold
		}
		if current.Ai.KeywordConflictFailOpen != nil {
			cfg.failOpen = *current.Ai.KeywordConflictFailOpen
		}
		if current.LLMEmbedding.Timeout > 0 {
			cfg.timeout = time.Duration(current.LLMEmbedding.Timeout) * time.Second
		}
	}
	return cfg
}

// validateKnowledgeConflicts 逐题检查其他条目；同条目允许相似问法，仅拦截批量重复问题。
func (s *keywordService) validateKnowledgeConflicts(ctx context.Context, req *common.UpsertKnowledgeItemRequest, oldResponses []chatwoot.CannedResponse) error {
	cfg := readKeywordConflictConfig()
	if cfg.threshold <= 0 || req == nil {
		return nil
	}

	questions := make([]*common.Question, 0, len(req.Questions))
	seenQuestions := make(map[string]*common.Question, len(req.Questions))
	duplicates := make([]common.KnowledgeConflict, 0)
	for _, question := range req.Questions {
		if !isSemanticQuestion(question) {
			continue
		}
		text := strings.TrimSpace(question.Question)
		if text == "" {
			continue
		}
		normalized := strings.ToLower(text)
		if previous, ok := seenQuestions[normalized]; ok {
			duplicates = append(duplicates, common.KnowledgeConflict{
				Kind:             common.KnowledgeConflictDuplicate,
				Question:         question.Question,
				ExistingQuestion: previous.Question,
				ExistingItemID:   req.ID,
				ExistingAnswer:   req.Answer,
				Similarity:       1,
				Threshold:        cfg.threshold,
			})
			continue
		}
		seenQuestions[normalized] = question
		questions = append(questions, question)
	}
	if len(duplicates) > 0 {
		return &common.KnowledgeConflictError{Conflicts: duplicates}
	}
	if len(questions) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if s.conflictSearcher == nil {
		return handleKeywordConflictError(ctx, "向量服务未初始化", dao.ErrVectorUnavailable, cfg.failOpen)
	}

	excludeIDs := make([]string, 0, len(oldResponses))
	for _, response := range oldResponses {
		qType, _ := s.parseShortCode(response.ShortCode)
		if qType == enum.KeywordTypeSemantic || qType == enum.KeywordTypeHybrid {
			excludeIDs = append(excludeIDs, fmt.Sprintf("%s%d", dao.CannedResponseVectorIDPrefix, response.Id))
		}
	}

	// 每个协程只写自己的结果槽位，等待全部完成后按请求顺序生成稳定错误。
	results := make([]keywordConflictSearchResult, len(questions))
	var g errgroup.Group
	g.SetLimit(keywordConflictSearchConcurrency)
	for i, question := range questions {
		g.Go(func() error {
			searchCtx := ctx
			cancel := func() {}
			if cfg.timeout > 0 {
				searchCtx, cancel = context.WithTimeout(ctx, cfg.timeout)
			}
			defer cancel()
			results[i].hits, results[i].err = s.conflictSearcher.SearchExcludingIDs(
				searchCtx, strings.TrimSpace(question.Question), keywordConflictSearchLimit, cfg.threshold, excludeIDs,
			)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}

	for i, result := range results {
		if result.err == nil || errors.Is(result.err, sql.ErrNoRows) {
			continue
		}
		if err := handleKeywordConflictError(ctx, questions[i].Question, result.err, cfg.failOpen); err != nil {
			return err
		}
	}

	conflicts := make([]common.KnowledgeConflict, 0)
	for i, result := range results {
		seenSources := make(map[int64]struct{}, len(result.hits))
		for _, hit := range result.hits {
			if hit.Similarity < cfg.threshold {
				continue
			}
			if hit.SourceID != 0 {
				if _, ok := seenSources[hit.SourceID]; ok {
					continue
				}
				seenSources[hit.SourceID] = struct{}{}
			}
			conflicts = append(conflicts, common.KnowledgeConflict{
				Kind:             common.KnowledgeConflictSemantic,
				Question:         questions[i].Question,
				ExistingQuestion: hit.Question,
				ExistingItemID:   utils.Hash(hit.Answer),
				ExistingAnswer:   hit.Answer,
				SourceID:         hit.SourceID,
				Similarity:       hit.Similarity,
				Threshold:        cfg.threshold,
			})
		}
	}
	if len(conflicts) > 0 {
		return &common.KnowledgeConflictError{Conflicts: conflicts}
	}
	return nil
}

func isSemanticQuestion(question *common.Question) bool {
	if question == nil {
		return false
	}
	qType := enum.KeywordType(question.Type)
	return qType == enum.KeywordTypeSemantic || qType == enum.KeywordTypeHybrid
}

func handleKeywordConflictError(ctx context.Context, question string, err error, failOpen bool) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	if !failOpen {
		return fmt.Errorf("知识冲突校验服务不可用，已阻止入库，请稍后重试: %w", err)
	}
	if global.Log != nil {
		global.Log.Warnf("问题“%s”的语义冲突校验失败，按配置降级放行: %v", question, err)
	}
	return nil
}
