// Package replication 副本补齐与对账:River 驱动"确保 blob X 在渠道 Y 有副本",
// 并含 blob_channels 双向对账 GC。
// 围栏设计:blob_channels 业务表是唯一真相,River 任务只是幂等触发器——
// 任务表损坏或丢失时,Reconcile 可从业务表完整重建队列。
package replication

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riversqlite"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"

	"github.com/x-haose/imgyoung/internal/core/channel"
	"github.com/x-haose/imgyoung/internal/infra/config"
	"github.com/x-haose/imgyoung/internal/infra/db/sqlc"
	"github.com/x-haose/imgyoung/store/driver"
)

// reconcileBatch 恢复扫描的分页大小(循环取批直到取尽)。
const reconcileBatch = 1000

// ReconcileInterval 定期对账间隔:重置已恢复渠道的 failed 副本并捞回悬空行。
// 导出供配置可见性切面展示当前生效参数。
const ReconcileInterval = 10 * time.Minute

// replicateQueueWorkers 默认队列的并发 worker 数:上传时的补齐、删除、排空与 CDN 缓存清理共用。
const replicateQueueWorkers = 4

// backfillQueue 补课队列:新建渠道的存量补齐与对账重新排队的补齐走这里,与默认队列的 worker 隔离。
// 迁移期间大批补课既不会占住默认队列的 worker 让新上传的补齐、删除和排空等待,也不会反过来被它们饿死。
// 补课带宽限制(replicate_limit_mbps)只作用于这个队列。
const backfillQueue = "backfill"

// backfillQueueWorkers 补课队列的并发 worker 数。
const backfillQueueWorkers = 3

// replicateJobTimeout 单个补齐任务的执行超时(慢渠道不允许无限占用 worker)。
const replicateJobTimeout = 15 * time.Minute

// ReplicateArgs 补齐一份副本的任务参数。
type ReplicateArgs struct {
	BlobID    int64 `json:"blob_id"`    // 物理图主键
	ChannelID int64 `json:"channel_id"` // 目标渠道主键
}

// Kind 任务类型标识(River 要求)。
func (ReplicateArgs) Kind() string { return "replicate_blob" }

// InsertOpts 按参数去重:同一(blob, channel)在途时不重复入队。
// @Description: 完成态不参与去重——副本做完后对象可能再次丢失(幻影),对账复位后须能立即再入队;
// 把完成态算作重复,则完成态任务被 River 清理前(默认 24 小时)同一键都插不进新任务。
func (ReplicateArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: inFlightStates()}}
}

// inFlightStates 入队去重只看尚未结束的任务状态;可用、待定、运行中、已排程四态是 River 要求必含的。
// @return 参与去重的状态集
func inFlightStates() []rivertype.JobState {
	return []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable,
		rivertype.JobStateRunning, rivertype.JobStateScheduled,
	}
}

// DeleteObjectArgs 删除某渠道内一个对象的任务参数(三段式删除的级联执行)。
type DeleteObjectArgs struct {
	ChannelID  int64  `json:"channel_id"`  // 目标渠道主键
	StorageKey string `json:"storage_key"` // 待删对象键
}

// Kind 任务类型标识(River 要求)。
func (DeleteObjectArgs) Kind() string { return "delete_object" }

// InsertOpts 按参数去重:同一(渠道, key)在途时不重复入队;完成态不参与去重,避免快照恢复或记录找回后再次删除同对象被跳过。
// @return River 入队选项
func (DeleteObjectArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: inFlightStates()}}
}

// RunnerConfig Runner 的全部依赖。
type RunnerConfig struct {
	Conn     *sql.DB                // 数据库连接(River 复用同一 SQLite)
	ReadConn *sql.DB                // 数据库只读句柄,统计队列深度用;nil 时回退 Conn
	Queries  *sqlc.Queries          // sqlc 查询集
	Manager  *channel.Manager       // 渠道管理器(取源/目标驱动)
	Purger   ObjectPurger           // CDN 缓存清理执行器;nil 表示 purge 未启用,EnqueuePurge 为空操作
	Settings func() config.Settings // 运营配置快照读取口,取补齐带宽上限(逐次取值,热生效)
	Metrics  PutMetrics             // 指标记录口;可为 nil(不记指标)
	Logger   *slog.Logger           // 结构化日志
}

// PutMetrics 向渠道写对象的指标记录口(由 observability.Metrics 实现)。
type PutMetrics interface {
	// RecordChannelPut 记录一次向渠道写对象的成败。
	RecordChannelPut(name string, ok bool)
}

// QueueStats 任务队列的深度:等待执行与正在执行的任务数。
type QueueStats struct {
	Waiting int64 // 可认领、已排程与待重试的任务数
	Running int64 // 正在执行的任务数
}

// Runner 补齐子系统:封装 River client 的生命周期与入队/恢复扫描。
type Runner struct {
	cfg         RunnerConfig           // 依赖
	client      *river.Client[*sql.Tx] // River 客户端
	bw          *bandwidth             // 补齐写入的全局带宽限制
	reconcileMu sync.Mutex             // 串行化 Reconcile,避免周期对账与异步唤醒并发双扫争抢写连接
	mu          sync.Mutex             // 保护 runCtx、runCancel 与 stopped,并与 bgWG.Add 同步
	runCtx      context.Context        // Start 派生的生命周期上下文;Stop 或父上下文取消时收敛
	runCancel   context.CancelFunc     // 取消 runCtx 的句柄,由 Stop 调用
	stopped     bool                   // Stop 已开始,拒绝再派生后台任务
	bgWG        sync.WaitGroup         // 追踪 Recover 周期循环与 KickReconcile 后台对账,Stop 等待归零
}

// NewRunner 创建 Runner:执行 River 自身迁移并注册 worker。
// @param cfg 依赖,字段均必填
// @return 就绪的 Runner(尚未启动)
// @return 迁移或客户端初始化失败时的错误
func NewRunner(cfg RunnerConfig) (*Runner, error) {
	riverDriver := riversqlite.New(cfg.Conn)
	migrator, err := rivermigrate.New(riverDriver, nil)
	if err != nil {
		return nil, fmt.Errorf("初始化 River 迁移器: %w", err)
	}
	if _, err := migrator.Migrate(context.Background(), rivermigrate.DirectionUp, nil); err != nil {
		return nil, fmt.Errorf("执行 River 迁移: %w", err)
	}

	workers := river.NewWorkers()
	bw := newBandwidth()
	river.AddWorker(workers, &replicateWorker{cfg: cfg, bw: bw})
	river.AddWorker(workers, &deleteObjectWorker{cfg: cfg})
	river.AddWorker(workers, &drainChannelWorker{cfg: cfg})
	// 无条件注册:purge 配置关停后,历史遗留的 cdn_purge 任务仍能被认领并
	// 安静消化(Work 内空操作成功),不产生 unknown kind 噪音。
	river.AddWorker(workers, &cdnPurgeWorker{cfg: cfg})
	client, err := river.NewClient(riverDriver, &river.Config{
		Logger: cfg.Logger,
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: replicateQueueWorkers},
			backfillQueue:      {MaxWorkers: backfillQueueWorkers},
		},
		// 进程被硬杀时在跑的任务停在运行态,River 的救援器按此时限把它们重排;
		// 时限须大于任一 worker 的执行超时,否则仍在跑的任务会被重复执行。
		RescueStuckJobsAfter: replicateJobTimeout + time.Minute,
		Workers:              workers,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化 River 客户端: %w", err)
	}
	return &Runner{cfg: cfg, client: client, bw: bw}, nil
}

// Start 启动 worker 并建立内部生命周期上下文;之后须调用 Recover 完成恢复扫描并开启周期循环。
// @Description: ctx 应为独立于请求信号的生命周期上下文,Stop 或 ctx 取消都会终止后台循环。
// @param ctx 生命周期上下文
// @return River 客户端启动失败时的错误
func (r *Runner) Start(ctx context.Context) error {
	if err := r.client.Start(ctx); err != nil {
		return fmt.Errorf("启动 River 客户端: %w", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.runCtx = runCtx
	r.runCancel = cancel
	r.stopped = false
	r.mu.Unlock()
	return nil
}

// spawnBackground 在运行期内登记并派生后台任务,保证与 Stop 互斥且纳入退出等待。
// @param fn 后台回调,接收内部生命周期上下文
func (r *Runner) spawnBackground(fn func(context.Context)) {
	r.mu.Lock()
	if r.stopped || r.runCtx == nil || r.runCtx.Err() != nil {
		r.mu.Unlock()
		return
	}
	ctx := r.runCtx
	r.bgWG.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.bgWG.Done()
		fn(ctx)
	}()
}

// KickReconcile 在后台异步触发一次对账扫描,消化新建渠道播种的待补副本行。
// @Description: Runner 尚未启动、已进入 Stop 或生命周期上下文已取消时为空操作;后台任务受 Stop 等待收敛,
// 不在关库与关驱动后继续访问资源;唤醒失败仅记告警,未入队副本由定期对账兜底。
// @param channelName 触发唤醒的渠道名,仅用于告警日志
func (r *Runner) KickReconcile(channelName string) {
	r.spawnBackground(func(ctx context.Context) {
		if err := r.Reconcile(ctx); err != nil && !errors.Is(err, context.Canceled) {
			r.cfg.Logger.Warn("新渠道补齐唤醒未完成,由定期对账兜底", "channel", channelName, "err", err)
		}
	})
}

// Recover 执行一次恢复扫描,成功后开启定期对账与 GC 循环。
// @Description: 恢复扫描的耗时随待补副本数增长(数十万条时可达数十秒),与 Start 分开,调用方可以先宣告就绪。
// @param ctx 生命周期上下文,与 Start 相同
// @return 恢复扫描失败时的错误;此时不开启周期循环
func (r *Runner) Recover(ctx context.Context) error {
	if err := r.Reconcile(ctx); err != nil {
		return err
	}
	r.spawnBackground(r.runPeriodic)
	return nil
}

// runPeriodic 按各自周期执行对账与 GC,直到 ctx 取消;单轮失败只告警,下一轮照常执行。
// @param ctx 生命周期上下文
func (r *Runner) runPeriodic(ctx context.Context) {
	reconcileTicker := time.NewTicker(ReconcileInterval)
	defer reconcileTicker.Stop()
	gcTicker := time.NewTicker(gcInterval)
	defer gcTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-reconcileTicker.C:
			if err := r.Reconcile(ctx); err != nil && !errors.Is(err, context.Canceled) {
				r.cfg.Logger.Warn("定期对账未完成", "err", err)
			}
		case <-gcTicker.C:
			if _, err := r.RunGC(ctx); err != nil && !errors.Is(err, context.Canceled) {
				r.cfg.Logger.Warn("对账 GC 未完成", "err", err)
			}
		}
	}
}

// Stop 优雅停止 worker 与全部后台对账循环(等待进行中的任务退出)。
// @param ctx 停机超时控制
// @return 停止或等待超时失败时的错误
func (r *Runner) Stop(ctx context.Context) error {
	r.mu.Lock()
	r.stopped = true
	cancel := r.runCancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	var stopErr error
	if err := r.client.Stop(ctx); err != nil && !errors.Is(err, context.Canceled) {
		stopErr = fmt.Errorf("停止 River 客户端: %w", err)
	}
	done := make(chan struct{})
	go func() {
		r.bgWG.Wait()
		close(done)
	}()
	waitCtx := ctx
	if waitCtx.Err() != nil {
		var waitCancel context.CancelFunc
		waitCtx, waitCancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer waitCancel()
	}
	select {
	case <-done:
		return stopErr
	case <-waitCtx.Done():
		if stopErr != nil {
			return stopErr
		}
		return fmt.Errorf("等待补齐后台循环退出: %w", waitCtx.Err())
	}
}

// EnqueueReplication 为若干目标渠道入队补齐任务(按参数去重,幂等)。
// @param blobID 物理图主键
// @param channelIDs 目标渠道列表
// @return 入队失败时的错误(调用方可仅告警——pending 行会被恢复扫描兜底)
func (r *Runner) EnqueueReplication(ctx context.Context, blobID int64, channelIDs []int64) error {
	var errs []error
	for _, chID := range channelIDs {
		if _, err := r.client.Insert(ctx, ReplicateArgs{BlobID: blobID, ChannelID: chID}, nil); err != nil {
			errs = append(errs, fmt.Errorf("渠道 %d: %w", chID, err))
		}
	}
	return errors.Join(errs...)
}

// EnqueueBackfill 为一个渠道上指定的副本入队补课任务,每 reconcileBatch 个一次批量入队;入队按参数去重,已在队列里的跳过。
// @Description: 供"立即重试失败的副本"在把它们改回待补之后调用,只处理传入的这些副本,不扫描整个渠道也不触发全量对账。
// @param channelID 目标渠道主键
// @param blobIDs 要入队的物理图主键
// @return 入队失败时的错误;已入队的保留,其余留待周期对账
func (r *Runner) EnqueueBackfill(ctx context.Context, channelID int64, blobIDs []int64) error {
	for lo := 0; lo < len(blobIDs); lo += reconcileBatch {
		page := blobIDs[lo:min(lo+reconcileBatch, len(blobIDs))]
		params := make([]river.InsertManyParams, len(page))
		for i, blobID := range page {
			params[i] = river.InsertManyParams{
				Args:       ReplicateArgs{BlobID: blobID, ChannelID: channelID},
				InsertOpts: &river.InsertOpts{Queue: backfillQueue},
			}
		}
		if _, err := r.client.InsertMany(ctx, params); err != nil {
			return fmt.Errorf("批量入队渠道 %d 的补齐任务: %w", channelID, err)
		}
	}
	return nil
}

// EnqueueDelete 入队一个渠道对象删除任务(幂等,按参数去重)。
// @param channelID 目标渠道主键
// @param storageKey 待删对象键
// @return 入队失败时的错误(失败即对象暂留,由对账 GC 作为孤儿兜底回收)
func (r *Runner) EnqueueDelete(ctx context.Context, channelID int64, storageKey string) error {
	if _, err := r.client.Insert(ctx, DeleteObjectArgs{ChannelID: channelID, StorageKey: storageKey}, nil); err != nil {
		return fmt.Errorf("入队删除任务(渠道 %d, key %q): %w", channelID, storageKey, err)
	}
	return nil
}

// Reconcile 对账兜底:为清理中渠道补入排空任务,补种缺失的副本行,重置已恢复渠道的 failed 副本,
// 再分页扫描全部未完成副本重新入队(启动恢复、定期对账与异步唤醒共用;内部互斥串行,入队按参数去重)。
// @param ctx 控制超时与取消
// @return 任一步失败时的错误
func (r *Runner) Reconcile(ctx context.Context) error {
	r.reconcileMu.Lock()
	defer r.reconcileMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.requeueDrains(ctx); err != nil {
		return err
	}
	if err := r.seedMissingRows(ctx); err != nil {
		return err
	}
	if err := r.resetFailedReplicas(ctx); err != nil {
		return err
	}
	return r.requeuePending(ctx)
}

// requeueDrains 为每个清理中渠道补入排空任务。
// @Description: 清理中由业务表标记驱动:打标记后入队失败或进程崩溃,排空任务在这里补上。
// @return 入队失败时的错误
func (r *Runner) requeueDrains(ctx context.Context) error {
	for _, h := range r.cfg.Manager.Draining() {
		if err := r.EnqueueChannelDrain(ctx, h.ID); err != nil {
			return err
		}
	}
	return nil
}

// seedMissingRows 为每个渠道补种缺失的副本行。
// @Description: 上传以开始时的渠道快照落副本行,与渠道创建并发时新渠道会漏掉在途 blob 的行;
// 按 NOT EXISTS 周期补齐使缺行自愈,已收敛时近似只读。
// @return 补种失败时的错误
func (r *Runner) seedMissingRows(ctx context.Context) error {
	for _, h := range r.cfg.Manager.All() {
		if _, err := r.cfg.Queries.SeedBlobChannelsForChannel(ctx, h.ID); err != nil {
			return fmt.Errorf("补种渠道 %q 缺失副本行: %w", h.Name, err)
		}
	}
	return nil
}

// resetFailedReplicas 把健康渠道上的 failed 副本复位为 pending。
// @Description: failed 不是永久终态,渠道恢复健康后它的失败副本应得到重来的机会。
// @return 复位失败时的错误
func (r *Runner) resetFailedReplicas(ctx context.Context) error {
	for _, h := range r.cfg.Manager.Healthy() {
		if err := r.cfg.Queries.ResetFailedBlobChannels(ctx, h.ID); err != nil {
			return fmt.Errorf("重置渠道 %q 的失败副本: %w", h.Name, err)
		}
	}
	return nil
}

// requeuePending 按主键游标分页扫描全部未完成副本,逐页批量入队补齐任务。
// @Description: 扫描期间 worker 会把行改成 done;游标按主键前进,行退出结果集不会让后面的页错位漏行。
// @return 扫描或入队失败时的错误
func (r *Runner) requeuePending(ctx context.Context) error {
	total := 0
	page := sqlc.ListPendingBlobChannelsAfterParams{PageSize: reconcileBatch}
	for {
		rows, err := r.cfg.Queries.ListPendingBlobChannelsAfter(ctx, page)
		if err != nil {
			return fmt.Errorf("扫描未完成副本: %w", err)
		}
		if err := r.insertReplications(ctx, rows); err != nil {
			return err
		}
		total += len(rows)
		if len(rows) < reconcileBatch {
			break
		}
		last := rows[len(rows)-1]
		page.AfterBlobID, page.AfterChannelID = last.BlobID, last.ChannelID
	}
	if total > 0 {
		r.cfg.Logger.Info("对账扫描完成", "requeued", total)
	}
	return nil
}

// insertReplications 把一页未完成副本在一个事务内批量入队补齐任务;空页为空操作。
// @Description: 入队按参数去重,已在队列中的任务被跳过,重复扫描无害。
// @param rows 一页 (blob, channel) 对
// @return 入队失败时的错误
func (r *Runner) insertReplications(ctx context.Context, rows []sqlc.ListPendingBlobChannelsAfterRow) error {
	if len(rows) == 0 {
		return nil
	}
	params := make([]river.InsertManyParams, 0, len(rows))
	for _, row := range rows {
		params = append(params, river.InsertManyParams{
			Args:       ReplicateArgs{BlobID: row.BlobID, ChannelID: row.ChannelID},
			InsertOpts: &river.InsertOpts{Queue: backfillQueue},
		})
	}
	if _, err := r.client.InsertMany(ctx, params); err != nil {
		return fmt.Errorf("批量重建 %d 个补齐任务: %w", len(params), err)
	}
	return nil
}

// replicateWorker 单份副本的复制执行器。
type replicateWorker struct {
	river.WorkerDefaults[ReplicateArgs]
	cfg RunnerConfig // Runner 依赖(共享)
	bw  *bandwidth   // 补齐写入的全局带宽限制
}

// Timeout 单任务执行超时(River 到时中断,防慢渠道占死 worker)。
func (*replicateWorker) Timeout(*river.Job[ReplicateArgs]) time.Duration {
	return replicateJobTimeout
}

// Work 执行一次副本复制:从任一就绪渠道读出,写入目标渠道,状态写回业务表。
// @Description: 幂等——副本已 done 直接返回;目标渠道不存在则取消任务并标记 failed;
// 目标渠道清理中则取消任务;复制失败回退 pending 并交由 River 重试,最后一次尝试失败标记 failed。
// 写入与状态写回在目标渠道的写入租约内:渠道随后被标为清理中时,排空等这次写完再列举,写下的对象不会遗留。
func (w *replicateWorker) Work(ctx context.Context, job *river.Job[ReplicateArgs]) error {
	args := job.Args
	q := w.cfg.Queries

	current, err := q.GetBlobChannel(ctx, sqlc.GetBlobChannelParams{BlobID: args.BlobID, ChannelID: args.ChannelID})
	if errors.Is(err, sql.ErrNoRows) {
		// 副本记录已不存在(渠道被删),任务作废。
		return river.JobCancel(fmt.Errorf("副本记录不存在: blob %d → 渠道 %d", args.BlobID, args.ChannelID))
	}
	if err != nil {
		return fmt.Errorf("读取副本状态: %w", err)
	}
	if current.State == channel.StateDone {
		return nil
	}

	target, ok := w.cfg.Manager.Get(args.ChannelID)
	if !ok {
		w.markState(ctx, args, channel.StateFailed, &channel.Failure{Reason: channel.ReasonChannelUnavailable}, 0)
		return river.JobCancel(fmt.Errorf("目标渠道 %d 未装载", args.ChannelID))
	}
	release, inService := w.cfg.Manager.HoldWrites(target.ID)
	if !inService {
		// 渠道正在清理:往上面补副本只是给排空任务添活,副本行由它一并删除。
		return river.JobCancel(fmt.Errorf("目标渠道 %q 正在清理中", target.Name))
	}
	defer release()
	blob, err := q.GetBlob(ctx, args.BlobID)
	if err != nil {
		return fmt.Errorf("读取 blob %d: %w", args.BlobID, err)
	}

	w.markState(ctx, args, channel.StateUploading, nil, 1)
	if failedOn, err := w.copyBlob(ctx, blob, target, job.Queue); err != nil {
		f := channel.Failure{Reason: channel.ReasonNoSource}
		if !errors.Is(err, errNoSource) {
			f = w.cfg.Manager.ExplainFor(failedOn, err)
		}
		state := channel.StatePending
		if job.Attempt >= job.MaxAttempts {
			state = channel.StateFailed
		}
		w.markState(ctx, args, state, &f, 0)
		return fmt.Errorf("复制 blob %d → 渠道 %q: %w", args.BlobID, target.Name, err)
	}
	w.markState(ctx, args, channel.StateDone, nil, 0)
	w.cfg.Logger.Info("副本补齐完成", "blob", args.BlobID, "channel", target.Name)
	return nil
}

// streamFor 决定复制时读取源对象所用的流:补课队列的任务按补齐带宽上限限速,其他队列(上传时的补齐)原样读取。
// @param r 源对象的读取流
// @param queue 任务所在的队列
// @return 读取流
func (w *replicateWorker) streamFor(ctx context.Context, r io.Reader, queue string) io.Reader {
	if queue != backfillQueue {
		return r
	}
	return w.bw.wrap(ctx, r, w.limitBytes)
}

// limitBytes 当前的补齐带宽上限(字节/秒);没有配置读取口时不限。
// @return 字节/秒,0 表示不限
func (w *replicateWorker) limitBytes() int64 {
	if w.cfg.Settings == nil {
		return 0
	}
	return w.cfg.Settings().ReplicateLimitBytes()
}

// errNoSource 没有可读的源副本:除目标外没有健康且副本就绪的渠道。
var errNoSource = errors.New("无可用源副本")

// copyBlob 从优先级最高的就绪源渠道流式复制到目标渠道;源读不出或目标写失败时换下一个源。
// @param blob 物理图记录
// @param target 目标渠道
// @param queue 任务所在的队列,决定是否按补齐带宽上限限速
// @return failedOn 最后一次失败发生在哪个渠道(源读取失败为源渠道,写入失败为目标渠道);成功或无可用源时无意义
// @return err 无可用源(errNoSource)或最后一次读写失败时的错误
func (w *replicateWorker) copyBlob(ctx context.Context, blob sqlc.Blob, target channel.Handle,
	queue string) (failedOn int64, err error) {
	sources, err := w.cfg.Manager.CandidatesForBlob(ctx, blob.ID)
	if err != nil {
		return 0, err
	}
	err = errNoSource
	for _, src := range sources {
		if src.ID == target.ID {
			continue
		}
		rc, oerr := src.Driver.Open(ctx, blob.StorageKey)
		if oerr != nil {
			failedOn, err = src.ID, oerr
			continue
		}
		err = target.Driver.Put(ctx, blob.StorageKey, w.streamFor(ctx, rc, queue), blob.Size)
		if cerr := rc.Close(); cerr != nil && err == nil {
			err = cerr
		}
		if w.cfg.Metrics != nil {
			w.cfg.Metrics.RecordChannelPut(target.Name, err == nil)
		}
		if err == nil {
			return 0, nil
		}
		failedOn = target.ID
	}
	return failedOn, err
}

// markState 写回副本状态,失败仅告警(业务表兜底,不阻断任务流转)。
// @Description: 写回脱离任务的取消:任务超时被 River 取消后,失败结论照样要落库,副本才会转 failed、告警才可见。
// @param state 副本状态
// @param f 失败结论;nil 表示清空失败原因
// @param attemptsDelta 尝试计数增量(仅置 uploading 时为 1,保证计数=实际尝试次数)
func (w *replicateWorker) markState(ctx context.Context, args ReplicateArgs, state string, f *channel.Failure,
	attemptsDelta int64) {
	var reason, detail string
	if f != nil {
		reason, detail = string(f.Reason), f.Detail
	}
	if err := w.cfg.Queries.MarkBlobChannel(context.WithoutCancel(ctx), sqlc.MarkBlobChannelParams{
		State: state, LastErrorReason: reason, LastError: detail, Attempts: attemptsDelta,
		BlobID: args.BlobID, ChannelID: args.ChannelID,
	}); err != nil {
		w.cfg.Logger.Error("写回副本状态失败", "blob", args.BlobID, "channel", args.ChannelID, "err", err)
	}
}

// deleteObjectWorker 渠道对象删除执行器(三段式删除的物理级联)。
type deleteObjectWorker struct {
	river.WorkerDefaults[DeleteObjectArgs]
	cfg RunnerConfig // Runner 依赖(共享)
}

// Timeout 单任务执行超时。
func (*deleteObjectWorker) Timeout(*river.Job[DeleteObjectArgs]) time.Duration {
	return replicateJobTimeout
}

// Work 从目标渠道删除一个对象。
// @Description: 幂等——对象已不存在(ErrNotFound)视为删除成功;渠道已被删则任务作废
// (对象随渠道消失或成孤儿由对账 GC 兜底)。其余错误交 River 重试,永久失败后对象
// 成为孤儿,由对账 GC 最终回收。
func (w *deleteObjectWorker) Work(ctx context.Context, job *river.Job[DeleteObjectArgs]) error {
	args := job.Args
	h, ok := w.cfg.Manager.Get(args.ChannelID)
	if !ok {
		return river.JobCancel(fmt.Errorf("目标渠道 %d 不存在", args.ChannelID))
	}
	if err := h.Driver.Delete(ctx, args.StorageKey); err != nil && !errors.Is(err, driver.ErrNotFound) {
		return fmt.Errorf("删除渠道 %q 对象 %q: %w", h.Name, args.StorageKey, err)
	}
	w.cfg.Logger.Info("渠道对象已删除", "channel", h.Name, "key", args.StorageKey)
	return nil
}

// QueueStats 统计任务队列深度,供指标在 scrape 时读取。
// @Description: 直接查 River 的任务表:状态列是 River 的公开契约,本项目不另记一份队列状态;
// 优先经只读句柄查询,避免指标抓取阻塞在唯一写连接上。
// @param ctx 控制超时与取消
// @return 队列深度
// @return 查询失败时的错误
func (r *Runner) QueueStats(ctx context.Context) (QueueStats, error) {
	conn := r.cfg.ReadConn
	if conn == nil {
		conn = r.cfg.Conn
	}
	var st QueueStats
	err := conn.QueryRowContext(ctx, `
SELECT CAST(COALESCE(SUM(CASE WHEN state IN ('available', 'scheduled', 'retryable') THEN 1 ELSE 0 END), 0) AS INTEGER),
       CAST(COALESCE(SUM(CASE WHEN state = 'running' THEN 1 ELSE 0 END), 0) AS INTEGER)
FROM river_job`).Scan(&st.Waiting, &st.Running)
	if err != nil {
		return QueueStats{}, fmt.Errorf("统计任务队列深度: %w", err)
	}
	return st, nil
}
