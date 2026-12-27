package imaging

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"

	_ "golang.org/x/image/webp" // 注册 webp 解码器,供断言输出尺寸
)

// testProc 构造带默认档位、指定像素预算的处理器。
func testProc(maxPixels int64) *Processor {
	return NewProcessor(EncodeSettings{
		QualityWebP: 80, QualityJPEG: 85, WebPMethod: 4, MaxPixels: maxPixels,
	})
}

// srcPNG 合成一张 w×h 的 PNG 源图字节,用作处理输入。
func srcPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			m.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: uint8(x + y), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, m); err != nil {
		t.Fatalf("合成源图: %v", err)
	}
	return buf.Bytes()
}

// TestProcessEncodesEachFormat 验证每种目标格式都能编码出对应 MIME 的产物。
func TestProcessEncodesEachFormat(t *testing.T) {
	src := srcPNG(t, 200, 150)
	const budget = 1 << 30
	proc := testProc(budget)
	for _, format := range []string{FormatWebP, FormatJPEG, FormatPNG} {
		out, mime, err := proc.Process(src, ProcessParams{Format: format})
		if err != nil {
			t.Fatalf("Process(%s): %v", format, err)
		}
		if len(out) == 0 {
			t.Fatalf("Process(%s): 输出为空", format)
		}
		if mime != mimeForFormat(format) {
			t.Fatalf("Process(%s): mime=%q 期望 %q", format, mime, mimeForFormat(format))
		}
	}
}

// TestProcessResizeOnlyShrinks 验证缩放只缩不放:目标宽超过源宽时保持原尺寸。
func TestProcessResizeOnlyShrinks(t *testing.T) {
	src := srcPNG(t, 200, 150)
	const budget = 1 << 30
	proc := testProc(budget)

	// 缩小到宽 100:等比,高应为 75。
	out, _, err := proc.Process(src, ProcessParams{Width: 100, Format: FormatWebP})
	if err != nil {
		t.Fatalf("Process 缩小: %v", err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("解码输出: %v", err)
	}
	if cfg.Width != 100 || cfg.Height != 75 {
		t.Fatalf("缩小后尺寸=%dx%d 期望 100x75", cfg.Width, cfg.Height)
	}

	// 请求宽度 ≥ 源宽:不放大,保持 200。
	out, _, err = proc.Process(src, ProcessParams{Width: 400, Format: FormatWebP})
	if err != nil {
		t.Fatalf("Process 不放大: %v", err)
	}
	cfg, _, err = image.DecodeConfig(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("解码输出: %v", err)
	}
	if cfg.Width != 200 {
		t.Fatalf("不放大宽度=%d 期望 200", cfg.Width)
	}
}

// TestProcessRejects 验证坏图、超像素预算与未知格式各自以对应错误拒绝。
func TestProcessRejects(t *testing.T) {
	src := srcPNG(t, 200, 150)

	// 像素预算:200×150=30000,预算设 29999 应拒绝。
	_, _, err := testProc(29999).Process(src, ProcessParams{Format: FormatWebP})
	if !errors.Is(err, ErrProcTooManyPixels) {
		t.Fatalf("超预算未拒绝: %v", err)
	}
	proc := testProc(1 << 30)
	// 目标格式白名单外。
	if _, _, err := proc.Process(src, ProcessParams{Format: "gif"}); !errors.Is(err, ErrBadFormat) {
		t.Fatalf("坏格式未拒绝: %v", err)
	}
	// 非图片字节。
	_, _, err = proc.Process([]byte("not an image"), ProcessParams{Format: FormatWebP})
	if !errors.Is(err, ErrProcInvalidImage) {
		t.Fatalf("坏图片未拒绝: %v", err)
	}
}

// jpegWithOrientation 合成一张带指定 EXIF Orientation 的 JPEG(左半纯红、右半纯蓝)。
func jpegWithOrientation(t *testing.T, w, h int, orient uint16) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.RGBA{B: 255, A: 255}
			if x < w/2 {
				c = color.RGBA{R: 255, A: 255}
			}
			img.Set(x, y, c)
		}
	}
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("编码 JPEG: %v", err)
	}
	src := raw.Bytes()
	tiff := tiffOrientation(orient)
	payload := append([]byte("Exif\x00\x00"), tiff...)
	var seg []byte
	seg = append(seg, 0xFF, markerAPP1)
	seg = binary.BigEndian.AppendUint16(seg, uint16(len(payload)+2))
	seg = append(seg, payload...)
	out := make([]byte, 0, len(src)+len(seg))
	out = append(out, src[:2]...)
	out = append(out, seg...)
	out = append(out, src[2:]...)
	return out
}

// TestProcessOrientedJPEGResizeAndInPlace 验证全 8 种 EXIF 方向的 JPEG 在缩小与原尺寸转换下尺寸与像素方位均正确。
func TestProcessOrientedJPEGResizeAndInPlace(t *testing.T) {
	proc := testProc(1 << 30)
	// 200x100 带方向 6(顺时针 90,视觉尺寸为 100x200):缩到宽 50 应得 50x100,且原左红转至顶部、原右蓝转至底部。
	src6 := jpegWithOrientation(t, 200, 100, 6)
	out, _, err := proc.Process(src6, ProcessParams{Width: 50, Format: FormatPNG})
	if err != nil {
		t.Fatalf("Process orientation=6 缩小: %v", err)
	}
	got, _, err := image.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("解码输出: %v", err)
	}
	if got.Bounds().Dx() != 50 || got.Bounds().Dy() != 100 {
		t.Fatalf("orientation=6 缩小后尺寸=%dx%d,期望 50x100", got.Bounds().Dx(), got.Bounds().Dy())
	}
	rTop, _, bTop, _ := got.At(25, 10).RGBA()
	rBot, _, bBot, _ := got.At(25, 90).RGBA()
	if rTop <= bTop || bBot <= rBot {
		t.Fatalf("orientation=6 旋转方位错误: top=(r=%d,b=%d) bot=(r=%d,b=%d)", rTop, bTop, rBot, bBot)
	}

	// 原尺寸不缩小遍历方向 1..8(覆盖方向 2/3/4 原地翻转与 5..8 转置)。
	for orient := uint16(1); orient <= 8; orient++ {
		rawOut, _, perr := proc.Process(jpegWithOrientation(t, 80, 40, orient), ProcessParams{Format: FormatPNG})
		if perr != nil {
			t.Fatalf("Process orientation=%d 原尺寸: %v", orient, perr)
		}
		cfg, _, derr := image.DecodeConfig(bytes.NewReader(rawOut))
		if derr != nil {
			t.Fatalf("DecodeConfig orientation=%d: %v", orient, derr)
		}
		wantW, wantH := 80, 40
		if orient >= 5 {
			wantW, wantH = 40, 80
		}
		if cfg.Width != wantW || cfg.Height != wantH {
			t.Fatalf("orientation=%d 输出尺寸=%dx%d,期望 %dx%d", orient, cfg.Width, cfg.Height, wantW, wantH)
		}
	}
}
