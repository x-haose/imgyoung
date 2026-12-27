package db_test

import (
	"database/sql"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/x-haose/imgyoung/internal/infra/db"
)

// TestOpenConfiguresReadWritePools 验证写池单连接、读池按核数限制最大打开与空闲连接数,且空闲连接不会被回收到默认 2 条。
func TestOpenConfiguresReadWritePools(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "pool.db"))
	if err != nil {
		t.Fatalf("打开数据库: %v", err)
	}
	t.Cleanup(func() {
		if cerr := conn.Close(); cerr != nil {
			t.Errorf("关闭数据库: %v", cerr)
		}
	})

	wantMaxRead := max(4, runtime.GOMAXPROCS(0)*2)
	wantIdleRead := max(4, runtime.GOMAXPROCS(0))
	if got := conn.Writer().Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("写连接池 MaxOpenConnections = %d, 期望 1", got)
	}
	if got := conn.Reader().Stats().MaxOpenConnections; got != wantMaxRead {
		t.Fatalf("读连接池 MaxOpenConnections = %d, 期望 %d", got, wantMaxRead)
	}

	// 同时借出 wantIdleRead 条读连接再一并归还,验证空闲池保留全部连接而不回落到 sql.DB 默认的 2 条。
	ctx := t.Context()
	held := make([]*sql.Conn, 0, wantIdleRead)
	for range wantIdleRead {
		c, cerr := conn.Reader().Conn(ctx)
		if cerr != nil {
			t.Fatalf("借出读连接: %v", cerr)
		}
		var one int
		if qerr := c.QueryRowContext(ctx, "SELECT 1").Scan(&one); qerr != nil || one != 1 {
			t.Fatalf("读连接探活 = %d, err = %v", one, qerr)
		}
		held = append(held, c)
	}
	for _, c := range held {
		if cerr := c.Close(); cerr != nil {
			t.Fatalf("归还读连接: %v", cerr)
		}
	}
	if got := conn.Reader().Stats().Idle; got != wantIdleRead {
		t.Fatalf("归还后空闲读连接数 = %d, 期望 %d", got, wantIdleRead)
	}
}
