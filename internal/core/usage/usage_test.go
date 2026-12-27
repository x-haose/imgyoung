package usage_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/x-haose/imgyoung/internal/core/usage"
	"github.com/x-haose/imgyoung/internal/infra/db/dbtest"
	"github.com/x-haose/imgyoung/internal/infra/db/sqlc"
	"github.com/x-haose/imgyoung/internal/infra/observability"
)

// TestReportOnceSumsDoneReplicas 验证用量上报按已就绪副本的图片大小求和,写入指标集并经 /metrics 暴露。
func TestReportOnceSumsDoneReplicas(t *testing.T) {
	_, q := dbtest.New(t)
	ctx := t.Context()

	// 两个 blob(100 + 250 字节)在内置 local 渠道(id=1)就绪。
	for _, sz := range []int64{100, 250} {
		blobID, err := q.CreateBlob(ctx, sqlc.CreateBlobParams{
			Sha256: "h", Phash: 1, StorageKey: "k", Mime: "image/png", Size: sz, Width: 1, Height: 1,
		})
		if err != nil {
			t.Fatalf("建 blob: %v", err)
		}
		if err := q.UpsertBlobChannel(ctx, sqlc.UpsertBlobChannelParams{
			BlobID: blobID, ChannelID: 1, State: "done",
		}); err != nil {
			t.Fatalf("建副本: %v", err)
		}
	}

	metrics := observability.New()
	r := usage.New(usage.Config{
		Queries: q, Gauge: metrics, QuotaBytes: func() int64 { return 0 }, Logger: slog.New(slog.DiscardHandler),
	})
	if err := r.ReportOnce(ctx); err != nil {
		t.Fatalf("ReportOnce 返回错误: %v", err)
	}

	rec := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	const want = `imgyoung_channel_storage_bytes{channel="local"} 350`
	if body := rec.Body.String(); !strings.Contains(body, want) {
		t.Fatalf("/metrics 未见 %s:\n%s", want, body)
	}
}

// scrapeMetrics 抓取一次 /metrics 文本输出。
// @param t 测试上下文
// @param metrics 指标集
// @return 暴露的指标正文
func scrapeMetrics(t *testing.T, metrics *observability.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

// TestReportOnceDropsRenamedAndDeletedChannels 验证渠道改名或删除后,下一轮上报清除已不在册渠道名的指标序列。
func TestReportOnceDropsRenamedAndDeletedChannels(t *testing.T) {
	conn, q := dbtest.New(t)
	ctx := t.Context()

	chID, err := q.CreateChannel(ctx, sqlc.CreateChannelParams{
		Name: "old-backup", Driver: "local", Priority: 100,
	})
	if err != nil {
		t.Fatalf("建渠道: %v", err)
	}
	blobID, err := q.CreateBlob(ctx, sqlc.CreateBlobParams{
		Sha256: "h1", Phash: 1, StorageKey: "k1", Mime: "image/png", Size: 512, Width: 1, Height: 1,
	})
	if err != nil {
		t.Fatalf("建 blob: %v", err)
	}
	if err := q.UpsertBlobChannel(ctx, sqlc.UpsertBlobChannelParams{
		BlobID: blobID, ChannelID: chID, State: "done",
	}); err != nil {
		t.Fatalf("建副本: %v", err)
	}

	metrics := observability.New()
	r := usage.New(usage.Config{
		Queries: q, Gauge: metrics, QuotaBytes: func() int64 { return 0 }, Logger: slog.New(slog.DiscardHandler),
	})
	if err := r.ReportOnce(ctx); err != nil {
		t.Fatalf("首次 ReportOnce: %v", err)
	}
	const wantOld = `imgyoung_channel_storage_bytes{channel="old-backup"} 512`
	if body := scrapeMetrics(t, metrics); !strings.Contains(body, wantOld) {
		t.Fatalf("首次上报缺少 old-backup 序列:\n%s", body)
	}

	// 渠道改名后上报:新名出现,旧名序列消失。
	if _, err := conn.ExecContext(ctx, "UPDATE channels SET name = 'new-backup' WHERE id = ?", chID); err != nil {
		t.Fatalf("改名渠道: %v", err)
	}
	if err := r.ReportOnce(ctx); err != nil {
		t.Fatalf("改名后 ReportOnce: %v", err)
	}
	body := scrapeMetrics(t, metrics)
	if strings.Contains(body, `channel="old-backup"`) {
		t.Fatalf("改名后仍残留 old-backup 序列:\n%s", body)
	}
	if !strings.Contains(body, `imgyoung_channel_storage_bytes{channel="new-backup"} 512`) {
		t.Fatalf("改名后缺少 new-backup 序列:\n%s", body)
	}

	// 渠道删除后上报:该渠道序列彻底消失,内置 local 序列仍正常暴露。
	if _, err := conn.ExecContext(ctx, "DELETE FROM blob_channels WHERE channel_id = ?", chID); err != nil {
		t.Fatalf("清理渠道副本行: %v", err)
	}
	if err := q.DeleteChannel(ctx, chID); err != nil {
		t.Fatalf("删除渠道: %v", err)
	}
	if err := r.ReportOnce(ctx); err != nil {
		t.Fatalf("删除后 ReportOnce: %v", err)
	}
	body = scrapeMetrics(t, metrics)
	if strings.Contains(body, `channel="new-backup"`) {
		t.Fatalf("删除后仍残留 new-backup 序列:\n%s", body)
	}
	if !strings.Contains(body, `imgyoung_channel_storage_bytes{channel="local"} 0`) {
		t.Fatalf("删除后缺少内置 local 序列:\n%s", body)
	}
}
