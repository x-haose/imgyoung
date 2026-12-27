// ImgYoung 容器探活客户端:向本机运行实例的 /healthz 发起无代理 HTTP 探测。
package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

// envListen HTTP 监听地址的引导配置环境变量名,与 internal/infra/config 同源。
const envListen = "IMGYOUNG_LISTEN"

// defaultListen 未设置 IMGYOUNG_LISTEN 时的默认监听地址。
const defaultListen = ":8721"

// healthcheckPath 健康检查 HTTP 路径。
const healthcheckPath = "/healthz"

// healthcheckOK 健康检查期望的响应体文本。
const healthcheckOK = "ok"

// healthcheckTimeout 单次探活请求的总超时上限,与容器 HEALTHCHECK --timeout=3s 对齐。
const healthcheckTimeout = 3 * time.Second

// healthcheckBodyLimit 探活响应体的最大读取字节数,防止异常对端返回大响应消耗内存。
const healthcheckBodyLimit = 64

// runHealthcheck 按环境变量解析本机监听地址并探测 /healthz。
// @Description: 只读取 IMGYOUNG_LISTEN,不触碰数据目录、数据库或主密钥,可在只读环境与任意 uid 下运行。
// @param ctx 控制超时与取消
// @return 环境变量非法、监听地址不可解析、请求失败或响应非 200 "ok" 时的错误
func runHealthcheck(ctx context.Context) error {
	listen, err := resolveListenEnv()
	if err != nil {
		return err
	}
	targetURL, err := healthcheckURL(listen)
	if err != nil {
		return err
	}
	return probeHealth(ctx, targetURL, newHealthcheckClient(healthcheckTimeout))
}

// resolveListenEnv 读取 IMGYOUNG_LISTEN 环境变量:未设置时取默认值,显式设为空串或纯空白时报错。
// @return 去除首尾空白后的监听地址
// @return 显式设为空值时的错误
func resolveListenEnv() (string, error) {
	raw, ok := os.LookupEnv(envListen)
	if !ok {
		return defaultListen, nil
	}
	listen := strings.TrimSpace(raw)
	if listen == "" {
		return "", fmt.Errorf("%s 不能为空值;要用默认值 %q 请不设置该变量", envListen, defaultListen)
	}
	return listen, nil
}

// healthcheckURL 将服务监听地址转换为本机 HTTP 探活 URL。
// @Description: 通配监听地址(空主机、0.0.0.0、:: 等)按协议族归一到 127.0.0.1 或 ::1;
// 端口必须为 1..65535 的具体数值(端口 0 由内核动态分配,外部探活进程无从得知实际端口)。
// @param listen 形如 ":8721"、"0.0.0.0:8721"、"[::]:8721" 或 "127.0.0.1:9000" 的监听地址
// @return 形如 "http://127.0.0.1:8721/healthz" 的完整探活 URL
// @return 地址格式错误或端口不在 1..65535 范围内时的错误
func healthcheckURL(listen string) (string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		return "", fmt.Errorf("解析监听地址 %q: %w", listen, err)
	}
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNum == 0 {
		return "", fmt.Errorf("监听地址 %q 的端口 %q 非法", listen, port)
	}
	addr := net.JoinHostPort(probeHost(host), strconv.FormatUint(portNum, 10))
	return "http://" + addr + healthcheckPath, nil
}

// probeHost 将监听地址中的通配或空主机名归一为本机回环地址。
// @param host net.SplitHostPort 拆出的主机部分
// @return 供本机 HTTP 客户端连接的目标主机
func probeHost(host string) string {
	switch host {
	case "", "0.0.0.0":
		return "127.0.0.1"
	case "::", "[::]":
		return "::1"
	default:
		if ip, err := netip.ParseAddr(host); err == nil && ip.IsUnspecified() {
			if ip.Is6() {
				return "::1"
			}
			return "127.0.0.1"
		}
		return host
	}
}

// newHealthcheckClient 构造禁用代理的本机探活 HTTP 客户端。
// @Description: Transport.Proxy 显式置 nil,忽略 HTTP_PROXY / ALL_PROXY 等环境变量——用户为外网 URL 转存
// 配置代理时,本机探活不得被劫持到外部代理,否则会导致容器被误判不健康而反复重启。
// @param timeout 整次 HTTP 请求超时
// @return 探活专用的 HTTP 客户端
func newHealthcheckClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Proxy: nil},
	}
}

// probeHealth 向目标探活 URL 发起 GET 请求并校验状态码 200 与响应体 "ok"。
// @param ctx 控制取消与截止时间
// @param targetURL 完整的 /healthz URL
// @param client 探活 HTTP 客户端
// @return 请求失败、状态码非 200 或响应体去空白后不为 "ok" 时的错误
func probeHealth(ctx context.Context, targetURL string, client *http.Client) error {
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return fmt.Errorf("构造探活请求: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("请求 %s: %w", targetURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, healthcheckBodyLimit))
	if err != nil {
		return fmt.Errorf("读取 %s 响应: %w", targetURL, err)
	}
	body := strings.TrimSpace(string(raw))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s 返回状态码 %d(响应体 %q)", targetURL, resp.StatusCode, body)
	}
	if body != healthcheckOK {
		return fmt.Errorf("%s 响应体为 %q,期望 %q", targetURL, body, healthcheckOK)
	}
	return nil
}
