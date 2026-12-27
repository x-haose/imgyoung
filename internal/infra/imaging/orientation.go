package imaging

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/draw"
)

// JPEG APP1 段标记(EXIF 承载段;jpegstrip 的白名单剥离刻意保留 APP0/2/14,APP1 属被剥离范围)。
const markerAPP1 = 0xE1

// EXIF/TIFF 解析常量。
const (
	exifOrientationTag = 0x0112 // IFD0 中的方向 tag
	orientationNormal  = 1      // 无需变换的默认方向
	tiffHeaderLen      = 8      // 字节序(2)+ 魔数 0x002A(2)+ IFD0 偏移(4)
	ifdEntryLen        = 12     // 单条 IFD entry:tag(2)+type(2)+count(4)+value/offset(4)
)

// jpegOrientation 从 JPEG 字节读取 EXIF Orientation(1–8)。
// @Description: 只读 APP1/Exif 段的 IFD0 Orientation tag,不解码像素;容错优先——
// 无 EXIF、非 JPEG 或任何解析异常都退回"正常方向"而非报错。
// @param src 源图字节
// @return EXIF 方向值[1,8]
func jpegOrientation(src []byte) int {
	tiff := findEXIFTIFF(src)
	if tiff == nil {
		return orientationNormal
	}
	return readOrientation(tiff)
}

// exifPrefix APP1 段负载开头的 Exif 标识,其后紧接 TIFF 头。
var exifPrefix = []byte("Exif\x00\x00")

// findEXIFTIFF 遍历 JPEG 段表,返回 APP1/Exif 段内 TIFF 数据的起始切片;未找到返回 nil。
// @Description: 段表畸形同样返回 nil——方向读取容错优先,畸形输入交由解码器本身报错。
// @param data JPEG 字节
// @return "Exif\0\0" 之后的 TIFF 字节,或 nil
func findEXIFTIFF(data []byte) []byte {
	if len(data) < 4 || data[0] != 0xFF || data[1] != markerSOI {
		return nil
	}
	for i := 2; ; {
		seg, err := nextJPEGSegment(data, i)
		if err != nil || seg.marker == markerSOS || seg.marker == markerEOI {
			return nil // 段表畸形,或已到熵编码数据/文件尾:其后不再有元数据段
		}
		if seg.marker == markerAPP1 {
			if payload := data[seg.start+4 : seg.end]; bytes.HasPrefix(payload, exifPrefix) {
				return payload[len(exifPrefix):]
			}
		}
		i = seg.end
	}
}

// readOrientation 从 TIFF 头解析 IFD0 的 Orientation tag;任何越界或异常退回正常方向。
// @param tiff "Exif\0\0" 之后的 TIFF 字节
// @return 方向值[1,8]
func readOrientation(tiff []byte) int {
	if len(tiff) < tiffHeaderLen {
		return orientationNormal
	}
	var bo binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return orientationNormal
	}
	if bo.Uint16(tiff[2:4]) != 0x002A {
		return orientationNormal
	}
	ifd := int(bo.Uint32(tiff[4:8]))
	if ifd < tiffHeaderLen || ifd+2 > len(tiff) {
		return orientationNormal
	}
	count := int(bo.Uint16(tiff[ifd : ifd+2]))
	entry := ifd + 2
	for n := 0; n < count; n++ {
		if entry+ifdEntryLen > len(tiff) {
			break
		}
		if bo.Uint16(tiff[entry:entry+2]) == exifOrientationTag {
			// SHORT 类型,值内联在 entry+8 处(前 2 字节)。
			v := int(bo.Uint16(tiff[entry+8 : entry+10]))
			if v >= 1 && v <= 8 {
				return v
			}
			return orientationNormal
		}
		entry += ifdEntryLen
	}
	return orientationNormal
}

// transposed 判断 EXIF 方向是否交换宽高(方向 5–8 含对角线转置)。
// @param o EXIF 方向值
// @return 交换宽高为 true
func transposed(o int) bool {
	return o >= 5 && o <= 8
}

// applyOrientation 按 EXIF 方向把图像旋转或翻转到视觉正确姿态;正常方向原样返回。
// @Description: 先统一成连续的 RGBA 缓冲,再按字节搬运像素,避免逐像素接口调用与颜色转换。
// @param src 源图像
// @param o EXIF 方向值[1,8]
// @return 姿态校正后的图像;o 为正常方向时返回原图
func applyOrientation(src image.Image, o int) image.Image {
	if o <= orientationNormal || o > 8 {
		return src
	}
	b := src.Bounds()
	rgba, ok := src.(*image.RGBA)
	if !ok {
		owned := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
		draw.Draw(owned, owned.Rect, src, b.Min, draw.Src)
		return orientOwnedRGBA(owned, o)
	}
	return copyOrientedRGBA(rgba, o)
}

// orientOwnedRGBA 对调用方独占所有权的原点对齐 RGBA 缓冲施加 EXIF 方向变换。
// @Description: 方向 2–4 不改变宽高,直接在原缓冲上原地翻转像素,省去第二份全尺寸 RGBA 分配;
// 方向 5–8 交换宽高,分配目标缓冲搬运像素。
// @param src 调用方独占的 RGBA 图像,Rect.Min 须为 (0,0)
// @param o EXIF 方向值[1,8]
// @return 姿态校正后的 RGBA 图像
func orientOwnedRGBA(src *image.RGBA, o int) *image.RGBA {
	if o <= orientationNormal || o > 8 {
		return src
	}
	switch o {
	case 2:
		flipHorizontalInPlace(src)
		return src
	case 3:
		rotate180InPlace(src)
		return src
	case 4:
		flipVerticalInPlace(src)
		return src
	default:
		return copyOrientedRGBA(src, o)
	}
}

// copyOrientedRGBA 将 RGBA 源图按方向 o 搬运到新分配的目标 RGBA 缓冲。
// @param src 源 RGBA 图像
// @param o EXIF 方向值[2,8]
// @return 新分配的校正后 RGBA 图像
func copyOrientedRGBA(src *image.RGBA, o int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	dw, dh := w, h
	if transposed(o) {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for dy := range dh {
		row := dst.Pix[dy*dst.Stride : dy*dst.Stride+dw*4]
		for dx := range dw {
			sx, sy := srcCoord(o, dx, dy, w, h)
			si := src.PixOffset(b.Min.X+sx, b.Min.Y+sy)
			copy(row[dx*4:dx*4+4], src.Pix[si:si+4])
		}
	}
	return dst
}

// flipHorizontalInPlace 在原点对齐的 RGBA 缓冲上原地水平镜像(方向 2)。
// @param img 待翻转图像
func flipHorizontalInPlace(img *image.RGBA) {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	var tmp [4]byte
	for y := range h {
		row := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for l, r := 0, w-1; l < r; l, r = l+1, r-1 {
			li, ri := l*4, r*4
			copy(tmp[:], row[li:li+4])
			copy(row[li:li+4], row[ri:ri+4])
			copy(row[ri:ri+4], tmp[:])
		}
	}
}

// flipVerticalInPlace 在原点对齐的 RGBA 缓冲上原地垂直镜像(方向 4)。
// @param img 待翻转图像
func flipVerticalInPlace(img *image.RGBA) {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	rowBytes := w * 4
	tmp := make([]byte, rowBytes)
	for top, bot := 0, h-1; top < bot; top, bot = top+1, bot-1 {
		topRow := img.Pix[top*img.Stride : top*img.Stride+rowBytes]
		botRow := img.Pix[bot*img.Stride : bot*img.Stride+rowBytes]
		copy(tmp, topRow)
		copy(topRow, botRow)
		copy(botRow, tmp)
	}
}

// rotate180InPlace 在原点对齐的 RGBA 缓冲上原地旋转 180 度(方向 3,等价于水平加垂直翻转)。
// @param img 待旋转图像
func rotate180InPlace(img *image.RGBA) {
	flipVerticalInPlace(img)
	flipHorizontalInPlace(img)
}

// srcCoord 给定目标坐标,返回 EXIF 方向 o 下对应的源坐标(源尺寸 w×h)。
// @param o 方向值[2,8]
// @param dx 目标横坐标
// @param dy 目标纵坐标
// @param w 源宽
// @param h 源高
// @return 源横坐标
// @return 源纵坐标
func srcCoord(o, dx, dy, w, h int) (sx, sy int) {
	switch o {
	case 2: // 水平镜像
		return w - 1 - dx, dy
	case 3: // 旋转 180
		return w - 1 - dx, h - 1 - dy
	case 4: // 垂直镜像
		return dx, h - 1 - dy
	case 5: // 沿主对角线转置
		return dy, dx
	case 6: // 顺时针 90
		return dy, h - 1 - dx
	case 7: // 沿副对角线转置
		return w - 1 - dy, h - 1 - dx
	case 8: // 顺时针 270
		return w - 1 - dy, dx
	default:
		return dx, dy
	}
}
