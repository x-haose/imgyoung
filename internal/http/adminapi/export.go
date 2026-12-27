package adminapi

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/x-haose/imgyoung/internal/core/audit"
	"github.com/x-haose/imgyoung/internal/core/channel"
	"github.com/x-haose/imgyoung/internal/http/httpx"
	"github.com/x-haose/imgyoung/internal/infra/db/sqlc"
	"github.com/x-haose/imgyoung/internal/infra/errcode"
	"github.com/x-haose/imgyoung/internal/infra/imaging"
)

// exportBufferSize 元数据导出流式写出的缓冲字节数。
const exportBufferSize = 64 << 10

// tokenExportItem 导出的 Token 元数据(无哈希)。
type tokenExportItem struct {
	ID        int64   `json:"id"`         // 记录 id
	UserID    string  `json:"user_id"`    // 归属用户
	Name      string  `json:"name"`       // 用途名
	Prefix    string  `json:"prefix"`     // 明文前缀
	Scopes    string  `json:"scopes"`     // 授权范围
	RevokedAt *string `json:"revoked_at"` // 吊销时刻;null 表示有效
	CreatedAt string  `json:"created_at"` // 签发时刻
}

// imageExportItem 导出的上传引用。
type imageExportItem struct {
	ID                 string   `json:"id"`                    // 引用短 ID
	BlobID             int64    `json:"blob_id"`               // 物理图主键
	UserID             string   `json:"user_id"`               // 归属用户
	TokenID            *int64   `json:"token_id"`              // 来源 Token;null 表示非 Token 途径或 Token 记录已删除
	FileName           string   `json:"file_name"`             // 原始文件名
	ObjectKey          *string  `json:"object_key"`            // S3 客户端自取的对象键;null 表示无别名
	ExpireAt           *string  `json:"expire_at"`             // 到期时刻,UTC 文本;null 表示永久
	TTLSeconds         *int64   `json:"ttl_seconds"`           // 有效时长(秒);null 表示永久
	LastPublicAccessAt *string  `json:"last_public_access_at"` // 最近公开访问,UTC 文本;null 表示从未
	AccessCount        int64    `json:"access_count"`          // 累计公开访问次数
	PendingCleanup     bool     `json:"pending_cleanup"`       // 是否在待清理列表
	CleanupExempt      bool     `json:"cleanup_exempt"`        // 是否清理豁免
	Private            bool     `json:"private"`               // 是否私有图
	Tags               []string `json:"tags"`                  // 标签,按名称排序;没有为空数组
	CreatedAt          string   `json:"created_at"`            // 上传时刻,UTC 文本
}

// blobExportItem 导出的物理图。
type blobExportItem struct {
	ID            int64   `json:"id"`             // 物理图主键
	Sha256        string  `json:"sha256"`         // 内容哈希
	Phash         string  `json:"phash"`          // 64 位感知哈希,16 位十六进制;JSON 数字在 JavaScript 里只有 53 位精度
	StorageKey    string  `json:"storage_key"`    // 各渠道内的对象键
	Mime          string  `json:"mime"`           // 真实 MIME
	Size          int64   `json:"size"`           // 字节数
	Width         int64   `json:"width"`          // 像素宽
	Height        int64   `json:"height"`         // 像素高
	RefCount      int64   `json:"ref_count"`      // 引用计数
	PendingDelete bool    `json:"pending_delete"` // 是否已进入物理删除流程
	DeleteAfter   *string `json:"delete_after"`   // 物理删除不早于该时刻,UTC 文本;null 表示未排程
	CreatedAt     string  `json:"created_at"`     // 入库时刻,UTC 文本
}

// blobChannelExportItem 导出的副本分布行。
type blobChannelExportItem struct {
	BlobID          int64  `json:"blob_id"`           // 物理图主键
	ChannelID       int64  `json:"channel_id"`        // 渠道主键
	State           string `json:"state"`             // 副本状态:pending / uploading / done / failed
	Attempts        int64  `json:"attempts"`          // 累计补齐尝试次数
	LastErrorReason string `json:"last_error_reason"` // 最近一次失败的归类;空表示没有失败
	LastError       string `json:"last_error"`        // 最近一次失败的根因原文;空表示没有失败
	UpdatedAt       string `json:"updated_at"`        // 状态最近更新时刻,UTC 文本
}

// exportPreflight 写响应头前先行读取的小表快照,用于在落头前捕获数据库故障并构建图片标签索引。
type exportPreflight struct {
	users       []sqlc.ListUsersWithUsageRow // 用户与用量行
	channels    []channel.Info               // 渠道脱敏描述
	tokens      []sqlc.ListTokensExportRow   // Token 元数据行
	tagsByImage map[string][]string          // 图片短 ID → 已排序标签名列表
}

// HandleExport 流式导出全部元数据(仅管理员路由),渠道凭证与密码哈希脱敏。
func (h *Handlers) HandleExport(w http.ResponseWriter, r *http.Request) {
	pre, err := h.prepareExport(r.Context())
	if err != nil {
		h.cfg.Logger.Error("导出元数据失败", "err", err)
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="imgyoung-export.json"`)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if err := h.streamExport(r.Context(), w, pre); err != nil {
		h.cfg.Logger.Error("流式写出导出元数据中断", "err", err)
		return
	}
	h.recordAudit(r.Context(), audit.ActionDataExport, "", "")
}

// prepareExport 在落响应头之前读取小体积配置与标签关联表,任一失败即整体返回错误。
// @param ctx 请求上下文
// @return 前置小表快照
// @return 查询失败时的错误
func (h *Handlers) prepareExport(ctx context.Context) (exportPreflight, error) {
	users, err := h.cfg.Queries.ListUsersWithUsage(ctx)
	if err != nil {
		return exportPreflight{}, fmt.Errorf("users: %w", err)
	}
	channels, err := h.cfg.Admin.List(ctx)
	if err != nil {
		return exportPreflight{}, fmt.Errorf("channels: %w", err)
	}
	tokens, err := h.cfg.Queries.ListTokensExport(ctx)
	if err != nil {
		return exportPreflight{}, fmt.Errorf("tokens: %w", err)
	}
	imageTags, err := h.cfg.Queries.ListImageTagsExport(ctx)
	if err != nil {
		return exportPreflight{}, fmt.Errorf("image_tags: %w", err)
	}
	tagsByImage := make(map[string][]string, len(imageTags))
	for _, tr := range imageTags {
		tagsByImage[tr.ImageID] = append(tagsByImage[tr.ImageID], tr.Name)
	}
	return exportPreflight{
		users: users, channels: channels, tokens: tokens, tagsByImage: tagsByImage,
	}, nil
}

// exportStream 按顶层对象字段顺序逐段、逐项流式写出 JSON,避免大表同时驻留内存。
type exportStream struct {
	bw    *bufio.Writer // 带缓冲的输出流
	first bool          // 是否尚未写出顶层首个字段
	err   error         // 粘滞错误,任一步失败后后续写入短路
}

// writeRaw 向缓冲流写入一段文本,记录首个错误。
// @param text 待写入的 JSON 片段
func (s *exportStream) writeRaw(text string) {
	if s.err != nil {
		return
	}
	_, s.err = s.bw.WriteString(text)
}

// writeBytes 向缓冲流写入一段字节,记录首个错误。
// @param raw 待写入的字节
func (s *exportStream) writeBytes(raw []byte) {
	if s.err != nil {
		return
	}
	_, s.err = s.bw.Write(raw)
}

// writeExportSection 流式写出顶层对象中的一个数组分区;空切片恒输出 []。
// @param s 导出写入器
// @param name JSON 字段名
// @param rows 源数据切片
// @param project 单行到导出项的投影函数
func writeExportSection[T any, R any](s *exportStream, name string, rows []T, project func(T) R) {
	if s.err != nil {
		return
	}
	if !s.first {
		s.writeRaw(",")
	}
	s.first = false
	s.writeRaw(`"` + name + `":[`)
	for i, row := range rows {
		if i > 0 {
			s.writeRaw(",")
		}
		raw, err := json.Marshal(project(row))
		if err != nil {
			s.err = err
			return
		}
		s.writeBytes(raw)
		if s.err != nil {
			return
		}
	}
	s.writeRaw("]")
}

// streamExport 按契约字段顺序逐分区查询并流式写出完整导出 JSON。
// @param ctx 请求上下文
// @param w 底层输出流
// @param pre 前置小表快照
// @return 查询或写出失败时的错误
func (h *Handlers) streamExport(ctx context.Context, w io.Writer, pre exportPreflight) error {
	s := exportStream{bw: bufio.NewWriterSize(w, exportBufferSize), first: true}
	s.writeRaw("{")
	writeExportSection(&s, "users", pre.users, userExportOf)
	pre.users = nil
	writeExportSection(&s, "channels", pre.channels, func(c channel.Info) channel.Info { return c })
	pre.channels = nil
	writeExportSection(&s, "tokens", pre.tokens, tokenExportOf)
	pre.tokens = nil
	if err := h.writeImagesSection(ctx, &s, pre.tagsByImage); err != nil {
		return err
	}
	pre.tagsByImage = nil
	if err := h.writeBlobsSection(ctx, &s); err != nil {
		return err
	}
	if err := h.writeBlobChannelsSection(ctx, &s); err != nil {
		return err
	}
	s.writeRaw("}\n")
	if s.err != nil {
		return s.err
	}
	return s.bw.Flush()
}

// writeImagesSection 查询并流式写出 images 分区,返回后原始行切片即可被回收。
// @param ctx 请求上下文
// @param s 导出写入器
// @param tagsByImage 图片短 ID → 标签名列表
// @return 查询或写出错误
func (h *Handlers) writeImagesSection(ctx context.Context, s *exportStream,
	tagsByImage map[string][]string) error {
	if s.err != nil {
		return s.err
	}
	rows, err := h.cfg.Queries.ListImagesExport(ctx)
	if err != nil {
		return fmt.Errorf("images: %w", err)
	}
	writeExportSection(s, "images", rows, func(r sqlc.ListImagesExportRow) imageExportItem {
		return imageExportOf(r, tagsByImage[r.ID])
	})
	return s.err
}

// writeBlobsSection 查询并流式写出 blobs 分区,返回后原始行切片即可被回收。
// @param ctx 请求上下文
// @param s 导出写入器
// @return 查询或写出错误
func (h *Handlers) writeBlobsSection(ctx context.Context, s *exportStream) error {
	if s.err != nil {
		return s.err
	}
	rows, err := h.cfg.Queries.ListBlobsExport(ctx)
	if err != nil {
		return fmt.Errorf("blobs: %w", err)
	}
	writeExportSection(s, "blobs", rows, blobExportOf)
	return s.err
}

// writeBlobChannelsSection 查询并流式写出 blob_channels 分区。
// @param ctx 请求上下文
// @param s 导出写入器
// @return 查询或写出错误
func (h *Handlers) writeBlobChannelsSection(ctx context.Context, s *exportStream) error {
	if s.err != nil {
		return s.err
	}
	rows, err := h.cfg.Queries.ListBlobChannelsExport(ctx)
	if err != nil {
		return fmt.Errorf("blob_channels: %w", err)
	}
	writeExportSection(s, "blob_channels", rows, blobChannelExportOf)
	return s.err
}

// userExportOf 把单行用户与用量映射为导出项(无凭证材料)。
// @param u 用户与用量行
// @return 导出项
func userExportOf(u sqlc.ListUsersWithUsageRow) userItem {
	return userItem{
		ID: u.ID, Name: u.Name, Role: u.Role, QuotaBytes: nullableInt(u.QuotaBytes),
		DefaultTTLHours: nullableInt(u.DefaultTtlHours), Disabled: u.Disabled != 0, CreatedAt: u.CreatedAt,
		UsedBytes: u.UsedBytes, ImageCount: u.ImageCount,
	}
}

// tokenExportOf 把单行 Token 映射为导出项(仅前缀,无哈希)。
// @param t Token 导出行
// @return 导出项
func tokenExportOf(t sqlc.ListTokensExportRow) tokenExportItem {
	return tokenExportItem{
		ID: t.ID, UserID: t.UserID, Name: t.Name, Prefix: t.Prefix,
		Scopes: t.Scopes, RevokedAt: nullableStr(t.RevokedAt), CreatedAt: t.CreatedAt,
	}
}

// imageExportOf 把单行上传引用映射为导出项,可空列以 null 表达。
// @param r 引用导出行
// @param names 已按名称排序的标签切片
// @return 导出项
func imageExportOf(r sqlc.ListImagesExportRow, names []string) imageExportItem {
	return imageExportItem{
		ID: r.ID, BlobID: r.BlobID, UserID: r.UserID, TokenID: nullableInt(r.TokenID),
		FileName: r.FileName, ObjectKey: nullableStr(r.ObjectKey), ExpireAt: nullableStr(r.ExpireAt),
		TTLSeconds: nullableInt(r.TtlSeconds), LastPublicAccessAt: nullableStr(r.LastPublicAccessAt),
		AccessCount: r.AccessCount, PendingCleanup: r.PendingCleanup != 0, CleanupExempt: r.CleanupExempt != 0,
		Private: r.Private != 0, Tags: tagList(names), CreatedAt: r.CreatedAt,
	}
}

// blobExportOf 把单行物理图映射为导出项。
// @param b 物理图行
// @return 导出项
func blobExportOf(b sqlc.Blob) blobExportItem {
	return blobExportItem{
		ID: b.ID, Sha256: b.Sha256, Phash: imaging.PHashHex(b.Phash), StorageKey: b.StorageKey, Mime: b.Mime,
		Size: b.Size, Width: b.Width, Height: b.Height, RefCount: b.RefCount,
		PendingDelete: b.PendingDelete != 0, DeleteAfter: nullableStr(b.DeleteAfter), CreatedAt: b.CreatedAt,
	}
}

// blobChannelExportOf 把单行副本分布映射为导出项。
// @param bc 副本分布行
// @return 导出项
func blobChannelExportOf(bc sqlc.BlobChannel) blobChannelExportItem {
	return blobChannelExportItem{
		BlobID: bc.BlobID, ChannelID: bc.ChannelID, State: bc.State, Attempts: bc.Attempts,
		LastErrorReason: bc.LastErrorReason, LastError: bc.LastError, UpdatedAt: bc.UpdatedAt,
	}
}

// tagList 把标签名切片规整为非 nil,导出的 JSON 里没有标签时是 [] 而不是 null。
// @param names 标签名,可为 nil
// @return 非 nil 的标签名
func tagList(names []string) []string {
	if names == nil {
		return []string{}
	}
	return names
}
