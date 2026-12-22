// 截图小工具：go run tools_shot.go out.png [x y w h]
package main

import (
	"fmt"
	"image"
	"image/png"
	"os"
	"strconv"
	"syscall"
	"unsafe"
)

var (
	user32 = syscall.NewLazyDLL("user32.dll")
	gdi32  = syscall.NewLazyDLL("gdi32.dll")

	pGetDC          = user32.NewProc("GetDC")
	pReleaseDC      = user32.NewProc("ReleaseDC")
	pGetSystemMetrics = user32.NewProc("GetSystemMetrics")
	pCreateCompatDC = gdi32.NewProc("CreateCompatibleDC")
	pCreateCompatBmp = gdi32.NewProc("CreateCompatibleBitmap")
	pSelectObject   = gdi32.NewProc("SelectObject")
	pBitBlt         = gdi32.NewProc("BitBlt")
	pGetDIBits      = gdi32.NewProc("GetDIBits")
	pDeleteObject   = gdi32.NewProc("DeleteObject")
	pDeleteDC       = gdi32.NewProc("DeleteDC")
)

type BITMAPINFOHEADER struct {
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

func capture(x, y, w, h int) *image.RGBA {
	hdc, _, _ := pGetDC.Call(0)
	defer pReleaseDC.Call(hdc, 0)
	mem, _, _ := pCreateCompatDC.Call(hdc)
	defer pDeleteDC.Call(mem)
	bmp, _, _ := pCreateCompatBmp.Call(hdc, uintptr(w), uintptr(h))
	defer pDeleteObject.Call(bmp)
	pSelectObject.Call(mem, bmp)
	pBitBlt.Call(mem, 0, 0, uintptr(w), uintptr(h), hdc, uintptr(x), uintptr(y), 0x00CC0020)

	bi := BITMAPINFOHEADER{Size: 40, Width: int32(w), Height: -int32(h), Planes: 1, BitCount: 32, Compression: 0}
	buf := make([]byte, w*h*4)
	pGetDIBits.Call(mem, bmp, 0, uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&bi)), 0)

	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < w*h; i++ {
		img.Pix[i*4+0] = buf[i*4+2]
		img.Pix[i*4+1] = buf[i*4+1]
		img.Pix[i*4+2] = buf[i*4+0]
		img.Pix[i*4+3] = 255
	}
	return img
}

func main() {
	out := os.Args[1]
	sw, _, _ := pGetSystemMetrics.Call(0)
	sh, _, _ := pGetSystemMetrics.Call(1)
	x, y, w, h := 0, 0, int(sw), int(sh)
	if len(os.Args) >= 6 {
		x, _ = strconv.Atoi(os.Args[2])
		y, _ = strconv.Atoi(os.Args[3])
		w, _ = strconv.Atoi(os.Args[4])
		h, _ = strconv.Atoi(os.Args[5])
	}
	img := capture(x, y, w, h)
	f, err := os.Create(out)
	if err != nil {
		fmt.Println("create:", err)
		os.Exit(1)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		fmt.Println("encode:", err)
		os.Exit(1)
	}
	fmt.Printf("saved %s (%dx%d)\n", out, w, h)
}
