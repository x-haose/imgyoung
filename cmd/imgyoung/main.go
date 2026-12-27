// ImgYoung 图床服务入口:手工装配各组件并启动;生命周期编排见 serve。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/x-haose/imgyoung/internal/infra/version"
)

// main 进程入口:解析命令行标志,启动服务或执行单次命令,按约定退出码退出。
func main() {
	if code := runCLI(os.Args[0], os.Args[1:], os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

// runCLI 解析命令行参数并分发到版本打印、容器探活或主服务运行。
// @Description: 运行参数只有 -version 与 -healthcheck,两者互斥;其余配置一律走环境变量与后台。
// 带位置参数或标志非法即返回退出码 2,不启动服务:敲错的子命令不会误启动并初始化数据目录;
// 探活失败或服务运行致命错误返回退出码 1。
// @param prog 进程名,用于用法输出
// @param args 除进程名外的命令行参数
// @param stdout 标准输出(打印版本信息)
// @param stderr 标准错误(打印参数用法与探活失败诊断)
// @return 进程退出码(0 成功,1 运行或探活失败,2 参数错误)
func runCLI(prog string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(prog, flag.ContinueOnError)
	fs.SetOutput(stderr)
	showVersion := fs.Bool("version", false, "打印版本信息并退出")
	checkHealth := fs.Bool("healthcheck", false, "探测本机运行实例的 /healthz 并退出")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "不接受参数 %s:命令行只有 -version 与 -healthcheck\n", strings.Join(fs.Args(), " "))
		fs.Usage()
		return 2
	}
	if *showVersion && *checkHealth {
		fmt.Fprintln(stderr, "-version 与 -healthcheck 不能同时使用")
		fs.Usage()
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, version.Current())
		return 0
	}
	if *checkHealth {
		if err := runHealthcheck(context.Background()); err != nil {
			fmt.Fprintf(stderr, "健康检查失败: %v\n", err)
			return 1
		}
		return 0
	}
	// os.Exit 放在 main 而非 runServer 内:确保 runServer 的 defer cleanup 先跑完再退出。
	if err := runServer(newLogger()); err != nil {
		return 1
	}
	return 0
}

// runServer 装配并运行服务直至停机;装配失败或运行致命错误时返回错误。
// @param logger 结构化日志
// @return 启动或运行错误
func runServer(logger *slog.Logger) error {
	a, cleanup, err := build(logger)
	if err != nil {
		logger.Error("启动失败", "err", err)
		return err
	}
	defer cleanup()
	if err := a.serve(); err != nil {
		logger.Error("运行失败", "err", err)
		return err
	}
	return nil
}
