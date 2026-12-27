package upload

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/x-haose/imgyoung/internal/infra/config"
	"github.com/x-haose/imgyoung/internal/infra/db/sqlc"
)

// ExistingUpload 查本用户带同一幂等键的既有上传:键在保留期内且所指的图未到期才算命中;幂等键为空视为未命中。
// @Description: 供需要在处理字节之前就判断命中的入口使用(URL 转存据此在抓取远端之前返回第一次的结果)。
// @param ctx 控制超时与取消
// @param userID 归属用户 id
// @param key 幂等键
// @return 既有引用短 ID
// @return 是否命中
// @return 查询失败时的错误
func (s *Service) ExistingUpload(ctx context.Context, userID, key string) (string, bool, error) {
	return s.imageByIdempotencyKey(ctx, userID, key, idempotencyWindow(s.cfg.Settings()))
}

// idemWindow 判定幂等键是否有效的两个时刻;一次上传的查键与写键共用同一组,两处的判定条件互补。
type idemWindow struct {
	since string // 保留期起点,UTC 时间文本;早于它写下的键已过期,与清理扫描的回收边界一致
	now   string // 判定时刻,UTC 时间文本;键所指的图在此刻或之前到期,键随之失效
}

// idempotencyWindow 按当前时刻与配置的保留期算出幂等键的判定时刻。
// @param set 配置快照
// @return 判定时刻
func idempotencyWindow(set config.Settings) idemWindow {
	now := time.Now()
	return idemWindow{since: sqlc.TimeText(now.Add(-set.IdempotencyKeyTTL())), now: sqlc.TimeText(now)}
}

// imageByIdempotencyKey 查本用户同幂等键的既有上传:键在保留期内且所指的图未到期才算命中;幂等键为空视为未命中。
// @param ctx 控制超时与取消
// @param userID 归属用户 id
// @param key 幂等键
// @param win 判定时刻
// @return 既有引用短 ID
// @return 是否命中
// @return 查询失败时的错误
func (s *Service) imageByIdempotencyKey(ctx context.Context, userID, key string, win idemWindow) (string, bool, error) {
	if key == "" {
		return "", false, nil
	}
	imageID, err := s.cfg.Queries.GetIdempotencyImage(ctx, sqlc.GetIdempotencyImageParams{
		UserID: userID, Key: key, Since: win.since, Now: win.now,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("查询幂等键: %w", err)
	}
	return imageID, true, nil
}

// createIdempotencyKey 记下本次上传的幂等键;幂等键为空时不记。
// @Description: 同键的旧记录已过保留期、或所指的图已到期(清理扫描还没删)时先删掉再写入;删除条件与查键时
// 的命中条件互补,删不掉的同键记录说明另一次并发请求已先落库,插入撞主键失败,由调用方按先落库者返回。
// @param ctx 控制超时与取消
// @param q 事务内查询集
// @param p 落库字段
// @return 写入失败时的错误
func createIdempotencyKey(ctx context.Context, q *sqlc.Queries, p persistParams) error {
	if p.idemKey == "" {
		return nil
	}
	if err := q.ReleaseStaleIdempotencyKey(ctx, sqlc.ReleaseStaleIdempotencyKeyParams{
		UserID: p.userID, Key: p.idemKey, Since: p.idemWin.since, Now: p.idemWin.now,
	}); err != nil {
		return fmt.Errorf("删除失效的同名幂等键: %w", err)
	}
	if err := q.CreateIdempotencyKey(ctx, sqlc.CreateIdempotencyKeyParams{
		UserID: p.userID, Key: p.idemKey, ImageID: p.shortID,
	}); err != nil {
		return fmt.Errorf("写入幂等键: %w", err)
	}
	return nil
}
