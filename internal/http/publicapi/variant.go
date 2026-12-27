package publicapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/x-haose/imgyoung/internal/core/variants"
	"github.com/x-haose/imgyoung/internal/infra/db/sqlc"
	"github.com/x-haose/imgyoung/internal/infra/imaging"
)

// cacheMode 响应的缓存策略。
type cacheMode int

const (
	cacheImmutable  cacheMode = iota // 短 ID 下的原图与衍生图内容不可变(URL 即版本),缓存一年
	cacheRevalidate                  // 对象键别名可被同键重传改指:允许缓存,但每次使用前须带 ETag 向源站确认,未变即 304
	cachePrivate                     // 私有图:浏览器与 CDN 都不得保存,链接的签名是有时效的凭据
)

// cacheControl 返回缓存策略对应的 Cache-Control 取值。
// @param mode 缓存策略
// @return Cache-Control 取值
func cacheControl(mode cacheMode) string {
	switch mode {
	case cachePrivate:
		return "private, no-store"
	case cacheRevalidate:
		return "public, no-cache"
	default:
		return "public, max-age=31536000, immutable"
	}
}

// errVariantParams 处理参数不在允许档位内,应回 400。
var errVariantParams = errors.New("非法的处理参数:宽度或格式不在允许档位")

// variantRequest 一次图片访问的处理诉求。
type variantRequest struct {
	params     imaging.ProcessParams // 处理参数;仅 process 为 true 时有意义
	process    bool                  // 是否需要按需处理;false 表示走原图
	varyAccept bool                  // 目标格式由 Accept 协商决定,响应须带 Vary: Accept
}

// parseVariantRequest 解析按需处理参数并做档位白名单校验。
// @Description: 宽度取 ?w=(须在档位白名单)、格式取 ?format=(显式或 auto→Accept 协商);
// 无处理诉求(无宽度且协商无更优格式,或目标即原格式)则不处理、走原图。参数先校验、与原图格式无关:
// 非法取值一律 400;宽度只认十进制规范写法(无前导零、无符号),w 与 format 各至多出现一次,每个宽度档、
// 每种目标格式只有一种写法。其他查询参数不参与处理,也不拒绝。源不可重编码(gif 动图等)一律走原图,不因显式 format 或协商被解码首帧
// 转成静图、丢动画。
// @param r 请求
// @param mime 原图 MIME,用于"保持原格式"判定
// @return 处理诉求
// @return 参数非法时为 errVariantParams
func (h *Handlers) parseVariantRequest(r *http.Request, mime string) (variantRequest, error) {
	q := r.URL.Query()
	if len(q["w"]) > 1 || len(q["format"]) > 1 {
		return variantRequest{}, errVariantParams
	}
	var width int
	if widthStr := q.Get("w"); widthStr != "" {
		n, err := strconv.Atoi(widthStr)
		if err != nil || strconv.Itoa(n) != widthStr || !h.widthAllowed(n) {
			return variantRequest{}, errVariantParams
		}
		width = n
	}
	format := q.Get("format")
	negotiated := format == "" || format == "auto"
	if !negotiated && !h.formatAllowed(format) {
		return variantRequest{}, errVariantParams
	}

	orig := originalProcessableFormat(mime)
	if orig == "" {
		return variantRequest{}, nil
	}
	// 目标格式:显式档位 > Accept 协商 > 原格式。协商路径(format 空/auto)响应随 Accept 变,需 Vary。
	if negotiated {
		format = negotiateFormat(r.Header.Get("Accept"), h.formatAllowed)
		if format == "" {
			format = orig // 无更优格式,保持原格式(已确保可重编码)
		}
	}

	// 目标即原格式且不缩放:处理无收益,走原图。
	if width == 0 && format == orig {
		return variantRequest{varyAccept: negotiated}, nil
	}
	return variantRequest{
		params: imaging.ProcessParams{Width: width, Format: format}, process: true, varyAccept: negotiated,
	}, nil
}

// negotiateFormat 按 Accept 头选最优目标格式:浏览器支持且档位允许 webp 则返回 webp,否则空串。
// @Description: 图片 Accept 结构简单,用子串包含判定即可,无需解析 q 值。
// @param accept 请求 Accept 头
// @param allowed 判定格式是否在白名单
// @return 目标格式或空串
func negotiateFormat(accept string, allowed func(string) bool) string {
	if allowed(imaging.FormatWebP) && strings.Contains(accept, "image/webp") {
		return imaging.FormatWebP
	}
	return ""
}

// originalProcessableFormat 返回原 MIME 对应的可重编码格式;不可重编码(gif 动画等)返回空串。
// @param mime 原图 MIME
// @return 可重编码格式或空串
func originalProcessableFormat(mime string) string {
	switch mime {
	case "image/jpeg":
		return imaging.FormatJPEG
	case "image/webp":
		return imaging.FormatWebP
	case "image/png":
		return imaging.FormatPNG
	default:
		return ""
	}
}

// widthAllowed 判定宽度是否在档位白名单内。
// @param w 目标宽度
// @return 是否允许
func (h *Handlers) widthAllowed(w int) bool {
	for _, aw := range h.cfg.Settings().ProcessWidths {
		if aw == w {
			return true
		}
	}
	return false
}

// formatAllowed 判定格式是否在白名单内。
// @param f 目标格式
// @return 是否允许
func (h *Handlers) formatAllowed(f string) bool {
	for _, af := range h.cfg.Settings().ProcessFormats {
		if af == f {
			return true
		}
	}
	return false
}

// serveVariant 服务按需处理结果:ETag/304 协商、经处理服务取或生成、失败降级回退原图。
// @param w 响应写入器
// @param r 请求
// @param row 引用与物理图信息
// @param req 处理诉求
// @param cache 缓存策略
func (h *Handlers) serveVariant(w http.ResponseWriter, r *http.Request, row sqlc.GetImageBlobRow,
	req variantRequest, cache cacheMode) {
	quality, tuning := variants.EncodeParams(h.cfg.Settings(), req.params.Format)
	// 衍生图内容由(原图 + 宽度 + 格式 + 质量档 + 编码调参)唯一决定,据此构造强 ETag。
	etag := fmt.Sprintf(`"%s-%d-%s-q%d-m%d"`, row.Sha256, req.params.Width, req.params.Format, quality, tuning)
	if match := r.Header.Get("If-None-Match"); match == etag {
		writeNotModified(w, etag, cache, req.varyAccept)
		return
	}

	srcFn := func(ctx context.Context) ([]byte, error) { return h.fetchBlobBytes(ctx, row) }
	data, mime, err := h.cfg.Variants.GetOrProcess(r.Context(), row.BlobID, req.params, srcFn)
	if err != nil {
		// 处理繁忙或失败:降级回退原图,保证可用性;degraded=true 确保不把全尺寸原图当衍生图缓存。
		h.cfg.Logger.Warn("按需处理失败,降级回退原图", "id", row.ID, "err", err)
		h.serveOriginal(w, r, row, originalOpts{degraded: true, cache: cache})
		return
	}

	hd := w.Header()
	hd.Set("Content-Type", mime)
	hd.Set("Content-Length", strconv.Itoa(len(data)))
	hd.Set("Cache-Control", cacheControl(cache))
	hd.Set("ETag", etag)
	setVary(hd, req.varyAccept)
	hd.Set("X-Content-Type-Options", "nosniff")
	// 与原图路径一致用流式拷贝输出二进制图像;nosniff + 显式 Content-Type 已排除嗅探风险。
	if _, werr := io.Copy(w, bytes.NewReader(data)); werr != nil {
		h.cfg.Logger.Debug("输出衍生图中断", "id", row.ID, "err", werr)
	}
}

// setVary 仅在响应确实随 Accept 变化时设 Vary: Accept,避免显式 format 请求污染 CDN 缓存键。
// @param h 响应头
// @param varyAccept 是否随 Accept 变化
func setVary(h http.Header, varyAccept bool) {
	if varyAccept {
		h.Set("Vary", "Accept")
	}
}

// writeNotModified 写 304,带上 200 响应会有的 ETag、Cache-Control 与 Vary,缓存方据此续用已存的副本。
// @param etag 强 ETag(含引号)
// @param cache 缓存策略
// @param varyAccept 响应是否随 Accept 协商变化
func writeNotModified(w http.ResponseWriter, etag string, cache cacheMode, varyAccept bool) {
	hd := w.Header()
	hd.Set("ETag", etag)
	hd.Set("Cache-Control", cacheControl(cache))
	setVary(hd, varyAccept)
	w.WriteHeader(http.StatusNotModified)
}

// fetchBlobBytes 按渠道优先级容灾读取原图全部字节,供处理引擎解码。
// @param ctx 上下文
// @param row 引用与物理图信息
// @return 原图字节
// @return 错误
func (h *Handlers) fetchBlobBytes(ctx context.Context, row sqlc.GetImageBlobRow) ([]byte, error) {
	candidates, err := h.cfg.Channels.CandidatesForBlob(ctx, row.BlobID)
	if err != nil {
		return nil, fmt.Errorf("查询渠道候选: %w", err)
	}
	rc, err := h.cfg.Channels.OpenFirst(ctx, candidates, row.StorageKey)
	if err != nil {
		return nil, fmt.Errorf("读取源图: %w", err)
	}
	defer func() { _ = rc.Close() }()
	// 多读 1 字节以区分"恰好足额"与"超限被截断":截断的残缺字节喂解码器会误判为坏图。
	maxBytes := h.cfg.Settings().MaxUploadBytes()
	data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取源图字节: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("源图字节超上限 %d", maxBytes)
	}
	return data, nil
}
