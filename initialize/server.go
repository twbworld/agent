package initialize

import (
	"context"
	"net/http"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/twbworld/agent/task"

	"github.com/cloudwego/eino/callbacks"
	"github.com/gin-gonic/gin"
	"github.com/twbworld/agent/global"
	"github.com/twbworld/agent/internal/llm"
	"github.com/twbworld/agent/router"
	"github.com/twbworld/agent/service"
	"github.com/twbworld/agent/service/admin"
	"github.com/twbworld/agent/service/common"
	"github.com/twbworld/agent/service/user"
	"github.com/twbworld/agent/utils"
)

var server *http.Server

// Start 负责初始化并启动所有服务
func Start(initCtx context.Context, initializer *Initializer, taskManager *task.Manager, startTime time.Time) {
	service.Common = common.NewServiceGroup()
	obs := llm.NewObservability(global.Log, service.Common.AlertService)
	// 注册 Eino 全局可观测性切面（非并发安全，必须在定时器和数据加载等组件调度前单次注入）
	callbacks.AppendGlobalHandlers(obs.Handler())

	// 启动 定时器和数据加载 等系统级服务
	if err := initializer.timerStart(taskManager); err != nil {
		global.Log.Fatalf("启动定时器失败: %v", err)
	}
	initializer.loadData(initCtx, taskManager)

	service.User = user.NewServiceGroup(service.Common.AsyncService, service.Common.AlertService)
	service.Admin = admin.NewServiceGroup(taskManager, service.Common.AsyncService, global.Notifier)

	initializer.InitGinLog()

	initGinServer(obs)

	go startServer()

	logStartupInfo(startTime)

	waitForShutdown()
}

func initGinServer(obs llm.ObservabilityProvider) {
	mode := gin.ReleaseMode
	if global.Config().Debug {
		mode = gin.DebugMode
	}
	gin.SetMode(mode)

	ginServer := gin.New()
	// 非Debug模式下,不记录常规的请求日志
	if global.Config().Debug {
		ginServer.Use(gin.Logger())
	}
	ginServer.Use(gin.Recovery())

	router.Start(ginServer, obs)

	ginServer.ForwardedByClientIP = true

	csrf := http.NewCrossOriginProtection()
	if global.Config().Domain != "" {
		if err := csrf.AddTrustedOrigin(global.Config().Domain); err != nil {
			global.Log.Warnf("添加CSRF可信来源失败 (domain=%s): %v", global.Config().Domain, err)
		}
	}

	server = &http.Server{
		Addr:    global.Config().GinAddr,
		Handler: csrf.Handler(ginServer),
	}
}

// 启动HTTP服务器
func startServer() {
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		global.Log.Panic("服务出错[isjfio]: ", err.Error()) //外部并不能捕获Panic
	}
}

// 记录启动信息
func logStartupInfo(startTime time.Time) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	global.Log.Infof("已启动, 耗时: %v, 版本: %s, Go: %s, 端口: %s, 模式: %s, PID: %d, 内存: %gMiB", time.Since(startTime), global.Version, runtime.Version(), global.Config().GinAddr, gin.Mode(), syscall.Getpid(), utils.NumberFormat(float32(m.Alloc)/1024/1024))

	service.Common.AsyncService.GoSafe(func() {
		if err := global.Notifier.Send("已启动"); err != nil {
			global.Log.Warnf("发送TG通知失败: %v", err)
		}
	})
}

// 阻塞并等待关闭信号(ctrl+C)
func waitForShutdown() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	<-ctx.Done() //阻塞等待

	//来到这 证明有关闭指令,将进行平滑优雅关闭服务

	global.Log.Infof("程序关闭中..., port: %s, pid: %d", global.Config().GinAddr, syscall.Getpid())

	shutdownServer()
}

// 平滑关闭服务器
func shutdownServer() {
	//给程序最多5秒处理余下请求
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	//关闭监听端口
	if err := server.Shutdown(ctx); err != nil {
		global.Log.Panicln("服务关闭出错[oijojiud]", err)
	}
	global.Log.Infoln("退出成功")
	service.Common.AsyncService.GoSafe(func() {
		if err := global.Notifier.Send("退出成功"); err != nil {
			global.Log.Warnf("发送TG通知失败: %v", err)
		}
	})
}
