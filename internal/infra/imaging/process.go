package imaging

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"maps"
	"slices"

	"github.com/gen2brain/webp"
	"golang.org/x/image/draw"
)

// 目标格式白名单;取值兼作 variants 缓存键的一部分,白名单外一律拒绝。
const (
	FormatWebP = "webp"
	FormatJPEG = "jpeg"
	FormatPNG  = "png"
)

var (
	// ErrProcTooManyPixels 源图解码后像素数超预算,拒绝处理以护内存(解码后 RGBA 内存由分辨率而非字节数决定)。
	ErrProcTooManyPixels = errors.New("图片像素数超预算")
	// ErrBadFormat 目标格式不在白名单。
	ErrBadFormat = errors.New("不支持的目标格式")
	// ErrProcInvalidImage 源字节非可解码图片。
	ErrProcInvalidImage = errors.New("无效图片")
)

// EncodeSettings 编码档位配置,由运行配置注入 Processor;质量固定档既压 CPU 又提高缓存命中率。
type EncodeSettings struct {
	QualityWebP int   // webp 质量[1,100];编码库把 <=0 当作默认质量 75
	QualityJPEG int   // stdlib jpeg 质量[1,100]
	WebPMethod  int   // libwebp 质量/速度权衡[0,6]
	MaxPixels   int64 // 源图像素预算(w×h 上限)
}

// Processor 按需图像处理引擎,纯 Go 实现。
// @Description: 图像处理引擎的替换点(两条升级缝之一):接入 libvips 等引擎时在此抽出接口,调用方不变。
type Processor struct {
	set EncodeSettings // 编码档位,构造时注入、运行期只读
}

// NewProcessor 用给定编码档位构造处理器。
// @param set 编码档位配置
// @return 处理器
func NewProcessor(set EncodeSettings) *Processor {
	return &Processor{set: set}
}

// ProcessParams 按需处理参数;档位合法性由调用方白名单保证,本引擎只护像素预算、不复核档位。
type ProcessParams struct {
	Width  int    // 目标宽度像素;0 或 ≥ 源宽表示不缩放(只缩小,绝不放大)
	Format string // 目标格式,取 Format* 常量之一
}

// Process 将源图字节按参数等比缩放并重编码为目标格式。
// @Description: 先读图头做像素预算闸,再解码、按视觉方向计算目标尺寸后先缩小再旋转校正(避免大图旋转分配全尺寸
// 双缓冲),最后按配置质量档编码。全程纯 Go,CGO-free。
// @param src 源图完整字节(任意受支持格式)
// @param p 处理参数(宽度档 + 目标格式)
// @return 编码后字节
// @return 目标 MIME
// @return 错误
func (proc *Processor) Process(src []byte, p ProcessParams) ([]byte, string, error) {
	// 只读图片头取尺寸,超预算直接拒绝、不进完整解码器。
	cfg, _, err := image.DecodeConfig(bytes.NewReader(src))
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrProcInvalidImage, err)
	}
	if int64(cfg.Width)*int64(cfg.Height) > proc.set.MaxPixels {
		return nil, "", ErrProcTooManyPixels
	}

	raw, format, err := image.Decode(bytes.NewReader(src))
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrProcInvalidImage, err)
	}
	orient := orientationNormal
	if format == "jpeg" {
		orient = jpegOrientation(src)
	}
	img := prepareRGBA(raw, orient, p.Width)
	return proc.encode(img, p.Format)
}

// prepareRGBA 按视觉方向与目标宽度将解码图像转换为最终姿态的 RGBA 图像。
// @Description: 需要缩小时直接在原始解码布局(如 YCbCr)上按旋转前的对应宽高做 CatmullRom 缩小,再对小图旋转,
// 省去全尺寸 RGBA 转换与旋转缓冲;不缩小时转换成独占 RGBA 后施加方向校正(方向 2–4 原地翻转)。
// @param src 解码器产出的原始图像
// @param orient EXIF 方向值[1,8]
// @param targetWidth 目标视觉宽度;<=0 或 >= 视觉宽度表示不缩放
// @return 姿态校正且尺寸就绪的 RGBA 图像
func prepareRGBA(src image.Image, orient, targetWidth int) *image.RGBA {
	b := src.Bounds()
	visW, visH := b.Dx(), b.Dy()
	if transposed(orient) {
		visW, visH = visH, visW
	}
	if targetWidth > 0 && targetWidth < visW {
		visOutH := max(1, visH*targetWidth/visW)
		preW, preH := targetWidth, visOutH
		if transposed(orient) {
			preW, preH = visOutH, targetWidth
		}
		scaled := scaleRect(src, preW, preH)
		return orientOwnedRGBA(scaled, orient)
	}
	return orientOwnedRGBA(ownedRGBA(src), orient)
}

// encode 将就绪的 RGBA 图像编码为目标格式字节。
// @param img RGBA 图像
// @param format 目标格式
// @return 编码后字节
// @return 目标 MIME
// @return 错误
func (proc *Processor) encode(img *image.RGBA, format string) ([]byte, string, error) {
	var buf bytes.Buffer
	var err error
	switch format {
	case FormatWebP:
		err = webp.Encode(&buf, img, webp.Options{Quality: proc.set.QualityWebP, Method: proc.set.WebPMethod})
	case FormatJPEG:
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: proc.set.QualityJPEG})
	case FormatPNG:
		// PNG 无损、无质量档;固定最高压缩,适合图形与需透明的场景。
		err = (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&buf, img)
	default:
		return nil, "", ErrBadFormat
	}
	if err != nil {
		return nil, "", fmt.Errorf("编码 %s: %w", format, err)
	}
	return buf.Bytes(), mimeForFormat(format), nil
}

// scaleRect 将源图用 CatmullRom 缩放到指定宽高的新 RGBA 缓冲。
// @param src 源图像
// @param width 目标宽(像素,>=1)
// @param height 目标高(像素,>=1)
// @return 缩放后的 RGBA 图像
func scaleRect(src image.Image, width, height int) *image.RGBA {
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)
	return dst
}

// ownedRGBA 返回一份调用方独占且原点位于 (0,0) 的 *image.RGBA。
// @Description: 编码器对非连续 NYCbCrA 布局会产出损坏字节,统一转 RGBA 从源头规避;
// 解码器已返回原点对齐的 *image.RGBA 时直接复用。
// @param src 解码器产出的源图像
// @return 原点对齐的独占 RGBA 图像
func ownedRGBA(src image.Image) *image.RGBA {
	if rgba, ok := src.(*image.RGBA); ok && rgba.Rect.Min == (image.Point{}) {
		return rgba
	}
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst
}

// MIME 返回目标格式对应的 MIME;白名单外返回空串,供命中缓存时定 Content-Type。
// @param format 目标格式
// @return MIME 字符串
func MIME(format string) string { return mimeForFormat(format) }

// formatMIME 目标格式白名单:格式 → MIME。
var formatMIME = map[string]string{
	FormatWebP: "image/webp",
	FormatJPEG: "image/jpeg",
	FormatPNG:  "image/png",
}

// Formats 返回支持的目标格式,按字典序。
// @return 格式切片(新分配,可自由修改)
func Formats() []string {
	return slices.Sorted(maps.Keys(formatMIME))
}

// mimeForFormat 返回目标格式对应的 MIME;白名单外返回空串。
// @param format 目标格式,取 Format* 常量
// @return MIME 字符串
func mimeForFormat(format string) string {
	return formatMIME[format]
}
