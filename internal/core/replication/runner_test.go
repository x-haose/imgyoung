package replication_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/x-haose/imgyoung/internal/core/channel"
	"github.com/x-haose/imgyoung/internal/core/replication"
	"github.com/x-haose/imgyoung/internal/core/testenv"
	"github.com/x-haose/imgyoung/internal/infra/db/dbtest"
	"github.com/x-haose/imgyoung/store/driver"
)

// countJobsByKindAndState 查询 river_job 表中指定 kind 与 state 的任务数;state 为空时统计该 kind 全部任务。
// @param t 测试上下文
// @param conn 数据库连接
// @param kind 任务类型标识
// @param state 任务状态,空串表示不限状态
// @return 匹配的任务行数
func countJobsByKindAndState(t *testing.T, conn *sql.DB, kind, state string) int {
	t.Helper()
	var n int
	var err error
	if state == "" {
		err = conn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM river_job WHERE kind = ?", kind).Scan(&n)
	} else {
		err = conn.QueryRowContext(t.Context(),
			"SELECT COUNT(*) FROM river_job WHERE kind = ? AND state = ?", kind, state).Scan(&n)
	}
	if err != nil {
		t.Fatalf("统计任务(%s/%s): %v", kind, state, err)
	}
	return n
}

// TestEnqueueDeleteAllowsReinsertAfterCompletion 验证同一(渠道, key)删除任务在途时去重,
// 执行完成进入 completed 后再次入队能创建并执行第二次删除任务。
func TestEnqueueDeleteAllowsReinsertAfterCompletion(t *testing.T) {
	env := newEnv(t, false)
	ctx := t.Context()
	const key = "redelete_00000000"
	payload := []byte("delete-me")

	// 在途态去重:尚未被 worker 消化时,连续入队两次只落 1 条任务。
	for range 2 {
		if err := env.runner.EnqueueDelete(ctx, env.backup.ID, key); err != nil {
			t.Fatalf("首次入队删除任务: %v", err)
		}
	}
	if got := countJobsByKindAndState(t, env.conn, replication.DeleteObjectArgs{}.Kind(), ""); got != 1 {
		t.Fatalf("在途去重后任务数 = %d, 期望 1", got)
	}

	if err := env.backup.Driver.Put(ctx, key, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("首次写入待删对象: %v", err)
	}
	if err := env.runner.Start(ctx); err != nil {
		t.Fatalf("启动 Runner: %v", err)
	}
	t.Cleanup(func() {
		if serr := env.runner.Stop(t.Context()); serr != nil {
			t.Errorf("停止 Runner: %v", serr)
		}
	})

	kind := replication.DeleteObjectArgs{}.Kind()
	waitUntil(t, 15*time.Second, "首次删除任务完成", func() bool {
		return countJobsByKindAndState(t, env.conn, kind, "completed") == 1
	})
	if _, err := env.backup.Driver.Stat(ctx, key); !errors.Is(err, driver.ErrNotFound) {
		t.Fatalf("首次删除后对象仍在: %v", err)
	}

	// 模拟记录找回或快照恢复后同键对象重现并再次删除:completed 任务不挡二次入队。
	if err := env.backup.Driver.Put(ctx, key, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("二次写入同键对象: %v", err)
	}
	if err := env.runner.EnqueueDelete(ctx, env.backup.ID, key); err != nil {
		t.Fatalf("二次入队删除任务: %v", err)
	}
	waitUntil(t, 15*time.Second, "二次删除任务完成", func() bool {
		return countJobsByKindAndState(t, env.conn, kind, "completed") == 2
	})
	if _, err := env.backup.Driver.Stat(ctx, key); !errors.Is(err, driver.ErrNotFound) {
		t.Fatalf("二次删除后对象未被清除: %v", err)
	}
}

// recordingPurger 记录 Purge 调用次数的测试替身。
type recordingPurger struct {
	calls atomic.Int64 // 已执行的 Purge 调用总次数
}

// Purge 记录一次缓存清理调用。
// @param ctx 控制超时与取消
// @param urls 待清理的 URL 列表
// @return 恒为 nil
func (p *recordingPurger) Purge(_ context.Context, _ []string) error {
	p.calls.Add(1)
	return nil
}

// TestEnqueuePurgeAllowsReinsertAfterCompletion 验证同一 URL 集的 CDN 清理任务在途时去重,
// 执行完成进入 completed 后再次入队能创建并执行第二次清理任务。
func TestEnqueuePurgeAllowsReinsertAfterCompletion(t *testing.T) {
	tenv := testenv.New(t)
	ctx := t.Context()
	purger := &recordingPurger{}
	runner, err := replication.NewRunner(replication.RunnerConfig{
		Conn: tenv.Conn, Queries: tenv.Queries, Manager: tenv.Manager, Purger: purger, Logger: tenv.Logger,
	})
	if err != nil {
		t.Fatalf("NewRunner 返回错误: %v", err)
	}

	urls := []string{"https://img.example.com/a.png", "https://img.example.com/a.png?w=200"}
	for range 2 {
		if err := runner.EnqueuePurge(ctx, urls); err != nil {
			t.Fatalf("首次入队 purge 任务: %v", err)
		}
	}
	kind := replication.CDNPurgeArgs{}.Kind()
	if got := countJobsByKindAndState(t, tenv.Conn, kind, ""); got != 1 {
		t.Fatalf("在途去重后 purge 任务数 = %d, 期望 1", got)
	}

	if err := runner.Start(ctx); err != nil {
		t.Fatalf("启动 Runner: %v", err)
	}
	t.Cleanup(func() {
		if serr := runner.Stop(t.Context()); serr != nil {
			t.Errorf("停止 Runner: %v", serr)
		}
	})

	waitUntil(t, 15*time.Second, "首次 purge 任务完成", func() bool {
		return countJobsByKindAndState(t, tenv.Conn, kind, "completed") == 1
	})
	if got := purger.calls.Load(); got != 1 {
		t.Fatalf("首次完成后 Purge 调用次数 = %d, 期望 1", got)
	}

	if err := runner.EnqueuePurge(ctx, urls); err != nil {
		t.Fatalf("二次入队同 URL purge 任务: %v", err)
	}
	waitUntil(t, 15*time.Second, "二次 purge 任务完成", func() bool {
		return countJobsByKindAndState(t, tenv.Conn, kind, "completed") == 2
	})
	if got := purger.calls.Load(); got != 2 {
		t.Fatalf("二次完成后 Purge 调用次数 = %d, 期望 2", got)
	}
}

// TestQueueStatsPrefersReadConn 验证 QueueStats 在配置 ReadConn 时走只读句柄查询,未配置时回退 Conn。
func TestQueueStatsPrefersReadConn(t *testing.T) {
	ctx := t.Context()

	// 1. ReadConn 为 nil 时回退 Conn。
	fallbackEnv := newEnv(t, false)
	if err := fallbackEnv.runner.EnqueueDelete(ctx, fallbackEnv.backup.ID, "stats_key"); err != nil {
		t.Fatalf("入队任务: %v", err)
	}
	st, err := fallbackEnv.runner.QueueStats(ctx)
	if err != nil {
		t.Fatalf("回退 Conn 查询 QueueStats: %v", err)
	}
	if st.Waiting != 1 || st.Running != 0 {
		t.Fatalf("回退 Conn 统计 = %+v, 期望 Waiting=1 Running=0", st)
	}

	// 2. 配置独立 ReadConn 时查询只读句柄,不触碰写连接 Conn(写连接内任务数为 0)。
	tenv := testenv.New(t)
	readConn, _ := dbtest.New(t)
	if _, err := readConn.ExecContext(ctx, `CREATE TABLE river_job (state TEXT NOT NULL);
INSERT INTO river_job (state) VALUES
('available'), ('scheduled'), ('retryable'), ('running'), ('running'), ('completed');`); err != nil {
		t.Fatalf("准备只读库任务表: %v", err)
	}
	runner, err := replication.NewRunner(replication.RunnerConfig{
		Conn: tenv.Conn, ReadConn: readConn, Queries: tenv.Queries, Manager: tenv.Manager, Logger: tenv.Logger,
	})
	if err != nil {
		t.Fatalf("NewRunner 返回错误: %v", err)
	}
	st, err = runner.QueueStats(ctx)
	if err != nil {
		t.Fatalf("经 ReadConn 查询 QueueStats: %v", err)
	}
	if st.Waiting != 3 || st.Running != 2 {
		t.Fatalf("经 ReadConn 统计 = %+v, 期望 Waiting=3 Running=2", st)
	}
}

// TestKickReconcileLifecycleAndMutex 验证 KickReconcile:未启动时为空操作,启动后异步唤醒对账并互斥串行,
// 生命周期上下文取消后不再启动后台写库。
func TestKickReconcileLifecycleAndMutex(t *testing.T) {
	env := newEnv(t, false)
	ctx := t.Context()
	blobID, key := seedBlob(t, env)

	// 1. Start 之前调用 KickReconcile 为空操作,不入队任何任务。
	env.runner.KickReconcile("backup")
	if got := countJobsByKindAndState(t, env.conn, replication.ReplicateArgs{}.Kind(), ""); got != 0 {
		t.Fatalf("未启动 Runner 时 KickReconcile 不应入队任务, 实际 = %d", got)
	}

	// 2. Start 绑定 runCtx 后,并发触发 KickReconcile 与 Reconcile 互斥收敛并完成副本补齐。
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := env.runner.Start(runCtx); err != nil {
		t.Fatalf("启动 Runner: %v", err)
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			if serr := env.runner.Stop(t.Context()); serr != nil {
				t.Errorf("停止 Runner: %v", serr)
			}
		}
	})

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			env.runner.KickReconcile("backup")
			if rerr := env.runner.Reconcile(runCtx); rerr != nil {
				t.Errorf("并发 Reconcile 返回错误: %v", rerr)
			}
		})
	}
	wg.Wait()
	waitDone(t, env, blobID, env.backup.ID)
	if _, err := env.backup.Driver.Stat(ctx, key); err != nil {
		t.Fatalf("异步唤醒后备份渠道缺少副本: %v", err)
	}

	// 3. 停机取消 runCtx 并停止 Runner 后,新建渠道再调用 KickReconcile 为空操作,不在停机后继续写库。
	cancel()
	if err := env.runner.Stop(ctx); err != nil {
		t.Fatalf("停止 Runner: %v", err)
	}
	stopped = true

	if _, err := env.mgr.Create(ctx, channel.CreateParams{
		Name: "after-stop", Driver: "local", Config: map[string]string{"path": t.TempDir()}, Priority: 50,
	}); err != nil {
		t.Fatalf("创建停机后渠道: %v", err)
	}
	before := countJobsByKindAndState(t, env.conn, replication.ReplicateArgs{}.Kind(), "")
	env.runner.KickReconcile("after-stop")
	time.Sleep(100 * time.Millisecond)
	if after := countJobsByKindAndState(t, env.conn, replication.ReplicateArgs{}.Kind(), ""); after != before {
		t.Fatalf("runCtx 取消后 KickReconcile 仍写入了任务: before=%d after=%d", before, after)
	}
}
