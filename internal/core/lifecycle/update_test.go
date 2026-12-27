package lifecycle_test

import (
	"bytes"
	"database/sql"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/x-haose/imgyoung/internal/core/lifecycle"
	"github.com/x-haose/imgyoung/internal/core/tags"
	"github.com/x-haose/imgyoung/internal/core/testenv"
	"github.com/x-haose/imgyoung/internal/infra/db/sqlc"
)

// imageState 读取一条引用的属性与标签,供原子更新与回滚断言。
type imageState struct {
	expireAt      sql.NullString // 到期时刻
	cleanupExempt int            // 清理豁免列值
	private       int            // 私有开关列值
	signEpoch     int            // 签名代次列值
	tags          []string       // 已关联的标签名,按字典序
}

// readImageState 查询一条引用的当前库内状态。
func readImageState(t *testing.T, conn *sql.DB, q *sqlc.Queries, id string) imageState {
	t.Helper()
	var st imageState
	err := conn.QueryRowContext(t.Context(),
		"SELECT expire_at, cleanup_exempt, private, sign_epoch FROM images WHERE id = ?", id,
	).Scan(&st.expireAt, &st.cleanupExempt, &st.private, &st.signEpoch)
	if err != nil {
		t.Fatalf("读取 image %s: %v", id, err)
	}
	names, err := q.ListImageTagNames(t.Context(), id)
	if err != nil {
		t.Fatalf("读取 image %s 标签: %v", id, err)
	}
	st.tags = names
	return st
}

// TestUpdateImageAtomicWithTags 验证单事务同时修改属性与标签:全部合法时一并生效;
// 标签非法或引用已到期时整事务回滚,属性与签名代次均不产生半改残留。
func TestUpdateImageAtomicWithTags(t *testing.T) {
	conn, q := setup(t)
	ctx := t.Context()
	sw := lifecycle.New(lifecycle.Config{
		Conn: conn, Queries: q, Settings: testenv.Settings(nil), Logger: slog.New(slog.DiscardHandler),
	})

	createImage(t, q, "atomicimg1", createBlob(t, q, "k-atomic-1"), sql.NullString{})
	ttl := 2 * time.Hour
	exempt := true
	priv := true
	initialTags := []string{" beta ", "alpha", "beta"}
	if err := sw.UpdateImage(ctx, "atomicimg1", lifecycle.ImagePatch{
		TTL: &ttl, CleanupExempt: &exempt, Private: &priv, Tags: &initialTags,
	}); err != nil {
		t.Fatalf("UpdateImage 正常修改失败: %v", err)
	}
	st := readImageState(t, conn, q, "atomicimg1")
	if !st.expireAt.Valid || st.cleanupExempt != 1 || st.private != 1 || st.signEpoch != 1 {
		t.Fatalf("修改后属性异常: %+v", st)
	}
	if !reflect.DeepEqual(st.tags, []string{"alpha", "beta"}) {
		t.Fatalf("修改后标签 = %v, 期望 [alpha beta]", st.tags)
	}

	// 同请求既切私有开关又传非法标签:标签报错回滚后,private 与 sign_epoch 不得变化。
	pub := false
	badTags := []string{"ok", "bad\x00tag"}
	err := sw.UpdateImage(ctx, "atomicimg1", lifecycle.ImagePatch{
		Private: &pub, Tags: &badTags,
	})
	if !errors.Is(err, tags.ErrInvalidName) {
		t.Fatalf("非法标签 err = %v, 期望 tags.ErrInvalidName", err)
	}
	afterBad := readImageState(t, conn, q, "atomicimg1")
	if afterBad.private != 1 || afterBad.signEpoch != 1 ||
		!reflect.DeepEqual(afterBad.tags, []string{"alpha", "beta"}) {
		t.Fatalf("非法标签未完整回滚: %+v", afterBad)
	}

	// 已到期引用同时修改有效期与标签:有效期拒绝后标签也不得落库。
	createImage(t, q, "expiredimg", createBlob(t, q, "k-atomic-2"), pastExpiry())
	newTags := []string{"should-not-stick"}
	err = sw.UpdateImage(ctx, "expiredimg", lifecycle.ImagePatch{
		TTL: &ttl, Tags: &newTags,
	})
	if !errors.Is(err, lifecycle.ErrImageExpired) {
		t.Fatalf("已到期引用 err = %v, 期望 ErrImageExpired", err)
	}
	if got := readImageState(t, conn, q, "expiredimg").tags; len(got) != 0 {
		t.Fatalf("已到期引用回滚后仍残留标签: %v", got)
	}

	// 仅传标签修改不存在的引用:返回 ErrImageNotFound。
	err = sw.UpdateImage(ctx, "missingimg", lifecycle.ImagePatch{Tags: &newTags})
	if !errors.Is(err, lifecycle.ErrImageNotFound) {
		t.Fatalf("不存在引用 err = %v, 期望 ErrImageNotFound", err)
	}
}

// TestSweepExpiresOrphanTags 验证 SweepOnce 清理无任何图片引用的孤儿标签并记录日志,在用标签保留。
func TestSweepExpiresOrphanTags(t *testing.T) {
	conn, q := setup(t)
	ctx := t.Context()
	var logBuf bytes.Buffer
	sw := lifecycle.New(lifecycle.Config{
		Conn: conn, Queries: q, Settings: testenv.Settings(nil),
		Logger: slog.New(slog.NewTextHandler(&logBuf, nil)),
	})

	createImage(t, q, "tagkeep001", createBlob(t, q, "k-tag-1"), sql.NullString{})
	createImage(t, q, "tagdrop001", createBlob(t, q, "k-tag-2"), sql.NullString{})
	keepTags := []string{"keep"}
	dropTags := []string{"orphan-a", "orphan-b"}
	if err := sw.UpdateImage(ctx, "tagkeep001", lifecycle.ImagePatch{Tags: &keepTags}); err != nil {
		t.Fatalf("挂在用标签: %v", err)
	}
	if err := sw.UpdateImage(ctx, "tagdrop001", lifecycle.ImagePatch{Tags: &dropTags}); err != nil {
		t.Fatalf("挂待孤立标签: %v", err)
	}
	emptyTags := []string{}
	if err := sw.UpdateImage(ctx, "tagdrop001", lifecycle.ImagePatch{Tags: &emptyTags}); err != nil {
		t.Fatalf("清空标签制造孤儿: %v", err)
	}

	if err := sw.SweepOnce(ctx); err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if !strings.Contains(logBuf.String(), "孤儿标签回收") {
		t.Fatalf("回收孤儿标签未输出 Info 日志:\n%s", logBuf.String())
	}

	var names []string
	rows, err := conn.QueryContext(ctx, "SELECT name FROM tags ORDER BY name")
	if err != nil {
		t.Fatalf("查询 tags 表: %v", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if serr := rows.Scan(&name); serr != nil {
			t.Fatalf("扫描标签名: %v", serr)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 tags 表: %v", err)
	}
	if !reflect.DeepEqual(names, []string{"keep"}) {
		t.Fatalf("清理后 tags 表 = %v, 期望仅剩 [keep]", names)
	}
}
