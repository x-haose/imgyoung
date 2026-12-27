package dedup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/x-haose/imgyoung/internal/infra/db/sqlc"
	"github.com/x-haose/imgyoung/internal/infra/imaging"
)

// 相似裁决哨兵错误,调用方据此映射 HTTP 状态码。
var (
	ErrCandidateNotFound = errors.New("dedup: 候选不存在或已裁决")
	ErrCandidateStale    = errors.New("dedup: 候选涉及的物理图已不存在")
	ErrBadKeeper         = errors.New("dedup: 保留对象必须是候选对中的一方")
)

// candidateInsertBatch 相似扫描单次写事务批量落库的候选对上限。
const candidateInsertBatch = 500

// ScanSimilarOnce 增量扫描 pHash 相似对,命中分批落候选表;返回本轮实际写入的候选数。
// @Description: 每轮读全量在册 pHash(已排除待删),只把上轮水位之后的新 blob 与
// 其余全部比较——自部署量级内存暴力比对毫秒级完成,无需索引结构。距离 0 也入候选:
// pHash 相同不代表字节相同,自动合并仅限精确重复,其余一律人工裁决。
// 命中的相似对按 candidateInsertBatch 分批在写事务内提交,避免逐条自动提交争抢写连接。
// 进程重启水位归零、全量重扫;已忽略的对经唯一约束吸收,不会重新出现。
// @param ctx 控制超时与取消
// @return 实际写入的候选数
// @return 扫描或写入失败时的错误
func (m *Merger) ScanSimilarOnce(ctx context.Context) (int, error) {
	threshold := m.cfg.Settings().DedupPhashMaxDistance
	if threshold <= 0 {
		return 0, nil
	}
	rows, err := m.cfg.Queries.ListBlobPhashes(ctx, 0)
	if err != nil {
		return 0, fmt.Errorf("读取 pHash 全量: %w", err)
	}
	m.mu.Lock()
	watermark := m.lastScanned
	m.mu.Unlock()

	created, err := m.scanAndStoreCandidates(ctx, rows, watermark, threshold)
	if err != nil {
		return created, err
	}
	if len(rows) > 0 {
		m.mu.Lock()
		m.lastScanned = rows[len(rows)-1].ID
		m.mu.Unlock()
	}
	if created > 0 {
		m.cfg.Logger.Info("发现相似候选", "count", created)
	}
	return created, nil
}

// scanAndStoreCandidates 比对水位之后的新物理图并按批写入相似候选表。
// @param ctx 控制超时与取消
// @param rows 按主键升序排列的物理图 pHash 列表
// @param watermark 上轮已扫描的最大物理图主键
// @param threshold 允许的最大汉明距离
// @return 实际写入的候选数
// @return 写入失败时的错误
func (m *Merger) scanAndStoreCandidates(ctx context.Context, rows []sqlc.ListBlobPhashesRow,
	watermark int64, threshold int) (int, error) {
	batch := make([]sqlc.CreateDedupCandidateParams, 0, candidateInsertBatch)
	created := 0
	for i, blob := range rows {
		if blob.ID <= watermark {
			continue
		}
		batch = appendSimilarPairs(batch, rows, i, threshold)
		for len(batch) >= candidateInsertBatch {
			n, err := m.insertCandidateBatch(ctx, batch[:candidateInsertBatch])
			created += n
			if err != nil {
				return created, err
			}
			batch = append(batch[:0], batch[candidateInsertBatch:]...)
		}
	}
	n, err := m.insertCandidateBatch(ctx, batch)
	return created + n, err
}

// appendSimilarPairs 将 rows[idx] 与其前方全部物理图比对,汉明距离不超过 threshold 的追加到 dst。
// @param dst 待追加的候选参数切片
// @param rows 按主键升序排列的物理图 pHash 列表
// @param idx 当前待比较的新物理图下标
// @param threshold 允许的最大汉明距离
// @return 追加后的候选参数切片
func appendSimilarPairs(dst []sqlc.CreateDedupCandidateParams, rows []sqlc.ListBlobPhashesRow,
	idx, threshold int) []sqlc.CreateDedupCandidateParams {
	blob := rows[idx]
	for j := range idx {
		dist := imaging.PHashDistance(blob.Phash, rows[j].Phash)
		if dist <= threshold {
			dst = append(dst, sqlc.CreateDedupCandidateParams{
				BlobA: rows[j].ID, BlobB: blob.ID, Distance: int64(dist),
			})
		}
	}
	return dst
}

// insertCandidateBatch 在单个写事务内批量写入相似候选;空批为空操作。
// @Description: CreateDedupCandidate 使用 INSERT OR IGNORE 吸收重扫已存在的对(含已忽略),按实际插入行数计数。
// @param ctx 控制超时与取消
// @param pairs 待写入的候选对切片
// @return 实际插入的候选行数
// @return 事务开启、写入或提交失败时的错误
func (m *Merger) insertCandidateBatch(ctx context.Context, pairs []sqlc.CreateDedupCandidateParams) (int, error) {
	if len(pairs) == 0 {
		return 0, nil
	}
	tx, err := m.cfg.Conn.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("开启相似候选写入事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := m.cfg.Queries.WithTx(tx)
	inserted := 0
	for _, p := range pairs {
		n, err := q.CreateDedupCandidate(ctx, p)
		if err != nil {
			return 0, fmt.Errorf("写入相似候选: %w", err)
		}
		inserted += int(n)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交相似候选写入事务: %w", err)
	}
	return inserted, nil
}

// MergeCandidate 按人工裁决合并一个相似候选:保留 keep,另一方并入后打物理删标记。
// @Description: 与精确合并同一事务语义(改指向 + 并计数 + 标记待删);
// 完成后删除涉及被并 blob 的全部候选行——候选是工作队列,历史在 audit_log。
// 候选任一方已进入删除流程时拒绝,由调用方引导刷新列表。
// @param ctx 控制超时与取消
// @param candidateID 候选行 id
// @param keepBlobID 保留的物理图 id,必须是候选对中的一方
// @return ErrCandidateNotFound / ErrBadKeeper / ErrCandidateStale 或基础设施错误
func (m *Merger) MergeCandidate(ctx context.Context, candidateID, keepBlobID int64) error {
	cand, err := m.cfg.Queries.GetDedupCandidate(ctx, candidateID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrCandidateNotFound
	case err != nil:
		return fmt.Errorf("查询候选: %w", err)
	}
	if cand.Status != "pending" {
		return ErrCandidateNotFound
	}
	loserID, err := loserOf(cand, keepBlobID)
	if err != nil {
		return err
	}
	if _, err := m.aliveBlob(ctx, loserID); err != nil {
		return err
	}
	if err := m.mergeInto(ctx, keepBlobID, loserID); err != nil {
		return err
	}
	m.cfg.Logger.Info("相似候选已合并", "candidate", candidateID, "keep", keepBlobID, "merged", loserID)
	return nil
}

// loserOf 返回候选对中被并入的一方。
// @param cand 候选行
// @param keepBlobID 保留的物理图 id
// @return 被并入的物理图 id
// @return keepBlobID 不属于该对时为 ErrBadKeeper
func loserOf(cand sqlc.DedupCandidate, keepBlobID int64) (int64, error) {
	switch keepBlobID {
	case cand.BlobA:
		return cand.BlobB, nil
	case cand.BlobB:
		return cand.BlobA, nil
	default:
		return 0, ErrBadKeeper
	}
}

// mergeInto 单事务内把 loser 并入 keep:复查保留对象存活、改指向、并计数、标记待删、清理候选。
// @Description: 事务内复查保留对象存活:裁决与合并之间它自身引用可能全到期被减到 0 并标记物理删,
// 此时并入会把引用改指向一个待删 blob;已入删除流程即视为候选失效,交前端刷新。
// 并入实际改指向的引用数,而非事务外快照——期间被并对象的引用可能已被到期回收,
// 用快照会多计致保留对象引用计数永不归零(存储泄漏)。
// @param ctx 控制超时与取消
// @param keepBlobID 保留的物理图 id
// @param loserID 被并入的物理图 id
// @return ErrCandidateStale 或基础设施错误
func (m *Merger) mergeInto(ctx context.Context, keepBlobID, loserID int64) error {
	tx, err := m.cfg.Conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开启合并事务: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	q := m.cfg.Queries.WithTx(tx)
	keep, err := q.GetBlob(ctx, keepBlobID)
	if err != nil {
		return fmt.Errorf("复查保留对象: %w", err)
	}
	if keep.PendingDelete != 0 {
		return ErrCandidateStale
	}
	moved, err := q.RepointImages(ctx, sqlc.RepointImagesParams{BlobID: keepBlobID, BlobID_2: loserID})
	if err != nil {
		return fmt.Errorf("改指向保留对象: %w", err)
	}
	if err := q.AddBlobRef(ctx, sqlc.AddBlobRefParams{RefCount: moved, ID: keepBlobID}); err != nil {
		return fmt.Errorf("并入引用计数: %w", err)
	}
	grace := time.Duration(m.cfg.Settings().DeleteGraceMinutes) * time.Minute
	deleteAfter := sql.NullString{String: sqlc.TimeText(time.Now().Add(grace)), Valid: true}
	if err := q.MarkBlobMergedAway(ctx, sqlc.MarkBlobMergedAwayParams{
		DeleteAfter: deleteAfter, ID: loserID,
	}); err != nil {
		return fmt.Errorf("标记被并对象待删: %w", err)
	}
	if err := q.DeleteDedupCandidatesByBlob(ctx, sqlc.DeleteDedupCandidatesByBlobParams{
		BlobA: loserID, BlobB: loserID,
	}); err != nil {
		return fmt.Errorf("清理被并对象候选: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交相似合并: %w", err)
	}
	return nil
}

// DismissCandidate 忽略一个相似候选,该对不再提示(行保留,唯一约束吸收重扫)。
// @param ctx 控制超时与取消
// @param candidateID 候选行 id
// @return ErrCandidateNotFound 或基础设施错误
func (m *Merger) DismissCandidate(ctx context.Context, candidateID int64) error {
	n, err := m.cfg.Queries.SetDedupCandidateStatus(ctx, sqlc.SetDedupCandidateStatusParams{
		Status: "dismissed", ID: candidateID,
	})
	if err != nil {
		return fmt.Errorf("忽略候选: %w", err)
	}
	if n == 0 {
		return ErrCandidateNotFound
	}
	return nil
}

// aliveBlob 读取仍在服务中的物理图;已进入删除流程视为候选失效。
// @param ctx 控制超时与取消
// @param blobID 物理图 id
// @return 物理图行
// @return ErrCandidateStale 或基础设施错误
func (m *Merger) aliveBlob(ctx context.Context, blobID int64) (sqlc.Blob, error) {
	blob, err := m.cfg.Queries.GetBlob(ctx, blobID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return sqlc.Blob{}, ErrCandidateStale
	case err != nil:
		return sqlc.Blob{}, fmt.Errorf("查询物理图: %w", err)
	}
	if blob.PendingDelete != 0 {
		return sqlc.Blob{}, ErrCandidateStale
	}
	return blob, nil
}
