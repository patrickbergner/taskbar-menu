//go:build windows

package main

import (
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"
)

func TestIsImageFile(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{`C:\icons\logo.png`, true},
		{`C:\icons\logo.SVG`, true}, // case-insensitive
		{`C:\a\b.jpeg`, true},
		{`photo.avif`, true},
		{`pic.webp`, true},
		{`C:\Windows\System32\imageres.dll`, false},
		{`app.exe`, false},
		{`favorites.ico`, false}, // .ico stays on the extraction path
		{`C:\no\extension`, false},
		{``, false},
	}
	for _, c := range cases {
		if got := isImageFile(c.in); got != c.want {
			t.Errorf("isImageFile(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// fitBox is the whole answer to "non-square images must not be squashed": the
// scaled box keeps the source aspect ratio and is centered.
func TestFitBox(t *testing.T) {
	cases := []struct {
		sw, sh, size     int32
		w, h, offX, offY int32
	}{
		{32, 32, 32, 32, 32, 0, 0}, // exact
		{16, 16, 32, 32, 32, 0, 0}, // upscaled square
		{64, 64, 32, 32, 32, 0, 0}, // downscaled square
		{40, 10, 32, 32, 8, 0, 12}, // wide: full width, letterboxed top/bottom
		{10, 40, 32, 8, 32, 12, 0}, // tall: full height, pillarboxed left/right
		{100, 50, 16, 16, 8, 0, 4}, // wide at a small size
		{0, 0, 32, 32, 32, 0, 0},   // degenerate: fill
	}
	for _, c := range cases {
		w, h, offX, offY := fitBox(c.sw, c.sh, c.size)
		if w != c.w || h != c.h || offX != c.offX || offY != c.offY {
			t.Errorf("fitBox(%d,%d,%d) = (w=%d h=%d ox=%d oy=%d), want (w=%d h=%d ox=%d oy=%d)",
				c.sw, c.sh, c.size, w, h, offX, offY, c.w, c.h, c.offX, c.offY)
		}
		// The scaled box must sit fully inside the square, or the copy would run
		// past the buffer.
		if offX < 0 || offY < 0 || offX+w > c.size || offY+h > c.size {
			t.Errorf("fitBox(%d,%d,%d) box escapes the square", c.sw, c.sh, c.size)
		}
	}
}

func TestPackSizeF(t *testing.T) {
	// width in the low 32 bits, height in the high 32 bits.
	got := packSizeF(32, 16)
	wantLo := uint32(0x42000000) // 32.0f
	wantHi := uint32(0x41800000) // 16.0f
	if uint32(got) != wantLo || uint32(got>>32) != wantHi {
		t.Errorf("packSizeF(32,16) = %#016x, want lo=%#x hi=%#x", got, wantLo, wantHi)
	}
}

// comSetup pins the goroutine to one OS thread and initializes COM on it, which
// every WIC/Direct2D call in these tests needs.
func comSetup(t *testing.T) {
	t.Helper()
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	coInitialize()
}

// writePNG saves img as a PNG and returns its path.
func writePNG(t *testing.T, img image.Image) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.png")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
	return p
}

// alphaAt reads the alpha of pixel (x,y) from a size x size BGRA buffer.
func alphaAt(buf []byte, size, x, y int32) byte { return buf[(y*size+x)*4+3] }

// redAt reads the red channel of pixel (x,y).
func redAt(buf []byte, size, x, y int32) byte { return buf[(y*size+x)*4+2] }

// A PNG opaque only in its top-left quarter must come back opaque top-left and
// transparent bottom-right -- which pins decoding, the alpha channel, and the
// top-down orientation all at once. A flipped image would fail bottom-right.
func TestRenderRasterOrientationAndAlpha(t *testing.T) {
	comSetup(t)

	const src = 16
	img := image.NewNRGBA(image.Rect(0, 0, src, src))
	for y := 0; y < src; y++ {
		for x := 0; x < src; x++ {
			if x < src/2 && y < src/2 {
				img.Set(x, y, color.NRGBA{R: 255, A: 255}) // opaque red
			} // else left zero: transparent
		}
	}
	path := writePNG(t, img)

	const size = 32
	buf, ok := renderRaster(path, size)
	if !ok {
		t.Fatal("renderRaster failed on a PNG")
	}
	if len(buf) != size*size*4 {
		t.Fatalf("buffer is %d bytes, want %d", len(buf), size*size*4)
	}

	if a := alphaAt(buf, size, size/4, size/4); a < 200 {
		t.Errorf("top-left should be opaque, alpha=%d", a)
	}
	if r := redAt(buf, size, size/4, size/4); r < 200 {
		t.Errorf("top-left should be red, red=%d", r)
	}
	if a := alphaAt(buf, size, size*3/4, size*3/4); a > 50 {
		t.Errorf("bottom-right should be transparent, alpha=%d", a)
	}
}

// A wide, fully opaque image must be scaled to the full width and centered
// vertically with transparent bands above and below -- not stretched to fill the
// square. This is the "non-square images are squashed" regression.
func TestRenderRasterLetterboxesWideImage(t *testing.T) {
	comSetup(t)

	img := image.NewNRGBA(image.Rect(0, 0, 40, 10))
	for y := 0; y < 10; y++ {
		for x := 0; x < 40; x++ {
			img.Set(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	path := writePNG(t, img)

	const size = 32
	buf, ok := renderRaster(path, size)
	if !ok {
		t.Fatal("renderRaster failed")
	}
	// fitBox(40,10,32) -> h=8, offY=12: opaque band is rows 12..19.
	if a := alphaAt(buf, size, size/2, 2); a > 50 {
		t.Errorf("top band should be transparent, alpha=%d", a)
	}
	if a := alphaAt(buf, size, size/2, size/2); a < 200 {
		t.Errorf("middle band should be opaque, alpha=%d", a)
	}
	if a := alphaAt(buf, size, size/2, 29); a > 50 {
		t.Errorf("bottom band should be transparent, alpha=%d", a)
	}
}

// End to end through the icon cache: a PNG icon must yield a real HICON, not the
// generic fallback, and be cached per size.
func TestImageIconFromPNG(t *testing.T) {
	comSetup(t)
	defer purgeIcons()

	img := image.NewNRGBA(image.Rect(0, 0, 24, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 24; x++ {
			img.Set(x, y, color.NRGBA{G: 200, A: 255})
		}
	}
	path := writePNG(t, img)

	h := iconFor(path, 0, 32)
	if h == 0 {
		t.Fatal("no icon handle for a PNG")
	}
	if h == genericIcon() {
		t.Fatal("PNG fell back to the generic icon")
	}
	if h2 := iconFor(path, 0, 32); h2 != h {
		t.Error("repeated iconFor for a PNG must hit the cache")
	}
}

func TestImageIconMissingFileFallsBack(t *testing.T) {
	comSetup(t)
	if buf, ok := renderRaster(`C:\definitely\not\here.png`, 32); ok || buf != nil {
		t.Error("a missing image must fail, not return pixels")
	}
	if h := imageIcon(`C:\definitely\not\here.png`, 32); h != 0 {
		t.Error("imageIcon on a missing file must return 0 so iconFor falls back")
	}
}

// SVG goes through the Direct2D path, which is the part most sensitive to a
// wrong COM vtable offset. A filled square must come back opaque.
func TestRenderSVGSquare(t *testing.T) {
	comSetup(t)
	skipSVGUnlessAMD64(t)

	svg := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10">` +
		`<rect x="0" y="0" width="10" height="10" fill="#ff0000"/></svg>`
	path := filepath.Join(t.TempDir(), "square.svg")
	if err := os.WriteFile(path, []byte(svg), 0o644); err != nil {
		t.Fatal(err)
	}

	const size = 32
	buf, ok := renderSVG(path, size)
	if !ok {
		t.Fatal("renderSVG failed -- check the Direct2D vtable offsets")
	}
	if a := alphaAt(buf, size, size/2, size/2); a < 200 {
		t.Errorf("center of a filled SVG should be opaque, alpha=%d", a)
	}
	if r := redAt(buf, size, size/2, size/2); r < 200 {
		t.Errorf("center of a red SVG should be red, red=%d", r)
	}
}

// A 2:1 SVG rendered into a square viewport must be letterboxed by Direct2D's
// default preserveAspectRatio, not stretched.
func TestRenderSVGLetterboxes(t *testing.T) {
	comSetup(t)
	skipSVGUnlessAMD64(t)

	svg := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20 10">` +
		`<rect x="0" y="0" width="20" height="10" fill="#00ff00"/></svg>`
	path := filepath.Join(t.TempDir(), "wide.svg")
	if err := os.WriteFile(path, []byte(svg), 0o644); err != nil {
		t.Fatal(err)
	}

	const size = 32
	buf, ok := renderSVG(path, size)
	if !ok {
		t.Fatal("renderSVG failed")
	}
	// 2:1 into 32x32 meets at width 32, height 16, centered: opaque rows ~8..23.
	if a := alphaAt(buf, size, size/2, 2); a > 50 {
		t.Errorf("top band should be transparent, alpha=%d", a)
	}
	if a := alphaAt(buf, size, size/2, size/2); a < 200 {
		t.Errorf("middle band should be opaque, alpha=%d", a)
	}
	if a := alphaAt(buf, size, size/2, 30); a > 50 {
		t.Errorf("bottom band should be transparent, alpha=%d", a)
	}
}

// The size a document gives itself must not matter: an icon-sized piece of its
// top left corner is what one with a width and height used to come out as, and
// that is empty for most drawings.
func TestRenderSVGIgnoresTheDocumentsOwnSize(t *testing.T) {
	comSetup(t)
	skipSVGUnlessAMD64(t)

	const size = 32
	const circle = `><circle cx="128" cy="128" r="126" fill="#ff0000"/></svg>`
	for _, attrs := range []string{
		`viewBox="0 0 256 256"`,
		`viewBox="0 0 256 256" width="256" height="256"`,
		`viewBox="0 0 256 256" width="24px" height="24px"`,
		`viewBox="0 0 256 256" width="100%" height="100%"`,
		`viewBox="0 0 256 256" width="3in"`,
		`width="256" height="256"`,
	} {
		path := filepath.Join(t.TempDir(), "circle.svg")
		mustWrite(t, path, `<?xml version="1.0"?><!-- drawn --><svg xmlns="http://www.w3.org/2000/svg" `+attrs+circle)
		buf, ok := renderSVG(path, size)
		if !ok {
			t.Errorf("%s: renderSVG failed", attrs)
			continue
		}
		for _, p := range []struct {
			x, y   int32
			opaque bool
		}{
			{size / 2, size / 2, true},
			{size / 2, 1, true}, {size / 2, size - 2, true}, {1, size / 2, true}, {size - 2, size / 2, true},
			{0, 0, false}, {size - 1, 0, false}, {0, size - 1, false}, {size - 1, size - 1, false},
		} {
			if a := alphaAt(buf, size, p.x, p.y); (a > 127) != p.opaque {
				t.Errorf("%s: alpha at %d,%d is %d, want opaque=%v", attrs, p.x, p.y, a, p.opaque)
			}
		}
	}
}

func TestSVGSize(t *testing.T) {
	cases := []struct {
		doc  string
		w, h float64
		ok   bool
	}{
		{`<svg viewBox="0 0 20 10"/>`, 20, 10, true},
		{`<svg viewBox="-5,-5,20,10"/>`, 20, 10, true},
		{`<svg width="256" height="128"/>`, 256, 128, true},
		{`<svg width=" 1in " height="72pt" viewBox="0 0 1 1"/>`, 96, 96, true},
		{`<svg width="40" viewBox="0 0 20 10"/>`, 40, 20, true},
		{`<svg width="100%" height="40" viewBox="0 0 20 10"/>`, 80, 40, true},
		{`<svg width="2em" height="2em" viewBox="0 0 20 10"/>`, 20, 10, true},
		{"<?xml version=\"1.0\" encoding=\"iso-8859-1\"?>\n<!DOCTYPE svg [ <!ENTITY ns \"http://x\"> ]>\n<!-- <svg width=\"1\"> -->\n<s:svg xmlns:s=\"&ns;\" width=\"7\" height=\"8\">", 7, 8, true},
		{`<svg width="100%" height="100%"/>`, 0, 0, false},
		{`<svg width="0" height="0"/>`, 0, 0, false},
		{`<svg width="-3" height="NaN" viewBox="0 0 x y"/>`, 0, 0, false},
		{`<svg/>`, 0, 0, false},
		{`not an SVG`, 0, 0, false},
	}
	for _, c := range cases {
		w, h, ok := svgSize([]byte(c.doc))
		if ok != c.ok || ok && (math.Abs(w-c.w) > 1e-9 || math.Abs(h-c.h) > 1e-9) {
			t.Errorf("svgSize(%s) = %v x %v, %v; want %v x %v, %v", c.doc, w, h, ok, c.w, c.h, c.ok)
		}
	}
}

// Windows writes the result of a COM call to the address it was given, while a
// goroutine stack moves when it has to grow. So what comCall is given must not
// be on the stack, or the result is lost whenever the stack grows inside it. A
// goroutine starts with a small stack; trying one depth after the other gets it
// to grow at every point there is.
func TestComCallSurvivesAGrowingStack(t *testing.T) {
	const depths = 1500
	lost := make(chan int)
	go func() {
		// Never unlocked, so the thread ends with this goroutine. The other tests
		// need theirs in a different COM mode than the one that lets a factory be
		// used from many threads.
		runtime.LockOSThread()
		procCoInitializeEx.Call(0, 0)
		factory := wicFactory()
		if factory == nil {
			lost <- -1
			return
		}
		defer release(factory)
		n := 0
		for depth := range depths {
			result := make(chan unsafe.Pointer)
			go func() {
				var got unsafe.Pointer
				atStackDepth(depth, func() { got = comQI(factory, &iidWICImagingFactory) })
				result <- got
			}()
			if got := <-result; got == nil {
				n++
			} else {
				release(got)
			}
		}
		lost <- n
	}()
	switch n := <-lost; {
	case n < 0:
		t.Skip("no imaging factory here")
	case n > 0:
		t.Errorf("the result was lost at %d of %d stack depths", n, depths)
	}
}

// atStackDepth calls f below n small stack frames.
//
//go:noinline
func atStackDepth(n int, f func()) byte {
	var frame [40]byte
	if n == 0 {
		f()
		return 0
	}
	frame[n%len(frame)] = atStackDepth(n-1, f)
	return frame[(n+1)%len(frame)]
}

// skipSVGUnlessAMD64 skips the Direct2D tests where renderSVG declines by
// design; see the comment on renderSVG.
func skipSVGUnlessAMD64(t *testing.T) {
	t.Helper()
	if runtime.GOARCH != "amd64" {
		t.Skipf("SVG icons are amd64-only, running on %s", runtime.GOARCH)
	}
}
