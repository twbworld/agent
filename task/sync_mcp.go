package task

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/mcp"
	"golang.org/x/sync/errgroup"
)

// MCPCapabilitiesReloader 刷新所有或指定的 MCP 服务的能力。
// 如果没有提供 mcpName，它会遍历配置中定义的所有 MCP 服务器。
// 如果提供了 mcpName，它只会刷新指定的 MCP 服务。
// 这确保了代理对 MCP 能力的了解是最新的。
func (m *Manager) MCPCapabilitiesReloader(ctx context.Context, mcpName ...string) error {
	mcpConfigs := global.Config().MCPServers
	if len(mcpConfigs) == 0 {
		global.Log.Info("未配置任何MCP服务，跳过能力刷新任务")
		return nil
	}

	// 若启动时未能成功初始化，在此处进行惰性自愈初始化
	if global.MCPService == nil {
		client, err := mcp.NewClient(ctx, global.Log, mcpConfigs, global.Version, global.Config().ProjectName)
		if err != nil {
			return fmt.Errorf("延迟初始化MCP服务失败: %w", err)
		}
		global.MCPService = client
	}

	// 如果提供了mcpName且不为空，则只刷新指定的MCP
	if len(mcpName) > 0 && mcpName[0] != "" {
		targetMCPName := mcpName[0]
		cfg, ok := mcpConfigs[targetMCPName]
		if !ok {
			return fmt.Errorf("未在配置中找到名为 '%s' 的MCP服务,刷新操作已中止", targetMCPName)
		}

		global.Log.Infof("开始刷新MCP服务 '%s' 的能力...", targetMCPName)
		if err := global.MCPService.AddOrUpdateClient(ctx, targetMCPName, cfg); err != nil {
			return fmt.Errorf("刷新MCP '%s' 能力时发生错误: %w", targetMCPName, err)
		}
		global.Log.Infof("MCP服务 '%s' 的能力刷新完成", targetMCPName)
		return nil
	}

	// 否则，刷新所有MCP服务
	global.Log.Info("开始刷新所有MCP服务能力...")

	var mu sync.Mutex
	errs := make([]error, 0, len(mcpConfigs))
	g, gCtx := errgroup.WithContext(ctx)

	for name, cfg := range mcpConfigs {
		g.Go(func() error {
			if err := global.MCPService.AddOrUpdateClient(gCtx, name, cfg); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("刷新MCP客户端 '%s' 失败: %w", name, err))
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait()

	if len(errs) > 0 {
		return fmt.Errorf("刷新MCP能力时发生错误: %w", errors.Join(errs...))
	}

	global.Log.Info("所有MCP服务能力刷新完成")
	return nil
}
