package adminapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/x-haose/imgyoung/internal/core/audit"
	"github.com/x-haose/imgyoung/internal/core/auth"
	"github.com/x-haose/imgyoung/internal/core/channel"
	"github.com/x-haose/imgyoung/internal/core/lifecycle"
	"github.com/x-haose/imgyoung/internal/core/tags"
	"github.com/x-haose/imgyoung/internal/http/httpx"
	"github.com/x-haose/imgyoung/internal/infra/config"
	"github.com/x-haose/imgyoung/internal/infra/db/sqlc"
	"github.com/x-haose/imgyoung/internal/infra/errcode"
)

// imageItem 面向前端的图片列表/详情项。
type imageItem struct {
	ID             string   `json:"id"`              // 对外短 ID
	URL            string   `json:"url"`             // 访问路径
	UserID         string   `json:"user_id"`         // 归属用户
	UserName       string   `json:"user_name"`       // 归属用户的登录名
	TokenID        *int64   `json:"token_id"`        // 上传来源 Token;null 表示非 Token 途径或来源 Token 记录已删除
	TokenName      *string  `json:"token_name"`      // 上传来源 Token 用途名;null 表示非 Token 途径或来源 Token 记录已删除
	FileName       string   `json:"file_name"`       // 原始文件名
	Mime           string   `json:"mime"`            // 真实 MIME
	Size           int64    `json:"size"`            // 存储字节
	Width          int64    `json:"width"`           // 像素宽
	Height         int64    `json:"height"`          // 像素高
	Sha256         string   `json:"sha256"`          // 内容哈希
	ExpireAt       *string  `json:"expire_at"`       // 到期时刻;null 表示永久
	TTLSeconds     *int64   `json:"ttl_seconds"`     // 有效时长(秒),访问续期按此顺延;null 表示永久
	LastAccessAt   *string  `json:"last_access_at"`  // 最近公开访问;null 表示从未
	AccessCount    int64    `json:"access_count"`    // 累计公开访问次数,flush 周期粒度(非精确 PV)
	PendingCleanup bool     `json:"pending_cleanup"` // 是否在待清理列表
	CleanupExempt  bool     `json:"cleanup_exempt"`  // 是否清理豁免
	Private        bool     `json:"private"`         // 是否私有图:公开入口只认带有效签名的链接
	Tags           []string `json:"tags"`            // 标签,按名称排序;没有标签为空数组
	CreatedAt      string   `json:"created_at"`      // 上传时刻
	RefCount       int64    `json:"ref_count"`       // 物理图引用计数(同图去重共享)
}

// replicaItem 单图在一个渠道上的副本状态。
type replicaItem struct {
	ChannelID   int64            `json:"channel_id"`   // 渠道主键
	ChannelName string           `json:"channel_name"` // 渠道名
	State       string           `json:"state"`        // 副本状态:pending / uploading / done / failed
	Attempts    int64            `json:"attempts"`     // 累计补齐尝试次数
	Failure     *channel.Failure `json:"failure"`      // 最近一次补齐失败的结论;nil 表示没有失败
	UpdatedAt   string           `json:"updated_at"`   // 状态最近更新时刻,UTC 文本
}

// imageDetail 图片详情:列表项字段之外附带副本分布。
type imageDetail struct {
	imageItem
	Replicas []replicaItem `json:"replicas"` // 物理图在各渠道的副本状态,按渠道优先级降序
}

// imageDetailFrom 把详情查询行与副本分布翻译为详情响应。
// @param ctx 上下文
// @param row 图片详情查询行
// @return 详情响应
// @return 副本查询失败时的错误
func (h *Handlers) imageDetailFrom(ctx context.Context, row sqlc.GetImageAdminRow) (imageDetail, error) {
	rows, err := h.cfg.Queries.ListImageReplicas(ctx, row.ID)
	if err != nil {
		return imageDetail{}, fmt.Errorf("查询副本分布: %w", err)
	}
	replicas := make([]replicaItem, 0, len(rows))
	for _, r := range rows {
		item := replicaItem{
			ChannelID: r.ChannelID, ChannelName: r.ChannelName, State: r.State,
			Attempts: r.Attempts, UpdatedAt: r.UpdatedAt,
		}
		if r.LastErrorReason != "" {
			item.Failure = &channel.Failure{Reason: channel.FailureReason(r.LastErrorReason), Detail: r.LastError}
		}
		replicas = append(replicas, item)
	}
	item, err := imageItemFrom(row)
	if err != nil {
		return imageDetail{}, err
	}
	return imageDetail{imageItem: item, Replicas: replicas}, nil
}

// imageItemFrom 把查询行翻译为响应项(列表行与详情行字段同构,列表行经类型转换复用)。
// @param row 图片详情查询行
// @return 面向前端的响应项
// @return 标签列的 JSON 无法解析时的错误(查询自己生成的值,出错即程序缺陷)
func imageItemFrom(row sqlc.GetImageAdminRow) (imageItem, error) {
	var tagNames []string
	if err := json.Unmarshal([]byte(row.Tags), &tagNames); err != nil {
		return imageItem{}, fmt.Errorf("解析图片标签: %w", err)
	}
	return imageItem{
		ID: row.ID, URL: "/i/" + row.ID, UserID: row.UserID, UserName: row.UserName,
		TokenID: nullableInt(row.TokenID), TokenName: nullableStr(row.TokenName),
		FileName: row.FileName, Mime: row.Mime, Size: row.Size,
		Width: row.Width, Height: row.Height, Sha256: row.Sha256,
		ExpireAt: nullableStr(row.ExpireAt), TTLSeconds: nullableInt(row.TtlSeconds),
		LastAccessAt: nullableStr(row.LastPublicAccessAt), AccessCount: row.AccessCount,
		PendingCleanup: row.PendingCleanup != 0, CleanupExempt: row.CleanupExempt != 0,
		Private: row.Private != 0, Tags: tagNames, CreatedAt: row.CreatedAt, RefCount: row.RefCount,
	}, nil
}

// HandleImageList 分页列出图片:普通用户只见自己的,管理员可按用户/Token/时间/私有状态/标签/关键词过滤并按多维度排序。
func (h *Handlers) HandleImageList(w http.ResponseWriter, r *http.Request) {
	p, ok := h.sessionPrincipal(r)
	if !ok {
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	userFilter := r.URL.Query().Get("user_id")
	if !p.IsAdmin() {
		userFilter = p.UserID
	}
	f, err := parseImageFilters(r)
	if err != nil {
		h.writeQueryError(w, err)
		return
	}
	items, err := h.listImages(r.Context(), userFilter, f)
	if err != nil {
		h.cfg.Logger.Error("查询图片列表失败", "err", err)
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	total, err := h.cfg.Queries.CountImagesAdmin(r.Context(), sqlc.CountImagesAdminParams{
		UserID: userFilter, TokenID: f.tokenID, Search: f.search,
		Since: f.since, Until: f.until, Exempt: f.exempt, PrivateFilter: f.privateFilter, Tag: f.tag,
	})
	if err != nil {
		h.cfg.Logger.Error("统计图片总数失败", "err", err)
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	httpx.WriteJSON(h.cfg.Logger, w, http.StatusOK, listResponse{Items: items, Total: total})
}

// listImages 按排序维度分派图片列表查询并译成响应项。
// @param ctx 请求上下文
// @param userFilter 归属用户过滤;空串表示不限
// @param f 已校验的过滤、排序与分页条件
// @return 当前页响应项
// @return 查询或标签列解析失败时的错误
func (h *Handlers) listImages(ctx context.Context, userFilter string, f imageFilters) ([]imageItem, error) {
	base := sqlc.ListImagesAdminParams{
		UserID: userFilter, TokenID: f.tokenID, Search: f.search,
		Since: f.since, Until: f.until, Exempt: f.exempt, PrivateFilter: f.privateFilter, Tag: f.tag,
		PageLimit: f.limit, PageOffset: f.offset,
	}
	switch f.sort {
	case "size":
		rows, err := h.cfg.Queries.ListImagesAdminBySize(ctx, sqlc.ListImagesAdminBySizeParams(base))
		if err != nil {
			return nil, err
		}
		return mapImageItems(rows, func(r sqlc.ListImagesAdminBySizeRow) sqlc.GetImageAdminRow {
			return sqlc.GetImageAdminRow(r)
		})
	case "access_count":
		rows, err := h.cfg.Queries.ListImagesAdminByAccess(ctx, sqlc.ListImagesAdminByAccessParams(base))
		if err != nil {
			return nil, err
		}
		return mapImageItems(rows, func(r sqlc.ListImagesAdminByAccessRow) sqlc.GetImageAdminRow {
			return sqlc.GetImageAdminRow(r)
		})
	case "expire_at":
		rows, err := h.cfg.Queries.ListImagesAdminByExpiry(ctx, sqlc.ListImagesAdminByExpiryParams(base))
		if err != nil {
			return nil, err
		}
		return mapImageItems(rows, func(r sqlc.ListImagesAdminByExpiryRow) sqlc.GetImageAdminRow {
			return sqlc.GetImageAdminRow(r)
		})
	default:
		rows, err := h.cfg.Queries.ListImagesAdmin(ctx, base)
		if err != nil {
			return nil, err
		}
		return mapImageItems(rows, func(r sqlc.ListImagesAdminRow) sqlc.GetImageAdminRow {
			return sqlc.GetImageAdminRow(r)
		})
	}
}

// mapImageItems 把同构的图片列表查询行切片译成响应项切片。
// @param rows 查询结果行
// @param toRow 行结构到详情行结构的转换器
// @return 面向前端的响应项切片
// @return 标签列 JSON 解析失败时的错误
func mapImageItems[R any](rows []R, toRow func(R) sqlc.GetImageAdminRow) ([]imageItem, error) {
	items := make([]imageItem, 0, len(rows))
	for _, row := range rows {
		item, err := imageItemFrom(toRow(row))
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

// imageFilters 图片列表的分页、过滤与排序条件,已校验。
type imageFilters struct {
	limit, offset int64  // 分页
	tokenID       int64  // 只看来自该 Token 的图;0 表示不限
	search        string // 已转义 LIKE 通配符的关键词;空串表示不限
	since, until  string // 上传时间范围 [since, until),UTC 文本;空串表示该端不限
	exempt        int64  // 1 表示只看已清理豁免的图,0 表示不限
	privateFilter int64  // -1 表示不限,1 表示只看私有图,0 表示只看公开图
	tag           string // 只看带这个标签的图;空串表示不限
	sort          string // 排序维度:空串或 created_at / size / access_count / expire_at
}

// parseImageFilters 解析图片列表的查询参数。
// @param r 请求
// @return 已校验的条件
// @return 取值非法时的 invalidParam
func parseImageFilters(r *http.Request) (imageFilters, error) {
	q := r.URL.Query()
	limit, offset, err := pagination(r)
	if err != nil {
		return imageFilters{}, err
	}
	tokenID, err := intParam(q, "token_id", 0, 1, math.MaxInt64)
	if err != nil {
		return imageFilters{}, err
	}
	since, until, err := timeRange(q)
	if err != nil {
		return imageFilters{}, err
	}
	exempt, err := flagParam(q, "exempt", "1")
	if err != nil {
		return imageFilters{}, err
	}
	privFilter, err := parsePrivateFilter(q.Get("private"))
	if err != nil {
		return imageFilters{}, err
	}
	sortBy, err := parseImageSort(q.Get("sort"))
	if err != nil {
		return imageFilters{}, err
	}
	f := imageFilters{
		limit: limit, offset: offset, tokenID: tokenID, search: escapeLike(q.Get("search")),
		since: since, until: until, privateFilter: privFilter, tag: q.Get("tag"), sort: sortBy,
	}
	if exempt {
		f.exempt = 1
	}
	return f, nil
}

// parsePrivateFilter 解析 private 查询参数。
// @param raw 查询参数原文
// @return -1 表示不限,1 表示只看私有图,0 表示只看公开图
// @return 取值非法时的 invalidParam
func parsePrivateFilter(raw string) (int64, error) {
	switch raw {
	case "":
		return -1, nil
	case "true":
		return 1, nil
	case "false":
		return 0, nil
	default:
		return 0, invalidParam("private")
	}
}

// parseImageSort 校验图片列表的 sort 查询参数。
// @param raw 查询参数原文
// @return 合法排序维度
// @return 取值非法时的 invalidParam
func parseImageSort(raw string) (string, error) {
	switch raw {
	case "", "created_at", "size", "access_count", "expire_at":
		return raw, nil
	default:
		return "", invalidParam("sort")
	}
}

// likeEscaper 转义 SQLite LIKE 子句(ESCAPE '\')里的反斜杠与通配符。
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// escapeLike 把搜索词里的 \、%、_ 转义为字面字符,使关键词按字面子串匹配。
// @param s 原始搜索词
// @return 转义后的搜索词;空串原样返回
func escapeLike(s string) string {
	if s == "" {
		return ""
	}
	return likeEscaper.Replace(s)
}

// HandleImageGet 图片详情(含副本分布);普通用户只可见自己的(他人图一律 404,不泄露存在性)。
func (h *Handlers) HandleImageGet(w http.ResponseWriter, r *http.Request) {
	p, ok := h.sessionPrincipal(r)
	if !ok {
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	imageID := chi.URLParam(r, "id")
	row, err := h.cfg.Queries.GetImageAdmin(r.Context(), imageID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !p.IsAdmin() && row.UserID != p.UserID) {
		httpx.WriteError(h.cfg.Logger, w, http.StatusNotFound, errcode.ImageNotFound)
		return
	}
	if err != nil {
		h.cfg.Logger.Error("查询图片详情失败", "id", imageID, "err", err)
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	h.writeImageDetail(w, r, row)
}

// writeImageDetail 输出图片详情响应;副本查询失败记日志并回 500。
// @param row 图片详情查询行
func (h *Handlers) writeImageDetail(w http.ResponseWriter, r *http.Request, row sqlc.GetImageAdminRow) {
	detail, err := h.imageDetailFrom(r.Context(), row)
	if err != nil {
		h.cfg.Logger.Error("查询图片副本分布失败", "id", row.ID, "err", err)
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	httpx.WriteJSON(h.cfg.Logger, w, http.StatusOK, detail)
}

// imagePatchRequest PATCH /images/{id} 的请求体;指针字段缺省表示不修改该项。
type imagePatchRequest struct {
	TTLHours      *int64    `json:"ttl_hours"`      // >0 从现在起算新到期并更新时长;0 改永久
	CleanupExempt *bool     `json:"cleanup_exempt"` // 预设/取消清理豁免(仅管理员);取消时顺带摘 pending_cleanup 由下轮扫描重判
	Private       *bool     `json:"private"`        // 设为私有或改回公开;属主与管理员均可改
	Tags          *[]string `json:"tags"`           // 整体替换这张图的标签;空数组清除全部标签
}

// HandleImagePatch 修改单图有效期、清理豁免、私有开关或标签;普通用户只可改自己的(他人图一律 404)。
// @Description: 清理豁免是冷图裁决的"保留"语义,属管理员裁决权,普通用户携带该项一律 403,
// 防止属主自助豁免绕过管理员的冷图回收管道;ttl_hours、private 与 tags 对属主开放。
func (h *Handlers) HandleImagePatch(w http.ResponseWriter, r *http.Request) {
	p, ok := h.sessionPrincipal(r)
	if !ok {
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	imageID := chi.URLParam(r, "id")
	var req imagePatchRequest
	r.Body = http.MaxBytesReader(w, r.Body, userBodyLimit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil ||
		(req.TTLHours == nil && req.CleanupExempt == nil && req.Private == nil && req.Tags == nil) ||
		(req.TTLHours != nil && (*req.TTLHours < 0 || *req.TTLHours > config.MaxDurationHours)) {
		httpx.WriteError(h.cfg.Logger, w, http.StatusBadRequest, errcode.ImagePatchInvalid,
			"max", strconv.Itoa(config.MaxDurationHours))
		return
	}
	if req.CleanupExempt != nil && !p.IsAdmin() {
		httpx.WriteError(h.cfg.Logger, w, http.StatusForbidden, errcode.CleanupExemptAdminOnly)
		return
	}
	if req.Tags != nil {
		norm, err := tags.Normalize(*req.Tags)
		if err != nil || len(norm) > tags.MaxPerImage {
			h.writeTagError(w, tagErrOrTooMany(err))
			return
		}
		req.Tags = &norm
	}
	if _, ok := h.imageVisible(w, r, p, imageID); !ok {
		return
	}
	if !h.applyImagePatch(w, r, imageID, req) {
		return
	}
	h.recordAudit(r.Context(), audit.ActionImageUpdate, imageID, imagePatchDetail(req))

	row, err := h.cfg.Queries.GetImageAdmin(r.Context(), imageID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// 修改已生效,回读前图片被并发删除。
		httpx.WriteError(h.cfg.Logger, w, http.StatusNotFound, errcode.ImageNotFound)
		return
	case err != nil:
		h.cfg.Logger.Error("回读图片详情失败", "id", imageID, "err", err)
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	h.writeImageDetail(w, r, row)
}

// tagErrOrTooMany 标签名通过归一但个数超限时没有错误可用,补成 ErrTooMany。
// @param err Normalize 返回的错误,可为 nil
// @return err 非空原样返回,否则为 tags.ErrTooMany
func tagErrOrTooMany(err error) error {
	if err != nil {
		return err
	}
	return tags.ErrTooMany
}

// applyImagePatch 在单事务内施加已通过校验的图片属性与标签修改。
// @param w 响应写入器
// @param r 请求
// @param imageID 目标图片短 ID
// @param req 已通过校验的修改项
// @return 全部生效为 true;失败时已写出错误响应
func (h *Handlers) applyImagePatch(w http.ResponseWriter, r *http.Request, imageID string,
	req imagePatchRequest) bool {
	err := h.cfg.Images.UpdateImage(r.Context(), imageID, imagePatchFrom(req))
	switch {
	case err == nil:
		return true
	case errors.Is(err, lifecycle.ErrImageExpired):
		httpx.WriteError(h.cfg.Logger, w, http.StatusConflict, errcode.ImageExpired)
	case errors.Is(err, lifecycle.ErrImageNotFound), errors.Is(err, tags.ErrImageNotFound):
		httpx.WriteError(h.cfg.Logger, w, http.StatusNotFound, errcode.ImageNotFound)
	case errors.Is(err, tags.ErrInvalidName), errors.Is(err, tags.ErrTooMany):
		h.writeTagError(w, err)
	default:
		h.cfg.Logger.Error("修改图片失败", "id", imageID, "err", err)
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
	}
	return false
}

// imagePatchFrom 把已通过校验的请求体译成领域侧的修改项。
// @param req 已通过校验的修改项
// @return 领域侧修改项
func imagePatchFrom(req imagePatchRequest) lifecycle.ImagePatch {
	patch := lifecycle.ImagePatch{
		CleanupExempt: req.CleanupExempt,
		Private:       req.Private,
		Tags:          req.Tags,
	}
	if req.TTLHours != nil {
		ttl := time.Duration(*req.TTLHours) * time.Hour
		patch.TTL = &ttl
	}
	return patch
}

// imagePatchDetail 拼审计说明,记录改了哪几项。
// @param req 已生效的修改项
// @return 审计 detail
func imagePatchDetail(req imagePatchRequest) string {
	var parts []string
	if req.TTLHours != nil {
		parts = append(parts, fmt.Sprintf("ttl_hours=%d", *req.TTLHours))
	}
	if req.CleanupExempt != nil {
		parts = append(parts, fmt.Sprintf("cleanup_exempt=%t", *req.CleanupExempt))
	}
	if req.Private != nil {
		parts = append(parts, fmt.Sprintf("private=%t", *req.Private))
	}
	if req.Tags != nil {
		parts = append(parts, "tags="+strings.Join(*req.Tags, ","))
	}
	return strings.Join(parts, " ")
}

// HandleImageDelete 删除图片引用;普通用户只可删自己的(他人图一律 404)。
func (h *Handlers) HandleImageDelete(w http.ResponseWriter, r *http.Request) {
	p, ok := h.sessionPrincipal(r)
	if !ok {
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	imageID := chi.URLParam(r, "id")
	owner, ok := h.imageVisible(w, r, p, imageID)
	if !ok {
		return
	}
	if err := h.cfg.Images.DeleteImage(r.Context(), imageID); err != nil {
		if errors.Is(err, lifecycle.ErrImageNotFound) {
			httpx.WriteError(h.cfg.Logger, w, http.StatusNotFound, errcode.ImageNotFound)
			return
		}
		h.cfg.Logger.Error("删除图片失败", "id", imageID, "err", err)
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	h.recordAudit(r.Context(), audit.ActionImageDelete, imageID, "owner="+owner)
	w.WriteHeader(http.StatusNoContent)
}

// batchDeleteMax 单次批量操作的 id 数上限,防单请求长时间占用写连接。
const batchDeleteMax = 100

// batchDeleteFailure 批量操作中单张失败的明细:引用短 ID 加上与错误信封同形的失败原因。
type batchDeleteFailure struct {
	ID                  string `json:"id"` // 失败的引用短 ID
	httpx.ErrorResponse        // 失败原因
}

// batchPatchRequest POST /images/batch-patch 的请求体。
type batchPatchRequest struct {
	IDs           []string `json:"ids"`            // 待修改的引用短 ID 集
	TTLHours      *int64   `json:"ttl_hours"`      // >0 从现在起算新到期并更新时长;0 改永久
	CleanupExempt *bool    `json:"cleanup_exempt"` // 设置或取消清理豁免(仅管理员)
	Private       *bool    `json:"private"`        // 设为私有或改回公开
}

// batchPatchResponse POST /images/batch-patch 的响应体。
type batchPatchResponse struct {
	Updated int                  `json:"updated"` // 成功修改张数
	Failed  []batchDeleteFailure `json:"failed"`  // 失败明细;全部成功时为空数组
}

// HandleImageBatchPatch 批量修改图片有效期、清理豁免或私有开关:单张失败记入 failed、不中断其余;
// 他人图一律按不存在处理,cleanup_exempt 仅管理员可携带。
func (h *Handlers) HandleImageBatchPatch(w http.ResponseWriter, r *http.Request) {
	p, ok := h.sessionPrincipal(r)
	if !ok {
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	var req batchPatchRequest
	r.Body = http.MaxBytesReader(w, r.Body, userBodyLimit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		httpx.WriteError(h.cfg.Logger, w, http.StatusBadRequest, errcode.InvalidBody)
		return
	}
	if len(req.IDs) == 0 || len(req.IDs) > batchDeleteMax {
		httpx.WriteError(h.cfg.Logger, w, http.StatusBadRequest, errcode.BatchIDsInvalid,
			"max", strconv.Itoa(batchDeleteMax))
		return
	}
	if (req.TTLHours == nil && req.CleanupExempt == nil && req.Private == nil) ||
		(req.TTLHours != nil && (*req.TTLHours < 0 || *req.TTLHours > config.MaxDurationHours)) {
		httpx.WriteError(h.cfg.Logger, w, http.StatusBadRequest, errcode.ImagePatchInvalid,
			"max", strconv.Itoa(config.MaxDurationHours))
		return
	}
	if req.CleanupExempt != nil && !p.IsAdmin() {
		httpx.WriteError(h.cfg.Logger, w, http.StatusForbidden, errcode.CleanupExemptAdminOnly)
		return
	}
	patchReq := imagePatchRequest{TTLHours: req.TTLHours, CleanupExempt: req.CleanupExempt, Private: req.Private}
	patch, detail := imagePatchFrom(patchReq), imagePatchDetail(patchReq)
	resp := batchPatchResponse{Failed: []batchDeleteFailure{}}
	for _, imageID := range req.IDs {
		if e := h.patchOneOwned(r.Context(), p.IsAdmin(), p.UserID, imageID, patch, detail); e != nil {
			resp.Failed = append(resp.Failed, batchDeleteFailure{ID: imageID, ErrorResponse: httpx.ErrorBody(e)})
			continue
		}
		resp.Updated++
	}
	httpx.WriteJSON(h.cfg.Logger, w, http.StatusOK, resp)
}

// patchOneOwned 带归属校验修改一条引用并逐图记录审计。
// @param ctx 请求上下文
// @param isAdmin 操作者是否管理员(管理员可改任何人的)
// @param userID 操作者用户 id
// @param imageID 目标引用短 ID
// @param patch 领域侧修改项
// @param detail 审计说明
// @return 不可见/不存在、已到期或修改失败时的失败原因;成功为 nil
func (h *Handlers) patchOneOwned(ctx context.Context, isAdmin bool, userID, imageID string,
	patch lifecycle.ImagePatch, detail string) *errcode.Error {
	owner, err := h.cfg.Queries.GetImageOwner(ctx, imageID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !isAdmin && owner != userID) {
		return errcode.New(errcode.ImageNotFound)
	}
	if err != nil {
		h.cfg.Logger.Error("查询图片归属失败", "id", imageID, "err", err)
		return errcode.New(errcode.Internal)
	}
	switch err := h.cfg.Images.UpdateImage(ctx, imageID, patch); {
	case err == nil:
		h.recordAudit(ctx, audit.ActionImageUpdate, imageID, detail)
		return nil
	case errors.Is(err, lifecycle.ErrImageExpired):
		return errcode.New(errcode.ImageExpired)
	case errors.Is(err, lifecycle.ErrImageNotFound):
		return errcode.New(errcode.ImageNotFound)
	default:
		h.cfg.Logger.Error("修改图片失败", "id", imageID, "err", err)
		return errcode.New(errcode.Internal)
	}
}

// batchDeleteResponse POST /images/batch-delete 的响应体。
type batchDeleteResponse struct {
	Deleted int                  `json:"deleted"` // 成功删除张数
	Failed  []batchDeleteFailure `json:"failed"`  // 失败明细;全部成功时为空数组
}

// HandleImageBatchDelete 批量删除图片引用:逐张走单删的级联语义与权限
// (他人图一律按不存在处理,不泄露存在性),单张失败不中断其余。
func (h *Handlers) HandleImageBatchDelete(w http.ResponseWriter, r *http.Request) {
	p, ok := h.sessionPrincipal(r)
	if !ok {
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return
	}
	var req struct {
		IDs []string `json:"ids"` // 待删除的引用短 ID 集
	}
	r.Body = http.MaxBytesReader(w, r.Body, userBodyLimit)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
		len(req.IDs) == 0 || len(req.IDs) > batchDeleteMax {
		httpx.WriteError(h.cfg.Logger, w, http.StatusBadRequest, errcode.BatchIDsInvalid,
			"max", strconv.Itoa(batchDeleteMax))
		return
	}
	resp := batchDeleteResponse{Failed: []batchDeleteFailure{}}
	for _, imageID := range req.IDs {
		if e := h.deleteOneOwned(r.Context(), p.IsAdmin(), p.UserID, imageID); e != nil {
			resp.Failed = append(resp.Failed, batchDeleteFailure{ID: imageID, ErrorResponse: httpx.ErrorBody(e)})
			continue
		}
		resp.Deleted++
	}
	httpx.WriteJSON(h.cfg.Logger, w, http.StatusOK, resp)
}

// deleteOneOwned 带归属校验删除一条引用并留审计。
// @param isAdmin 操作者是否管理员(管理员可删任何人的)
// @param userID 操作者用户 id
// @param imageID 目标引用短 ID
// @return 不可见/不存在或删除失败时的失败原因;成功为 nil
func (h *Handlers) deleteOneOwned(ctx context.Context, isAdmin bool, userID, imageID string) *errcode.Error {
	owner, err := h.cfg.Queries.GetImageOwner(ctx, imageID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !isAdmin && owner != userID) {
		return errcode.New(errcode.ImageNotFound)
	}
	if err != nil {
		h.cfg.Logger.Error("查询图片归属失败", "id", imageID, "err", err)
		return errcode.New(errcode.Internal)
	}
	if err := h.cfg.Images.DeleteImage(ctx, imageID); err != nil {
		if errors.Is(err, lifecycle.ErrImageNotFound) {
			return errcode.New(errcode.ImageNotFound)
		}
		h.cfg.Logger.Error("删除图片失败", "id", imageID, "err", err)
		return errcode.New(errcode.Internal)
	}
	h.recordAudit(ctx, audit.ActionImageDelete, imageID, "owner="+owner)
	return nil
}

// imageVisible 校验目标图对操作者可见;不可见或查询失败时已写响应并返回 ok=false。
// @Description: 普通用户仅可见自己的,他人图一律 404 不泄露存在性(Get/Patch/Delete 共用的权限模式)。
// @param p 会话主体
// @param imageID 目标引用短 ID
// @return 归属用户 id(审计留痕用)
// @return 可见且可继续处理为 true
func (h *Handlers) imageVisible(w http.ResponseWriter, r *http.Request, p auth.Principal,
	imageID string) (string, bool) {
	owner, err := h.cfg.Queries.GetImageOwner(r.Context(), imageID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !p.IsAdmin() && owner != p.UserID) {
		httpx.WriteError(h.cfg.Logger, w, http.StatusNotFound, errcode.ImageNotFound)
		return "", false
	}
	if err != nil {
		h.cfg.Logger.Error("查询图片归属失败", "id", imageID, "err", err)
		httpx.WriteError(h.cfg.Logger, w, http.StatusInternalServerError, errcode.Internal)
		return "", false
	}
	return owner, true
}
