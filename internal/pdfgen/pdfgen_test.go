package pdfgen

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/boombuler/barcode/qr"
)

// A long line is shrunk to fit the card's width, down to minTextMM, then shortened.
func TestTestCardLinesFit(t *testing.T) {
	long := "v0.0.0-20261027104429-2e18cb8f1a2b+dirty"
	for _, tc := range []struct {
		w   float64
		cut bool
	}{{29, true}, {62, false}} {
		pdf := string(TestCard(tc.w, 90, []string{"pdb-print test", long}))
		m := textRe.FindAllStringSubmatch(pdf, -1)
		if len(m) != 3 || m[0][4] != "TOP" {
			t.Fatalf("%v mm: text: %v", tc.w, m)
		}
		short, _ := strconv.ParseFloat(m[1][1], 64)
		shrunk, _ := strconv.ParseFloat(m[2][1], 64)
		if shrunk >= short || shrunk < minTextMM {
			t.Errorf("%v mm: long line at %v mm, first at %v", tc.w, shrunk, short)
		}
		if w := shrunk * textWidthEm(m[2][4]); w > tc.w-5.5 {
			t.Errorf("%v mm: long line %.1f mm wide", tc.w, w)
		}
		if cut := strings.HasSuffix(m[2][4], "..."); cut != tc.cut {
			t.Errorf("%v mm: %q cut %v, want %v", tc.w, m[2][4], cut, tc.cut)
		}
	}
}

func TestTextWidthEm(t *testing.T) {
	// values from Helvetica.afm: W 944, i 222, space 278
	if got := textWidthEm("Wi "); got != 1.444 {
		t.Errorf("textWidthEm = %v", got)
	}
	if textWidthEm("é") != textWidthEm("?") {
		t.Error("non-ASCII should measure as '?'")
	}
}

// The test card marks its top edge so an upside-down print is obvious.
func TestTestCardMarksTop(t *testing.T) {
	pdf := string(TestCard(29, 40, []string{"pdb-print test"}))
	top := regexp.MustCompile(`Td \(TOP\) Tj`).FindStringIndex(pdf)
	first := regexp.MustCompile(`Td \(pdb-print test\) Tj`).FindStringIndex(pdf)
	if top == nil || first == nil || top[0] > first[0] {
		t.Fatalf("TOP not drawn above the text lines:\n%s", pdf)
	}
	if !regexp.MustCompile(`m [0-9.]+ [0-9.]+ l [0-9.]+ [0-9.]+ l h f`).MatchString(pdf) {
		t.Error("no filled arrow next to TOP")
	}
}

var rectRe = regexp.MustCompile(`([0-9.]+) ([0-9.]+) ([0-9.]+) ([0-9.]+) re f`)

// section returns the content between "% name" and the next "% end".
func section(t *testing.T, pdf, name string) string {
	t.Helper()
	i := strings.Index(pdf, "% "+name+"\n")
	if i < 0 {
		t.Fatalf("no %s section", name)
	}
	return pdf[i : i+strings.Index(pdf[i:], "% end\n")]
}

func TestPartLabelFits(t *testing.T) {
	for _, sz := range [][2]float64{{102, 102}, {102, 152}, {57, 32}, {102, 51}} {
		w, h := sz[0], sz[1]
		pdf := string(PartLabel(w, h, "AMS1117-3.3 LDO regulator", "P-000032", "https://partdb.example.org/en/part/32", "P-000032", "2/5"))
		for _, m := range rectRe.FindAllStringSubmatch(pdf, -1) {
			x, _ := strconv.ParseFloat(m[1], 64)
			y, _ := strconv.ParseFloat(m[2], 64)
			rw, _ := strconv.ParseFloat(m[3], 64)
			rh, _ := strconv.ParseFloat(m[4], 64)
			if x < 0 || y < 0 || x+rw > w+0.001 || y+rh > h+0.001 {
				t.Errorf("%vx%v: rect %v outside the label", w, h, m[0])
			}
		}
		// every dark QR module is drawn, nothing else: the drawn area is modules × module²
		code, _ := qr.Encode("https://partdb.example.org/en/part/32", qr.M, qr.Auto)
		dark := 0
		b := code.Bounds()
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				if r, _, _, _ := code.At(x, y).RGBA(); r == 0 {
					dark++
				}
			}
		}
		var area, mod float64
		for i, m := range rectRe.FindAllStringSubmatch(section(t, pdf, "qr"), -1) {
			rw, _ := strconv.ParseFloat(m[3], 64)
			rh, _ := strconv.ParseFloat(m[4], 64)
			if i == 0 {
				mod = rh
			}
			area += rw * rh
		}
		if mod < 0.3 || math.Abs(area-float64(dark)*mod*mod) > 0.01*area {
			t.Errorf("%vx%v: QR area %.2f mm², want %d modules of %.3f mm", w, h, area, dark, mod)
		}
		if bars := rectRe.FindAllString(section(t, pdf, "code128"), -1); len(bars) < 10 {
			t.Errorf("%vx%v: %d Code 128 bars", w, h, len(bars))
		}
		if !strings.Contains(pdf, "(2/5) Tj") {
			t.Errorf("%vx%v: no tag", w, h)
		}
	}
}

func TestTestCardTag(t *testing.T) {
	if pdf := string(TestCardTagged(102, 102, []string{"pdb-print test"}, "1/5")); !strings.Contains(pdf, "(1/5) Tj") {
		t.Error("no tag on the test card")
	}
}

func TestTestCardsTagged(t *testing.T) {
	pdf := string(TestCardsTagged(102, 102, []string{"batch"}, "3a/5", "3b/5"))
	if strings.Count(pdf, "/Type /Page ") != 2 || !strings.Contains(pdf, "(3a/5) Tj") || !strings.Contains(pdf, "(3b/5) Tj") {
		t.Errorf("want two pages tagged 3a and 3b")
	}
}

// The border sits 1 mm inside the card, so a label a little smaller than its nominal size
// (a 4" roll is 101.6 mm, the card 102 mm) or ±1 mm of feed tolerance doesn't cut it off.
func TestTestCardBorderInset(t *testing.T) {
	pdf := string(TestCard(102, 102, []string{"pdb-print test"}))
	if !strings.Contains(pdf, "1.00 1.00 100.00 100.00 re S") {
		t.Errorf("border not 1 mm inside:\n%.300s", pdf[strings.Index(pdf, "re S")-60:])
	}
}

var textRe = regexp.MustCompile(`/F1 ([0-9.]+) Tf ([0-9.]+) ([0-9.]+) Td \(([^)]*)\) Tj`)

// Test card text is never smaller than minTextMM and never runs past the card: lines are shortened or
// left out instead (issue #63: 1 mm text on 12 mm tape was unreadable). Narrow cards run along the label.
func TestTestCardTextSize(t *testing.T) {
	lines := []string{"pdb-print test", "PT-P750W", "tze-12", "70 dots", "v0.0.0-20261027104429-2e18cb8f1a2b+dirty"}
	for _, tc := range []struct {
		w, h  float64
		along bool
		tag   string
	}{
		{9.88, 0, true, "1/5"}, {7.06, 0, true, "1/5"}, {4.5, 0, true, "1/5"}, {18.06, 0, true, "1/5"},
		{12, 22, true, "1/5"}, {17, 54, true, "1/5"}, {12, 18, true, "(((("}, {29, 0, false, "1/5"},
		{62, 0, false, "1/5"}, {54, 17, false, "1/5"}, {102, 152, false, "1/5"}, {12, 12, false, "1/5"},
		{8, 8, false, ""},
	} {
		h := tc.h
		if h == 0 { // continuous
			h = TestCardLength(tc.w, lines, tc.tag)
		}
		pdf := string(TestCardTagged(tc.w, h, lines, tc.tag))
		if got := strings.Contains(pdf, "q 0 -1 1 0 0 "); got != tc.along {
			t.Errorf("%vx%v: turned %v, want %v", tc.w, h, got, tc.along)
		}
		cardW := tc.w // the card's own width: its length when it is turned
		if tc.along {
			cardW = h
		}
		for _, m := range textRe.FindAllStringSubmatch(pdf, -1) {
			fs, _ := strconv.ParseFloat(m[1], 64)
			x, _ := strconv.ParseFloat(m[2], 64)
			if fs < minTextMM {
				t.Errorf("%vx%v: %q at %.2f mm", tc.w, h, m[4], fs)
			}
			s := strings.NewReplacer(`\(`, "(", `\)`, ")", `\\`, `\`).Replace(m[4])
			if end := x + fs*textWidthEm(s); end > cardW-2.5+0.01 {
				t.Errorf("%vx%v: %q ends at %.1f mm", tc.w, h, m[4], end)
			}
		}
	}
}

// On continuous tape a narrow card gets as long as its lines need, so none is left out; where no text
// fits at all (6 mm tape) it stays 40 mm.
func TestTestCardLength(t *testing.T) {
	lines := []string{"pdb-print test", "PT-P750W", "tze-12", "70 dots", "v0.5.0-3-g4f060fe"}
	for _, tc := range []struct {
		w        float64
		min, max float64
	}{{62, 40, 40}, {29, 40, 40}, {9.88, 41, 119}, {7.06, 41, 119}, {4.5, 40, 40}} {
		l := TestCardLength(tc.w, lines, "")
		if l < tc.min || l > tc.max {
			t.Errorf("%v mm wide: %v mm long, want %v-%v", tc.w, l, tc.min, tc.max)
			continue
		}
		if tc.w > 5 {
			pdf := string(TestCard(tc.w, l, lines))
			for _, s := range lines {
				if !strings.Contains(pdf, "("+s+") Tj") {
					t.Errorf("%v mm wide: %q missing", tc.w, s)
				}
			}
		}
	}
}

func TestShorten(t *testing.T) {
	if s, ok := shorten("pdb-print test", 100); s != "pdb-print test" || !ok {
		t.Errorf("fits: %q %v", s, ok)
	}
	if s, ok := shorten("pdb-print test", 4); s != "pdb-pri..." || !ok || textWidthEm(s) > 4 {
		t.Errorf("cut: %q %v (%.3f em)", s, ok, textWidthEm(s))
	}
	if _, ok := shorten("pdb-print test", 0.5); ok {
		t.Error("nothing fits, want false")
	}
}
