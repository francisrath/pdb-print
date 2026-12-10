package render

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/francisrath/pdb-print/internal/pdfgen"
	"github.com/klippa-app/go-pdfium/enums"
)

var update = flag.Bool("update", false, "rewrite golden PNGs")

func TestSuperfineLayout(t *testing.T) {
	const maxPixels = 1 << 20
	for _, tc := range []struct {
		name       string
		lengthDots int
		wantHeight int
	}{
		{"continuous", 0, 980},
		{"die-cut", 450, 900},
	} {
		t.Run(tc.name, func(t *testing.T) {
			budget := maxPixels
			o := Options{WidthDots: 294, LengthDots: tc.lengthDots, FeedScale: 2, Rotate: "90"}
			rot, w, h, err := layout(50/mmPerPt, 30/mmPerPt, o, &budget, maxPixels)
			if err != nil || rot != enums.FPDF_PAGE_ROTATION_90_CW || w != 294 || h != tc.wantHeight {
				t.Fatalf("layout = rotation %v, %d×%d, %v; want 90°, 294×%d", rot, w, h, err, tc.wantHeight)
			}
		})
	}
	img := image.NewGray(image.Rect(0, 0, 6, 6))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	img.Pix[1*img.Stride+2] = 0
	shift(img, 1, 0.8, 1, 2)
	if img.GrayAt(1, 3).Y != 0 {
		t.Fatal("rotated page offset should move one dot left and two feed dots down")
	}
}

// testPDF builds a one-page PDF of wMM×hMM with a border, a 21×21 QR-like grid
// of 1 mm modules and Helvetica text.
func testPDF(wMM, hMM float64, text string) []byte {
	var c strings.Builder
	fmt.Fprintf(&c, "0 g 0.3 w 0.5 0.5 %.2f %.2f re S\n", wMM-1, hMM-1)
	for y := 0; y < 21; y++ {
		for x := 0; x < 21; x++ {
			if (x*7+y*13+x*y)%3 == 0 || (x < 7 && y < 7 && (x == 0 || y == 0 || x == 6 || y == 6 || (x > 1 && x < 5 && y > 1 && y < 5))) {
				fmt.Fprintf(&c, "%d %d 1 1 re f\n", 2+x, int(hMM)-23+y)
			}
		}
	}
	fmt.Fprintf(&c, "BT /F1 3 Tf 2 2 Td (%s) Tj ET\n", text)
	return pdfgen.Page(wMM, hMM, c.String())
}

func TestRenderGolden(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	tests := []struct {
		name       string
		wMM, hMM   float64
		opt        Options
		wantW, wnH int
	}{
		// Part-DB profile 2: 29×46 portrait, content already rotated by CSS → no rotation.
		{"29x46_portrait_29mm", 29, 46, Options{WidthDots: 306, MediaWidthMM: 29}, 306, 485},
		// Plain landscape label: auto-rotated so the 29 mm side goes across the head.
		{"50x29_landscape_29mm", 50, 29, Options{WidthDots: 306, MediaWidthMM: 29}, 306, 528},
		// Part-DB profile 1: 12×16 lid label.
		{"12x16_portrait_12mm", 12, 16, Options{WidthDots: 106, MediaWidthMM: 12}, 106, 141},
		// Die-cut: fill the printable area exactly (like the qlprint reference).
		{"54x17_diecut", 54, 17, Options{WidthDots: 165, LengthDots: 566, MediaWidthMM: 17}, 165, 566},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pages, err := r.Render(testPDF(tc.wMM, tc.hMM, "AMS1117-3.3"), tc.opt)
			if err != nil {
				t.Fatal(err)
			}
			if len(pages) != 1 {
				t.Fatalf("%d pages", len(pages))
			}
			img := pages[0]
			if img.Bounds().Dx() != tc.wantW || img.Bounds().Dy() != tc.wnH {
				t.Fatalf("size %v, want %dx%d", img.Bounds().Size(), tc.wantW, tc.wnH)
			}
			for _, v := range img.Pix {
				if v != 0 && v != 255 {
					t.Fatalf("non-binary pixel %d", v)
				}
			}
			golden := filepath.Join("testdata", tc.name+".png")
			if *update {
				var b bytes.Buffer
				if err := png.Encode(&b, img); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, b.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			f, err := os.Open(golden)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			want, err := png.Decode(f)
			if err != nil {
				t.Fatal(err)
			}
			if diff := countDiff(img, want); diff != 0 {
				t.Errorf("%d pixels differ from %s (inspect, then -update)", diff, golden)
			}
		})
	}
}

func countDiff(a *image.Gray, b image.Image) int {
	if a.Bounds() != b.Bounds() {
		return a.Bounds().Dx() * a.Bounds().Dy()
	}
	n := 0
	for y := 0; y < a.Bounds().Dy(); y++ {
		for x := 0; x < a.Bounds().Dx(); x++ {
			if g, _, _, _ := b.At(x, y).RGBA(); (g > 0x7fff) != (a.GrayAt(x, y).Y > 127) {
				n++
			}
		}
	}
	return n
}

func TestRotation(t *testing.T) {
	cw0, ccw90 := enums.FPDF_PAGE_ROTATION_NONE, enums.FPDF_PAGE_ROTATION_270_CW
	tests := []struct {
		rot          string
		w, h, medium float64
		want         enums.FPDF_PAGE_ROTATION
	}{
		{"auto", 29, 46, 29, cw0},
		{"auto", 46, 29, 29, ccw90},
		{"", 29.3, 90, 29, cw0},
		{"auto", 29, 29, 29, cw0},    // square: both match, leave it
		{"auto", 50, 30, 62, ccw90},  // no match: long side along tape
		{"auto", 62, 100, 62, cw0},   // width matches although it's the short side
		{"auto", 100, 62, 62, ccw90}, // height matches
		{"90", 29, 46, 29, enums.FPDF_PAGE_ROTATION_90_CW},
	}
	for _, tc := range tests {
		got, err := rotation(tc.rot, tc.w, tc.h, tc.medium)
		if err != nil || got != tc.want {
			t.Errorf("rotation(%q, %v×%v on %v) = %v, %v; want %v", tc.rot, tc.w, tc.h, tc.medium, got, err, tc.want)
		}
	}
	if _, err := rotation("45", 1, 1, 1); err == nil {
		t.Error("45° accepted")
	}
}

func TestCheckSize(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	tests := []struct {
		name          string
		wMM, hMM      float64
		mediaW, media float64 // media width, die-cut length (0 = continuous)
		ok            bool
	}{
		{"29x46 on 29 mm", 29, 46, 29, 0, true},
		{"50x29 rotated onto 29 mm", 50, 29, 29, 0, true},
		{"12x16 lid label on 29 mm", 12, 16, 29, 0, false},
		{"62 mm label on 29 mm", 62, 100, 29, 0, false},
		{"54x17 on 17x54 die-cut", 54, 17, 17, 54, true},
		{"29x90 label on 17x54 die-cut", 29, 90, 17, 54, false},
		{"17x40 on 17x54 die-cut (too short)", 17, 40, 17, 54, false},
	}
	for _, tc := range tests {
		_, err := r.Render(testPDF(tc.wMM, tc.hMM, "x"), Options{WidthDots: 165, LengthDots: 100,
			MediaWidthMM: tc.mediaW, MediaLengthMM: tc.media, CheckSize: true})
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrSize)) {
			t.Errorf("%s: %v", tc.name, err)
		}

	}
}

func TestPixelBudget(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.maxPixels = 306 * 400 // less than one 29x46 page (306x485)
	_, err = r.Render(testPDF(29, 46, "x"), Options{WidthDots: 306, MediaWidthMM: 29})
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("over budget: %v", err)
	}
	// each page fits, the total doesn't: the budget is per PDF, not per page
	r.maxPixels = 306 * 485 * 2
	three := pdfgen.Pages(29, 46, "0 g 1 1 5 5 re f", "0 g 1 1 5 5 re f", "0 g 1 1 5 5 re f")
	if _, err := r.Render(three, Options{WidthDots: 306, MediaWidthMM: 29}); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("multi-page over budget: %v", err)
	}
	r.maxPixels = MaxPixels
	if _, err := r.Render(testPDF(29, 46, "x"), Options{WidthDots: 306, MediaWidthMM: 29}); err != nil {
		t.Errorf("within budget: %v", err)
	}
	pages, err := r.Render(three, Options{WidthDots: 306, MediaWidthMM: 29})
	if err != nil || len(pages) != 3 {
		t.Errorf("three pages within budget: %d, %v", len(pages), err)
	}
}

func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	small := filepath.Join(dir, "small.pdf")
	if err := os.WriteFile(small, testPDF(29, 46, "x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := ReadFile(small); err != nil || !bytes.HasPrefix(b, []byte("%PDF-")) {
		t.Errorf("small: %v", err)
	}
	big := filepath.Join(dir, "big.pdf")
	if err := os.WriteFile(big, make([]byte, MaxPDFBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(big); err == nil {
		t.Error("oversized file accepted")
	}
}

// The test card's text must stay inside the label even for the widest glyphs: render it
// and check the strip just inside the right border stays white.
func TestTestCardTextFitsRendered(t *testing.T) {
	r, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	card := pdfgen.TestCard(29, 90, []string{"WWWWWWWWWWWWWWWWWWWW", "MMMMMMMMMMMMMMMMMMMMMMMMM"})
	pages, err := r.Render(card, Options{WidthDots: 306, MediaWidthMM: 29})
	if err != nil {
		t.Fatal(err)
	}
	img := pages[0]
	k := 306.0 / 29 // dots per mm
	// columns 26.6–27.6 mm: right of any text margin (3 + 29-5.5 = 26.5 mm), left of the border
	// line at 28 mm; rows below the top ruler and above the bottom border
	for y := int(4 * k); y < img.Bounds().Dy()-int(1.3*k); y++ {
		for x := int(26.6 * k); x <= int(27.6*k); x++ {
			if img.GrayAt(x, y).Y < 128 {
				t.Fatalf("text reaches the border at (%d,%d)", x, y)
			}
		}
	}
}

func TestCompilationCache(t *testing.T) {
	if cacheDir() == "" {
		t.Skip("interpreter platform: no compilation cache")
	}
	dir := t.TempDir()
	golden := filepath.Join("testdata", "29x46_portrait_29mm.png")
	renderWith := func(wantCache bool) {
		t.Helper()
		r, err := newRenderer(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if wantCache && r.cache == nil {
			t.Fatal("started without the compilation cache")
		}
		pages, err := r.Render(testPDF(29, 46, "AMS1117-3.3"), Options{WidthDots: 306, MediaWidthMM: 29})
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(golden)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		want, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		if diff := countDiff(pages[0], want); diff != 0 {
			t.Errorf("%d pixels differ from %s", diff, golden)
		}
	}
	cacheFiles := func() []string {
		var files []string
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				files = append(files, p)
			}
			return nil
		})
		return files
	}

	renderWith(true) // cold: compiles and fills the cache
	files := cacheFiles()
	if len(files) == 0 {
		t.Fatal("no cache files written")
	}
	valid, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	renderWith(true) // warm: loads from the cache

	// A corrupt cache must not stop rendering.
	for _, f := range files {
		if err := os.WriteFile(f, []byte("garbage"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	renderWith(false)

	// Nor a tampered entry that makes wazero's loader panic: the valid header
	// ("WAZEVO", version) with no functions, an empty executable and a source map.
	hdr := 6 + 1 + int(valid[6])
	tampered := append(append([]byte{}, valid[:hdr]...), 0, 0, 0, 0) // 0 functions
	tampered = append(tampered, make([]byte, 8)...)                  // executable length 0
	tampered = append(tampered, 1, 1, 0, 0, 0, 0, 0, 0, 0)           // source map present, length 1
	renderWith(true)                                                 // refill: the corrupt cache was wiped
	files = cacheFiles()
	if len(files) == 0 {
		t.Fatal("no cache files written")
	}
	for _, f := range files {
		if err := os.WriteFile(f, tampered, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	renderWith(false)
}

// A Windows service (and pdb-printw.exe) has no stdout or stderr: PDFium must not need them.
func TestNewWithoutStdio(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "stdio")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close() // an unusable handle, like a service's
	out, errOut := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = f, f
	defer func() { os.Stdout, os.Stderr = out, errOut }()
	r, err := newRenderer(t.TempDir())
	if err != nil {
		t.Fatalf("renderer without stdio: %v", err)
	}
	r.Close()
}

// A page that matches the media renders at the whole media's dots (1:1); one that doesn't (only
// with CheckSize off) is fitted to the print area.
func TestLayoutOneToOne(t *testing.T) {
	o := Options{WidthDots: 343, FitWidthDots: 306, MediaWidthMM: 29}
	for _, tc := range []struct {
		wMM, hMM float64
		w, h     int
	}{
		{29, 46, 343, 544}, // 1:1, the edges trimmed later
		{46, 29, 343, 544}, // turned
		{12, 16, 306, 408}, // scaled: the print area, aspect kept
	} {
		budget := 1 << 30
		if _, w, h, err := layout(tc.wMM/mmPerPt, tc.hMM/mmPerPt, o, &budget, budget); err != nil || w != tc.w || h != tc.h {
			t.Errorf("%gx%g: %d×%d %v, want %d×%d", tc.wMM, tc.hMM, w, h, err, tc.w, tc.h)
		}
	}
	die := Options{WidthDots: 201, LengthDots: 638, FitWidthDots: 165, FitLengthDots: 566, MediaWidthMM: 17, MediaLengthMM: 54}
	for _, tc := range []struct {
		wMM, hMM float64
		w, h     int
	}{{17, 54, 201, 638}, {29, 90, 165, 566}} {
		budget := 1 << 30
		if _, w, h, err := layout(tc.wMM/mmPerPt, tc.hMM/mmPerPt, die, &budget, budget); err != nil || w != tc.w || h != tc.h {
			t.Errorf("die-cut %gx%g: %d×%d %v, want %d×%d", tc.wMM, tc.hMM, w, h, err, tc.w, tc.h)
		}
	}
}

// On any-size media (receipt paper) a page that fits the print area prints at true size, its long
// side across when that fits, even with CheckSize on; one that matches the paper is 1:1 as usual.
func TestLayoutAnySize(t *testing.T) {
	paper := Options{WidthDots: 640, FitWidthDots: 576, MediaWidthMM: 80, CheckSize: true, AnySize: true}
	for _, tc := range []struct {
		name     string
		rotate   string
		wMM, hMM float64
		rot      enums.FPDF_PAGE_ROTATION
		w, h     int
	}{
		{"portrait label: long side across", "", 29, 46, enums.FPDF_PAGE_ROTATION_270_CW, 368, 232},
		{"landscape label", "", 46, 29, enums.FPDF_PAGE_ROTATION_NONE, 368, 232},
		{"long label: short side across", "", 29, 84, enums.FPDF_PAGE_ROTATION_NONE, 232, 672},
		{"print-area width", "", 72, 40, enums.FPDF_PAGE_ROTATION_NONE, 576, 320},
		{"paper width: 1:1", "", 80, 50, enums.FPDF_PAGE_ROTATION_NONE, 640, 400},
		{"fixed rotation kept", "0", 29, 46, enums.FPDF_PAGE_ROTATION_NONE, 232, 368},
	} {
		o := paper
		o.Rotate = tc.rotate
		budget := 1 << 30
		rot, w, h, err := layout(tc.wMM/mmPerPt, tc.hMM/mmPerPt, o, &budget, budget)
		if err != nil || rot != tc.rot || w != tc.w || h != tc.h {
			t.Errorf("%s: rot %d %d×%d %v, want rot %d %d×%d", tc.name, rot, w, h, err, tc.rot, tc.w, tc.h)
		}
	}
	budget := 1 << 30
	if _, _, _, err := layout(100/mmPerPt, 90/mmPerPt, paper, &budget, budget); !errors.Is(err, ErrSize) {
		t.Errorf("100×90 on 80 mm paper: %v, want ErrSize", err)
	}
	// The budget is charged for the raster padded to the paper width, not just the page's own dots.
	budget = 640 * 1000
	if _, _, _, err := layout(1/mmPerPt, 200/mmPerPt, paper, &budget, budget); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("1×200 mm page with budget for 1000 padded rows: %v, want too large", err)
	}
	// A page scaled to the print area is padded too, and charged for that.
	scaled := paper
	scaled.CheckSize = false
	budget = 640 * 864
	if _, w, _, err := layout(100/mmPerPt, 150/mmPerPt, scaled, &budget, budget); err != nil || w != 576 || budget != 0 {
		t.Errorf("100×150 mm scaled: width %d, budget left %d, %v; want 576, 0", w, budget, err)
	}
	img := image.NewGray(image.Rect(0, 0, 2, 1))
	if got := pad(img, paper); got.Bounds().Dx() != 640 || got.Pix[319] != 0 || got.Pix[0] != 255 {
		t.Errorf("pad: width %d, pix[319] %d, pix[0] %d", got.Bounds().Dx(), got.Pix[319], got.Pix[0])
	}
}
