//go:build windows

package windows

import (
	"context"
	"errors"
	"fmt"
	"image"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/icodehq/icode-dive/sidecar/internal/desktop"
)

const (
	dwmwaExtendedFrameBounds = 9
	srcCopy                  = 0x00CC0020
	processQueryLimitedInfo  = 0x1000
)

var (
	user32   = syscall.NewLazyDLL("user32.dll")
	gdi32    = syscall.NewLazyDLL("gdi32.dll")
	dwmapi   = syscall.NewLazyDLL("dwmapi.dll")
	kernel32 = syscall.NewLazyDLL("kernel32.dll")

	procGetForegroundWindow        = user32.NewProc("GetForegroundWindow")
	procIsWindowVisible            = user32.NewProc("IsWindowVisible")
	procIsIconic                   = user32.NewProc("IsIconic")
	procGetWindowTextLengthW       = user32.NewProc("GetWindowTextLengthW")
	procGetWindowTextW             = user32.NewProc("GetWindowTextW")
	procGetWindowRect              = user32.NewProc("GetWindowRect")
	procGetWindowThreadProcessId   = user32.NewProc("GetWindowThreadProcessId")
	procGetDpiForWindow            = user32.NewProc("GetDpiForWindow")
	procGetDC                      = user32.NewProc("GetDC")
	procReleaseDC                  = user32.NewProc("ReleaseDC")
	procDwmGetWindowAttribute      = dwmapi.NewProc("DwmGetWindowAttribute")
	procCreateCompatibleDC         = gdi32.NewProc("CreateCompatibleDC")
	procCreateCompatibleBitmap     = gdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject               = gdi32.NewProc("SelectObject")
	procBitBlt                     = gdi32.NewProc("BitBlt")
	procGetDIBits                  = gdi32.NewProc("GetDIBits")
	procDeleteObject               = gdi32.NewProc("DeleteObject")
	procDeleteDC                   = gdi32.NewProc("DeleteDC")
	procOpenProcess                = kernel32.NewProc("OpenProcess")
	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")
	procCloseHandle                = kernel32.NewProc("CloseHandle")
)

type Bridge struct{}

var (
	dpiOnce sync.Once
	dpiErr  error
)

func New() (desktop.Bridge, error) {
	if err := ensureDPIAwareness(); err != nil {
		return nil, err
	}
	return &Bridge{}, nil
}

func ensureDPIAwareness() error {
	dpiOnce.Do(func() {
		setContext := user32.NewProc("SetProcessDpiAwarenessContext")
		if setContext.Find() == nil {
			// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 is -4.
			const perMonitorAwareV2 = ^uintptr(3)
			ok, _, err := setContext.Call(perMonitorAwareV2)
			if ok != 0 {
				return
			}
			if errors.Is(err, syscall.Errno(5)) { // ERROR_ACCESS_DENIED: awareness already set.
				return
			}
			if fallback, fallbackErr := setProcessDPIAware(); fallbackErr == nil && fallback {
				return
			}
			dpiErr = fmt.Errorf("SetProcessDpiAwarenessContext: %w", err)
			return
		}
		ok, err := setProcessDPIAware()
		if err != nil {
			dpiErr = fmt.Errorf("SetProcessDPIAware: %w", err)
			return
		}
		if !ok {
			dpiErr = errors.New("enable DPI awareness failed")
		}
	})
	return dpiErr
}

func setProcessDPIAware() (bool, error) {
	proc := user32.NewProc("SetProcessDPIAware")
	if err := proc.Find(); err != nil {
		return false, err
	}
	ok, _, err := proc.Call()
	if ok == 0 {
		if err == nil {
			err = errors.New("call returned 0")
		}
		return false, err
	}
	return true, nil
}

func (b *Bridge) ActiveWindow(ctx context.Context) (desktop.WindowInfo, error) {
	if err := ctx.Err(); err != nil {
		return desktop.WindowInfo{}, err
	}
	hwnd, _, _ := procGetForegroundWindow.Call()
	if hwnd == 0 {
		return desktop.WindowInfo{}, errors.New("desktop: no active window")
	}
	return windowInfoFromHandle(hwnd)
}

func (b *Bridge) Capture(ctx context.Context, req desktop.CaptureRequest) (desktop.CaptureResult, error) {
	if err := ctx.Err(); err != nil {
		return desktop.CaptureResult{}, err
	}

	var hwnd uintptr
	if strings.TrimSpace(req.WindowID) != "" {
		parsed, err := parseWindowID(req.WindowID)
		if err != nil {
			return desktop.CaptureResult{}, err
		}
		hwnd = parsed
	} else {
		hwnd, _, _ = procGetForegroundWindow.Call()
		if hwnd == 0 {
			return desktop.CaptureResult{}, errors.New("desktop: no active window")
		}
	}

	info, err := windowInfoFromHandle(hwnd)
	if err != nil {
		return desktop.CaptureResult{}, err
	}
	img, err := captureWindowRect(info.Rect)
	if err != nil {
		return desktop.CaptureResult{}, err
	}
	return desktop.CaptureResult{Window: info, Image: img}, nil
}

func (b *Bridge) Execute(ctx context.Context, action desktop.Action) (desktop.ActionResult, error) {
	if err := ctx.Err(); err != nil {
		return desktop.ActionResult{}, err
	}
	return executeAction(ctx, action)
}

// WaitForChange polls captures of the requested window (the active window
// when WindowID is empty) until the thumbnail diff reports a visible change
// or the timeout elapses. The returned Frame is left nil: frame persistence
// and IDs are owned by the store layer, not the bridge.
func (b *Bridge) WaitForChange(ctx context.Context, req desktop.WaitRequest) (desktop.ChangeResult, error) {
	if err := ctx.Err(); err != nil {
		return desktop.ChangeResult{}, err
	}

	timeoutMs := req.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 3000
	}

	baseline, err := b.Capture(ctx, desktop.CaptureRequest{WindowID: req.WindowID})
	if err != nil {
		return desktop.ChangeResult{}, err
	}
	baseThumb := desktop.ThumbnailFromImage(baseline.Image)
	opts := desktop.DefaultDiffOptions()

	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return desktop.ChangeResult{Changed: false}, nil
		}
		wait := 250 * time.Millisecond
		if remaining < wait {
			wait = remaining
		}
		select {
		case <-ctx.Done():
			return desktop.ChangeResult{}, ctx.Err()
		case <-time.After(wait):
		}

		capture, err := b.Capture(ctx, desktop.CaptureRequest{WindowID: req.WindowID})
		if err != nil {
			return desktop.ChangeResult{}, err
		}
		diff := desktop.CompareThumbnails(baseThumb, desktop.ThumbnailFromImage(capture.Image), opts)
		if diff.Changed {
			return desktop.ChangeResult{Changed: true}, nil
		}
	}
}

type winRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type rgbQuad struct {
	Blue     byte
	Green    byte
	Red      byte
	Reserved byte
}

type bitmapInfo struct {
	Header bitmapInfoHeader
	Colors [1]rgbQuad
}

func windowInfoFromHandle(hwnd uintptr) (desktop.WindowInfo, error) {
	if visible, _, _ := procIsWindowVisible.Call(hwnd); visible == 0 {
		return desktop.WindowInfo{}, errors.New("desktop: window is not visible")
	}
	if iconic, _, _ := procIsIconic.Call(hwnd); iconic != 0 {
		return desktop.WindowInfo{}, errors.New("desktop: window is minimized")
	}

	rect, err := windowRect(hwnd)
	if err != nil {
		return desktop.WindowInfo{}, err
	}
	width := int(rect.Right - rect.Left)
	height := int(rect.Bottom - rect.Top)
	if width <= 0 || height <= 0 {
		return desktop.WindowInfo{}, errors.New("desktop: window has invalid dimensions")
	}

	title := windowTitle(hwnd)
	var pid uint32
	_, _, _ = procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))

	dpiScale := 1.0
	if dpi, _, _ := procGetDpiForWindow.Call(hwnd); dpi != 0 {
		dpiScale = float64(dpi) / 96.0
	}

	return desktop.WindowInfo{
		ID:          formatWindowID(hwnd),
		Title:       title,
		ProcessID:   pid,
		ProcessName: processName(pid),
		Rect: desktop.Rect{
			X:      int(rect.Left),
			Y:      int(rect.Top),
			Width:  width,
			Height: height,
		},
		DPIScale: dpiScale,
	}, nil
}

func windowRect(hwnd uintptr) (winRect, error) {
	var rect winRect
	result, _, _ := procDwmGetWindowAttribute.Call(
		hwnd,
		uintptr(dwmwaExtendedFrameBounds),
		uintptr(unsafe.Pointer(&rect)),
		uintptr(unsafe.Sizeof(rect)),
	)
	if result == 0 {
		return rect, nil
	}
	ok, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rect)))
	if ok == 0 {
		return winRect{}, errors.New("desktop: failed to get window rect")
	}
	return rect, nil
}

func windowTitle(hwnd uintptr) string {
	length, _, _ := procGetWindowTextLengthW.Call(hwnd)
	if length == 0 {
		return ""
	}
	buf := make([]uint16, int(length)+1)
	copied, _, _ := procGetWindowTextW.Call(
		hwnd,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if copied == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:int(copied)])
}

func processName(pid uint32) string {
	if pid == 0 {
		return ""
	}
	handle, _, _ := procOpenProcess.Call(processQueryLimitedInfo, 0, uintptr(pid))
	if handle == 0 {
		return ""
	}
	defer procCloseHandle.Call(handle)

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	ok, _, _ := procQueryFullProcessImageNameW.Call(
		handle,
		0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
	)
	if ok == 0 || size == 0 {
		return ""
	}
	return filepath.Base(syscall.UTF16ToString(buf[:size]))
}

func captureWindowRect(rect desktop.Rect) (image.Image, error) {
	width, height := rect.Width, rect.Height
	if width <= 0 || height <= 0 {
		return nil, errors.New("desktop: invalid capture dimensions")
	}
	if width > 16384 || height > 16384 {
		return nil, fmt.Errorf("desktop: capture dimensions too large: %dx%d", width, height)
	}

	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return nil, errors.New("desktop: GetDC failed")
	}
	defer procReleaseDC.Call(0, screenDC)

	memDC, _, _ := procCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		return nil, errors.New("desktop: CreateCompatibleDC failed")
	}
	defer procDeleteDC.Call(memDC)

	bitmap, _, _ := procCreateCompatibleBitmap.Call(screenDC, uintptr(width), uintptr(height))
	if bitmap == 0 {
		return nil, errors.New("desktop: CreateCompatibleBitmap failed")
	}
	defer procDeleteObject.Call(bitmap)

	old, _, _ := procSelectObject.Call(memDC, bitmap)
	defer procSelectObject.Call(memDC, old)

	ok, _, _ := procBitBlt.Call(
		memDC,
		0,
		0,
		uintptr(width),
		uintptr(height),
		screenDC,
		uintptr(rect.X),
		uintptr(rect.Y),
		srcCopy,
	)
	if ok == 0 {
		return nil, errors.New("desktop: BitBlt failed")
	}

	info := bitmapInfo{
		Header: bitmapInfoHeader{
			Size:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
			Width:       int32(width),
			Height:      int32(-height), // top-down DIB
			Planes:      1,
			BitCount:    32,
			Compression: 0, // BI_RGB
		},
	}
	pixels := make([]byte, width*height*4)
	scanLines, _, _ := procGetDIBits.Call(
		memDC,
		bitmap,
		0,
		uintptr(height),
		uintptr(unsafe.Pointer(&pixels[0])),
		uintptr(unsafe.Pointer(&info)),
		0, // DIB_RGB_COLORS
	)
	if scanLines == 0 {
		return nil, errors.New("desktop: GetDIBits failed")
	}

	img, err := bgraToRGBA(pixels, width, height)
	if err != nil {
		return nil, fmt.Errorf("desktop: convert pixels: %w", err)
	}
	return img, nil
}

func formatWindowID(hwnd uintptr) string {
	return fmt.Sprintf("0x%X", hwnd)
}

func parseWindowID(id string) (uintptr, error) {
	trimmed := strings.TrimSpace(id)
	trimmed = strings.TrimPrefix(trimmed, "0x")
	trimmed = strings.TrimPrefix(trimmed, "0X")
	value, err := strconv.ParseUint(trimmed, 16, 64)
	if err != nil || value == 0 {
		return 0, fmt.Errorf("desktop: invalid window id %q", id)
	}
	return uintptr(value), nil
}
