package main

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestHealthcheckURL 验证各类合法监听地址的回环归一及非法地址/端口的拒绝行为。
func TestHealthcheckURL(t *testing.T) {
	validCases := []struct {
		name   string
		listen string
		want   string
	}{
		{name: "空主机默认端口", listen: ":8721", want: "http://127.0.0.1:8721/healthz"},
		{name: "带首尾空白", listen: "  :8721  ", want: "http://127.0.0.1:8721/healthz"},
		{name: "IPv4通配", listen: "0.0.0.0:8721", want: "http://127.0.0.1:8721/healthz"},
		{name: "IPv6通配", listen: "[::]:8721", want: "http://[::1]:8721/healthz"},
		{name: "IPv6零地址展开", listen: "[::0]:8721", want: "http://[::1]:8721/healthz"},
		{name: "IPv6回环", listen: "[::1]:8721", want: "http://[::1]:8721/healthz"},
		{name: "指定IPv4与端口", listen: "127.0.0.1:9000", want: "http://127.0.0.1:9000/healthz"},
		{name: "指定主机名", listen: "localhost:8080", want: "http://localhost:8080/healthz"},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := healthcheckURL(tc.listen)
			if err != nil {
				t.Fatalf("healthcheckURL(%q) 意外报错: %v", tc.listen, err)
			}
			if got != tc.want {
				t.Fatalf("healthcheckURL(%q) = %q, 期望 %q", tc.listen, got, tc.want)
			}
		})
	}

	if got := probeHost("[::]"); got != "::1" {
		t.Fatalf("probeHost(\"[::]\") = %q, 期望 \"::1\"", got)
	}

	invalidInputs := []string{
		"",
		"8721",
		"127.0.0.1",
		":0",
		"0.0.0.0:0",
		"[::]:0",
		":65536",
		":-1",
		":+8721",
		":abc",
		"127.0.0.1:",
	}
	for _, input := range invalidInputs {
		if got, err := healthcheckURL(input); err == nil {
			t.Errorf("healthcheckURL(%q) = %q, 期望返回错误", input, got)
		}
	}
}

// TestResolveListenEnv 验证 IMGYOUNG_LISTEN 未设置、正常设置与空串报错三类语义。
func TestResolveListenEnv(t *testing.T) {
	t.Run("未设置取默认值", func(t *testing.T) {
		t.Setenv(envListen, "placeholder")
		if err := os.Unsetenv(envListen); err != nil {
			t.Fatalf("Unsetenv(%s): %v", envListen, err)
		}
		got, err := resolveListenEnv()
		if err != nil {
			t.Fatalf("resolveListenEnv() 意外报错: %v", err)
		}
		if got != defaultListen {
			t.Fatalf("resolveListenEnv() = %q, 期望 %q", got, defaultListen)
		}
	})

	t.Run("设置具体地址", func(t *testing.T) {
		t.Setenv(envListen, " 127.0.0.1:9100 ")
		got, err := resolveListenEnv()
		if err != nil {
			t.Fatalf("resolveListenEnv() 意外报错: %v", err)
		}
		if got != "127.0.0.1:9100" {
			t.Fatalf("resolveListenEnv() = %q, 期望 \"127.0.0.1:9100\"", got)
		}
	})

	t.Run("空串报错", func(t *testing.T) {
		t.Setenv(envListen, "   ")
		if got, err := resolveListenEnv(); err == nil {
			t.Fatalf("resolveListenEnv() = %q, 显式置空期望报错", got)
		}
	})
}

// TestRunHealthcheck 验证 HTTP 200 "ok" 通过、非 200 或异常响应体失败、端口不可达与请求超时失败。
func TestRunHealthcheck(t *testing.T) {
	t.Run("200_ok通过", func(t *testing.T) {
		var gotMethod, gotPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod = r.Method
			gotPath = r.URL.Path
			_, _ = w.Write([]byte("  ok\n"))
		}))
		defer srv.Close()

		t.Setenv(envListen, srv.Listener.Addr().String())
		if err := runHealthcheck(context.Background()); err != nil {
			t.Fatalf("runHealthcheck() 意外失败: %v", err)
		}
		if gotMethod != http.MethodGet || gotPath != healthcheckPath {
			t.Fatalf("探活请求 = %s %s, 期望 GET %s", gotMethod, gotPath, healthcheckPath)
		}
	})

	t.Run("500状态码失败", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("internal error"))
		}))
		defer srv.Close()

		t.Setenv(envListen, srv.Listener.Addr().String())
		err := runHealthcheck(context.Background())
		if err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("runHealthcheck() 错误 = %v, 期望包含状态码 500", err)
		}
	})

	t.Run("200非ok响应体失败", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("starting"))
		}))
		defer srv.Close()

		t.Setenv(envListen, srv.Listener.Addr().String())
		if err := runHealthcheck(context.Background()); err == nil {
			t.Fatal("响应体非 ok 时期望失败")
		}
	})

	t.Run("目标端口不可达失败", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("分配临时端口: %v", err)
		}
		closedAddr := ln.Addr().String()
		_ = ln.Close()

		t.Setenv(envListen, closedAddr)
		if err := runHealthcheck(context.Background()); err == nil {
			t.Fatal("目标端口未监听时期望探活失败")
		}
	})

	t.Run("对端挂起超时失败", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer srv.Close()

		err := probeHealth(context.Background(), srv.URL+healthcheckPath, newHealthcheckClient(50*time.Millisecond))
		if err == nil {
			t.Fatal("对端超时未响应时期望探活失败")
		}
	})
}

// TestHealthcheckIgnoresProxyEnv 验证配置了 HTTP_PROXY / ALL_PROXY 时本机探活不会走外部代理。
func TestHealthcheckIgnoresProxyEnv(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxySrv.Close()

	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("http_proxy", proxySrv.URL)
	t.Setenv("ALL_PROXY", proxySrv.URL)
	t.Setenv("all_proxy", proxySrv.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	client := newHealthcheckClient(healthcheckTimeout)
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatal("探活客户端必须显式使用 Proxy == nil 的 *http.Transport")
	}

	okHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	loopbackSrv := httptest.NewServer(okHandler)
	defer loopbackSrv.Close()

	t.Setenv(envListen, loopbackSrv.Listener.Addr().String())
	if err := runHealthcheck(context.Background()); err != nil {
		t.Fatalf("设置 HTTP_PROXY 后回环探活失败: %v", err)
	}

	// Go 默认的 ProxyFromEnvironment 会自动绕过回环地址;若本机有非回环 IPv4 地址,
	// 在其上监听可端到端验证非回环本机地址同样不会落入 HTTP_PROXY。
	if ln := listenNonLoopbackIPv4(); ln != nil {
		lanSrv := &httptest.Server{
			Listener: ln,
			Config:   &http.Server{Handler: okHandler, ReadHeaderTimeout: time.Second},
		}
		lanSrv.Start()
		defer lanSrv.Close()

		t.Setenv(envListen, ln.Addr().String())
		if err := runHealthcheck(context.Background()); err != nil {
			t.Fatalf("设置 HTTP_PROXY 后本机非回环地址探活失败: %v", err)
		}
	}

	if hits := proxyHits.Load(); hits != 0 {
		t.Fatalf("探活请求不应经过 HTTP_PROXY, 实际命中代理 %d 次", hits)
	}
}

// listenNonLoopbackIPv4 尝试在本机首个非回环 IPv4 地址上绑定随机端口;无可用地址时返回 nil。
// @return 已监听的 TCP Listener,或 nil
func listenNonLoopbackIPv4() net.Listener {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP.IsLoopback() {
			continue
		}
		ip4 := ipNet.IP.To4()
		if ip4 == nil || ip4.IsUnspecified() {
			continue
		}
		ln, lerr := net.Listen("tcp", net.JoinHostPort(ip4.String(), "0"))
		if lerr == nil {
			return ln
		}
	}
	return nil
}

// TestRunCLIFlags 验证命令行标志分发、互斥检查、位置参数拒绝与退出码契约。
func TestRunCLIFlags(t *testing.T) {
	t.Run("打印版本退出码0", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := runCLI("imgyoung", []string{"-version"}, &out, &errBuf)
		if code != 0 || strings.TrimSpace(out.String()) == "" || errBuf.Len() != 0 {
			t.Fatalf("code=%d out=%q err=%q", code, out.String(), errBuf.String())
		}
	})

	t.Run("探活成功退出码0", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}))
		defer srv.Close()
		t.Setenv(envListen, srv.Listener.Addr().String())

		var out, errBuf bytes.Buffer
		code := runCLI("imgyoung", []string{"-healthcheck"}, &out, &errBuf)
		if code != 0 || errBuf.Len() != 0 {
			t.Fatalf("code=%d err=%q", code, errBuf.String())
		}
	})

	t.Run("探活失败退出码1", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		t.Setenv(envListen, srv.Listener.Addr().String())

		var out, errBuf bytes.Buffer
		code := runCLI("imgyoung", []string{"-healthcheck"}, &out, &errBuf)
		if code != 1 || !strings.Contains(errBuf.String(), "健康检查失败:") {
			t.Fatalf("code=%d err=%q, 期望退出码 1 且输出诊断错误", code, errBuf.String())
		}
	})

	t.Run("version与healthcheck互斥退出码2", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := runCLI("imgyoung", []string{"-version", "-healthcheck"}, &out, &errBuf)
		if code != 2 || !strings.Contains(errBuf.String(), "不能同时使用") {
			t.Fatalf("code=%d err=%q, 期望退出码 2 且提示互斥", code, errBuf.String())
		}
	})

	t.Run("位置参数退出码2", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		code := runCLI("imgyoung", []string{"serve"}, &out, &errBuf)
		wantMsg := "不接受参数 serve:命令行只有 -version 与 -healthcheck\n"
		if code != 2 || !strings.Contains(errBuf.String(), wantMsg) {
			t.Fatalf("code=%d err=%q, 期望包含 %q", code, errBuf.String(), wantMsg)
		}
	})

	t.Run("未知标志退出码2", func(t *testing.T) {
		var out, errBuf bytes.Buffer
		if code := runCLI("imgyoung", []string{"-unknown"}, &out, &errBuf); code != 2 {
			t.Fatalf("code=%d, 期望退出码 2", code)
		}
	})
}
