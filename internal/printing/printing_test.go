package printing

import (
	"bytes"
	"context"
	"errors"
	"github.com/francisrath/pdb-print/internal/driver/zpl/zpltest"
	"image"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/francisrath/pdb-print/internal/config"
	"github.com/francisrath/pdb-print/internal/devicedb"
	"github.com/francisrath/pdb-print/internal/driver"
	"github.com/francisrath/pdb-print/internal/pdfgen"
	"github.com/francisrath/pdb-print/internal/render"
)

// fakePT plays a PT-9500PC with 36 mm laminated tape behind a driver.Transport: it answers
// ESC i S with the reply the real printer gave, and after each page (a write ending in
// 0x0C or 0x1A) reports a phase change and "printing completed".
type fakePT struct {
	mu        sync.Mutex
	writes    [][]byte
	queue     []byte
	width     byte
	failPages bool          // page writes fail with ENODEV (printer unplugged)
	gate      chan struct{} // page writes block until closed
	writing   chan struct{} // closed when the first page write starts
}

func newFakePT() *fakePT { return &fakePT{width: 36} }

func (f *fakePT) status(edit func(b []byte)) []byte {
	b := make([]byte, 32)
	copy(b, []byte{0x80, 0x20, 'B', '0', 'J', '0', 0, 0, 0, 0, f.width, 0x01})
	if edit != nil {
		edit(b)
	}
	return b
}

func (f *fakePT) Open(context.Context) error { return nil }
func (f *fakePT) Close() error               { return nil }
func (f *fakePT) Kind() string               { return "usb" }

func (f *fakePT) Write(p []byte) (int, error) {
	isStatus := bytes.HasSuffix(p, []byte{0x1b, 'i', 'S'})
	isPage := len(p) > 0 && (p[len(p)-1] == 0x0c || p[len(p)-1] == 0x1a)
	if isPage {
		f.mu.Lock()
		if f.writing != nil {
			close(f.writing)
			f.writing = nil
		}
		gate, fail := f.gate, f.failPages
		f.mu.Unlock()
		if gate != nil {
			<-gate
		}
		if fail {
			return 0, syscall.ENODEV
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, append([]byte(nil), p...))
	switch {
	case isStatus:
		f.queue = append(f.queue, f.status(nil)...)
	case isPage:
		f.queue = append(f.queue, f.status(func(b []byte) { b[18], b[19] = 0x06, 0x01 })...)
		f.queue = append(f.queue, f.status(func(b []byte) { b[18] = 0x01 })...)
	}
	return len(p), nil
}

func (f *fakePT) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) == 0 {
		return 0, os.ErrDeadlineExceeded
	}
	n := copy(p, f.queue)
	f.queue = f.queue[n:]
	return n, nil
}

func (f *fakePT) sent() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return bytes.Join(f.writes, nil)
}

func ptPrinter(media, cut string) *config.Printer {
	return &config.Printer{ID: "pt", Model: "PT-9500PC", Media: media, Cut: cut,
		Transport: config.Transport{Kind: "usb", Device: "/dev/usb/lp0"}}
}

func service(t *testing.T, f *fakePT) *Service {
	t.Helper()
	s := &Service{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if f != nil {
		s.OpenTransport = func(*config.Printer) driver.Transport { return f }
	}
	t.Cleanup(s.Close)
	return s
}

// labels returns an n-page PDF of 36×50 mm labels (long side along the tape).
func labels(n int) Source {
	pages := make([]string, n)
	for i := range pages {
		pages[i] = pdfgen.Text("PT")
	}
	return PDF(pdfgen.Pages(36, 50, pages...))
}

func header(t *testing.T, sent []byte, cmd byte) byte {
	t.Helper()
	i := bytes.Index(sent, []byte{0x1b, 'i', cmd})
	if i < 0 {
		t.Fatalf("no ESC i %c in job", cmd)
	}
	return sent[i+3]
}

func TestPrintPTSinglePage(t *testing.T) {
	f := newFakePT()
	res, err := service(t, f).Print(context.Background(), ptPrinter("", ""), "", labels(1))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Confirmed || res.Media != "tze-36" || res.Pages != 1 {
		t.Errorf("result %+v", res)
	}
	sent := f.sent()
	if sent[len(sent)-1] != 0x1a {
		t.Errorf("job ends %02x", sent[len(sent)-1])
	}
	if m, k := header(t, sent, 'M'), header(t, sent, 'K'); m != 0x40 || k != 0x00 {
		t.Errorf("ESC i M %02x K %02x, want 40 00 (auto cut, chain printing: no leader scrap)", m, k)
	}
}

func TestPrintPTBatchHalfCut(t *testing.T) {
	f := newFakePT()
	res, err := service(t, f).Print(context.Background(), ptPrinter("", ""), "", labels(3))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Confirmed || res.Pages != 3 {
		t.Errorf("result %+v", res)
	}
	if m, k := header(t, f.sent(), 'M'), header(t, f.sent(), 'K'); m != 0x00 || k != 0x04 {
		t.Errorf("ESC i M %02x K %02x, want 00 04 (half cut strip, chain printing)", m, k)
	}
	if len(f.queue) != 0 {
		t.Errorf("%d status bytes left unread: not every page was confirmed", len(f.queue))
	}
}

func TestPrintPTBatchFullCutOnNonLaminated(t *testing.T) {
	f := newFakePT()
	s := service(t, f)
	s.OpenTransport = func(*config.Printer) driver.Transport { return &nonLaminated{f} }
	if _, err := s.Print(context.Background(), ptPrinter("", "half"), "", labels(2)); err != nil {
		t.Fatal(err)
	}
	if m, k := header(t, f.sent(), 'M'), header(t, f.sent(), 'K'); m != 0x40 || k != 0x00 {
		t.Errorf("ESC i M %02x K %02x: want chain (40 00) instead of half cut on non-laminated tape", m, k)
	}
}

// nonLaminated reports media type 03 in every status.
type nonLaminated struct{ *fakePT }

func (n *nonLaminated) Read(p []byte) (int, error) {
	k, err := n.fakePT.Read(p)
	for i := 0; i+32 <= k; i += 32 {
		p[i+11] = 0x03
	}
	return k, err
}

func TestPrintPTMediaMismatch(t *testing.T) {
	f := newFakePT() // 36 mm loaded; config media is only a fallback
	_, err := service(t, f).Print(context.Background(), ptPrinter("tze-24", ""), "", PDF(pdfgen.Page(24, 50, pdfgen.Text("PT"))))
	var de *driver.Error
	if !errors.As(err, &de) || de.Code != driver.MediaMismatch ||
		!strings.Contains(de.Detail, "label is 24×50 mm (needs 24 mm tape), printer has tze-36 (36 mm tape) loaded") {
		t.Fatalf("err = %v, want MEDIA_MISMATCH naming the 24 mm label", err)
	}
	if len(f.writes) != 1 {
		t.Errorf("%d writes; only the status request may be sent", len(f.writes))
	}
}

func TestPrintPTDeviceGone(t *testing.T) {
	f := newFakePT()
	f.failPages = true
	s := service(t, f)
	_, err := s.Print(context.Background(), ptPrinter("", ""), "", labels(1))
	var de *driver.Error
	if !errors.As(err, &de) || de.Code != driver.CommsError {
		t.Fatalf("err = %v, want COMMS_ERROR", err)
	}
	f.mu.Lock()
	f.failPages, f.queue = false, nil // plugged back in
	f.mu.Unlock()
	if res, err := s.Print(context.Background(), ptPrinter("", ""), "", labels(1)); err != nil || !res.Confirmed {
		t.Errorf("next job after replug: %+v %v", res, err)
	}
}

// goneWhileWaiting loses the device after a page was sent, while waiting for its status.
type goneWhileWaiting struct{ *fakePT }

func (g goneWhileWaiting) Read(p []byte) (int, error) {
	g.mu.Lock()
	sentPage := len(g.writes) > 1
	g.mu.Unlock()
	if sentPage {
		return 0, syscall.ENODEV
	}
	return g.fakePT.Read(p)
}

func TestPrintPTDeviceGoneWhileWaiting(t *testing.T) {
	f := newFakePT()
	s := service(t, f)
	s.OpenTransport = func(*config.Printer) driver.Transport { return goneWhileWaiting{f} }
	_, err := s.Print(context.Background(), ptPrinter("", ""), "", labels(1))
	var de *driver.Error
	if !errors.As(err, &de) || de.Code != driver.CommsError {
		t.Fatalf("err = %v, want COMMS_ERROR", err)
	}
}

// A status check during a PT job answers "busy" at once and never sends ESC i S to a
// printing PT (the reference forbids it); it doesn't wait for the job either.
func TestStatusDuringPTJobIsBusy(t *testing.T) {
	f := newFakePT()
	f.gate, f.writing = make(chan struct{}), make(chan struct{})
	writing := f.writing
	s := service(t, f)
	printed := make(chan error, 1)
	go func() {
		_, err := s.Print(context.Background(), ptPrinter("", ""), "", labels(1))
		printed <- err
	}()
	<-writing // the job is sending its page
	start := time.Now()
	st, err := s.Status(context.Background(), ptPrinter("", ""))
	if err != nil || st.Code != driver.Busy || time.Since(start) > time.Second {
		t.Errorf("status during a job: %+v %v after %v, want BUSY at once", st, err, time.Since(start))
	}
	close(f.gate)
	if err := <-printed; err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, w := range f.writes {
		if bytes.HasSuffix(w, []byte{0x1b, 'i', 'S'}) {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d status requests sent; only the job's own may be", n)
	}
}

func TestPrintPTDryRun(t *testing.T) {
	out := filepath.Join(t.TempDir(), "job.bin")
	s := service(t, nil)
	s.OpenTransport = func(*config.Printer) driver.Transport { t.Fatal("transport opened on a dry run"); return nil }
	res, err := s.Print(context.Background(), ptPrinter("tze-36", ""), out, labels(2))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil || len(got) != res.Bytes {
		t.Fatalf("%d bytes, result says %d: %v", len(got), res.Bytes, err)
	}
	if !bytes.HasPrefix(got, make([]byte, 100)) || got[len(got)-1] != 0x1a {
		t.Error("dry-run file isn't a whole PT job")
	}
}

// logged returns a Service whose log goes to the returned buffer.
func logged(t *testing.T) (*Service, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	s := &Service{Log: slog.New(slog.NewTextHandler(&buf, nil))}
	t.Cleanup(s.Close)
	return s, &buf
}

func blackCols(img *image.Gray, y int) int {
	n := 0
	for x := range img.Bounds().Dx() {
		if img.Pix[y*img.Stride+x] < 128 {
			n++
		}
	}
	return n
}

// Tape labels print at true size: a 36 mm-wide label is drawn across the full tape
// (512 dots) and the unprintable 4.5 mm edges are trimmed, so 18 mm stay 18 mm.
func TestPTRendersAtTapeWidth(t *testing.T) {
	s, log := logged(t)
	m, _ := devicedb.Default().Media("tze-36")
	pages, err := s.Render(pdfgen.Page(36, 20, "0 g 9 0 18 20 re f"), ptPrinter("tze-36", ""), &m)
	if err != nil {
		t.Fatal(err)
	}
	if w := pages[0].Bounds().Dx(); w != 384 {
		t.Fatalf("width %d dots, want 384", w)
	}
	if n := blackCols(pages[0], 10); n < 254 || n > 258 {
		t.Errorf("18 mm bar is %d dots, want ~256 (1:1 at 360 dpi)", n)
	}
	if strings.Contains(log.String(), "trimmed") {
		t.Errorf("warned about trimmed ink on a label with clear edges:\n%s", log)
	}
}

func TestPTWarnsWhenEdgeInked(t *testing.T) {
	s, log := logged(t)
	m, _ := devicedb.Default().Media("tze-36")
	if _, err := s.Render(pdfgen.Page(36, 20, "0 g 0 0 36 20 re f"), ptPrinter("tze-36", ""), &m); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "trimmed") {
		t.Error("no warning when the label has ink on the unprintable tape edges")
	}
}

func TestPTTestCardFitsPrintArea(t *testing.T) {
	s, log := logged(t)
	m, _ := devicedb.Default().Media("tze-36")
	pdf, err := TestCard("PT-9500PC", "test")(&m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Render(pdf, ptPrinter("tze-36", ""), &m); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "trimmed") {
		t.Errorf("test card loses its border on the tape edges:\n%s", log)
	}
}

// silent is a printer that takes bytes but never answers.
type silent struct {
	kind string
	sent bytes.Buffer
}

func (s *silent) Open(context.Context) error  { return nil }
func (s *silent) Write(p []byte) (int, error) { return s.sent.Write(p) }
func (s *silent) Read([]byte) (int, error)    { return 0, os.ErrDeadlineExceeded }
func (s *silent) Close() error                { return nil }
func (s *silent) Kind() string                { return s.kind }

// A PT that doesn't answer can't print (it paces labels on its replies): COMMS_ERROR at
// once, before the PDF is fetched – not "set media in the config".
func TestPrintSilentPTFailsFast(t *testing.T) {
	s := service(t, nil)
	s.OpenTransport = func(*config.Printer) driver.Transport { return &silent{kind: "usb"} }
	fetched := false
	_, err := s.Print(context.Background(), ptPrinter("", ""), "", func(*devicedb.Media) ([]byte, error) {
		fetched = true
		return nil, errors.New("not reached")
	})
	var de *driver.Error
	if !errors.As(err, &de) || de.Code != driver.CommsError || fetched {
		t.Fatalf("err = %v, fetched = %v; want COMMS_ERROR before fetching", err, fetched)
	}
}

// A QL that gives no status (SNMP off, no ESC i S reply) prints blind, as it always has.
func TestPrintSilentQLPrintsBlind(t *testing.T) {
	s := service(t, nil)
	tr := &silent{kind: "tcp"}
	s.OpenTransport = func(*config.Printer) driver.Transport { return tr }
	p := &config.Printer{ID: "ql", Model: "QL-810W", Media: "dk-22210", NoSNMP: true,
		Transport: config.Transport{Kind: "tcp", Host: "127.0.0.1", Port: 9100}}
	res, err := s.Print(context.Background(), p, "", PDF(pdfgen.Page(29, 46, pdfgen.Text("QL"))))
	if err != nil {
		t.Fatal(err)
	}
	if res.Confirmed || res.Message != "sent (unconfirmed: printer gives no status)" || !bytes.HasSuffix(tr.sent.Bytes(), []byte{0x1a}) {
		t.Errorf("result %+v, sent %d bytes", res, tr.sent.Len())
	}
}

// Ink trimmed off the tape edges reaches the job result (and so Part-DB's job list).
func TestPrintCarriesTrimWarning(t *testing.T) {
	f := newFakePT()
	res, err := service(t, f).Print(context.Background(), ptPrinter("", ""), "", PDF(pdfgen.Page(36, 20, "0 g 0 0 36 20 re f")))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "trimmed") {
		t.Errorf("warnings %q", res.Warnings)
	}
}

// A broken pdftoppm must not fail the job: the service falls back to PDFium.
func TestPdftoppmFallsBackToPDFium(t *testing.T) {
	s, log := logged(t)
	s.Pdftoppm = &render.Pdftoppm{Bin: "/nonexistent/pdftoppm", Info: "/nonexistent/pdfinfo"}
	m, _ := devicedb.Default().Media("tze-36")
	pages, err := s.Render(pdfgen.Page(36, 20, "0 g 9 0 18 20 re f"), ptPrinter("tze-36", ""), &m)
	if err != nil || len(pages) != 1 {
		t.Fatalf("%d pages, %v", len(pages), err)
	}
	if !strings.Contains(log.String(), "rendering with PDFium") {
		t.Errorf("fallback not logged:\n%s", log)
	}
}

// With pdftoppm installed, the tape path renders the same geometry as with PDFium.
func TestPTRendersWithPdftoppm(t *testing.T) {
	pp, err := render.FindPdftoppm("on")
	if err != nil || pp == nil {
		t.Skip("pdftoppm not installed")
	}
	s, log := logged(t)
	s.Pdftoppm = pp
	m, _ := devicedb.Default().Media("tze-36")
	pages, err := s.Render(pdfgen.Page(36, 20, "0 g 9 0 18 20 re f"), ptPrinter("tze-36", ""), &m)
	if err != nil {
		t.Fatal(err)
	}
	if w := pages[0].Bounds().Dx(); w != 384 {
		t.Fatalf("width %d dots, want 384", w)
	}
	if n := blackCols(pages[0], 10); n < 254 || n > 258 {
		t.Errorf("18 mm bar is %d dots, want ~256", n)
	}
	// A label that doesn't fit is refused without trying PDFium too.
	if _, err := s.Render(pdfgen.Page(62, 20, "0 g 0 0 1 1 re f"), ptPrinter("tze-36", ""), &m); !errors.Is(err, render.ErrSize) {
		t.Errorf("size check: %v", err)
	}
	if s.r != nil || strings.Contains(log.String(), "PDFium") {
		t.Errorf("fell back to PDFium:\n%s", log)
	}
}

// quadrantInk reports which quadrants of img have dark pixels: [top-left, top-right, bottom-left, bottom-right].
func quadrantInk(img *image.Gray) [4]bool {
	var q [4]bool
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	for y := range h {
		for x := range w {
			if img.Pix[y*img.Stride+x] < 128 {
				q[2*(2*y/h)+2*x/w] = true
			}
		}
	}
	return q
}

// A small square near the label's top-left corner shows where each fix moves the picture.
func TestRenderFixes(t *testing.T) {
	m, _ := devicedb.Default().Media("tze-36")
	pdf := pdfgen.Page(36, 20, "0 g 9 14 4 4 re f")
	for _, tc := range []struct {
		name               string
		mirror, upsideDown bool
		want               [4]bool
	}{
		{"none", false, false, [4]bool{true, false, false, false}},
		{"mirror", true, false, [4]bool{false, true, false, false}},
		{"upside down", false, true, [4]bool{false, false, false, true}},
		{"both", true, true, [4]bool{false, false, true, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := logged(t)
			p := ptPrinter("tze-36", "")
			p.Mirror, p.UpsideDown = tc.mirror, tc.upsideDown
			pages, err := s.Render(pdf, p, &m)
			if err != nil {
				t.Fatal(err)
			}
			if got := quadrantInk(pages[0]); got != tc.want {
				t.Errorf("ink in quadrants %v, want %v", got, tc.want)
			}
		})
	}
}

// A Zebra prints the test card through the whole path: status (fresh connections), render at the
// configured label size, send, completion.
func TestPrintZebra(t *testing.T) {
	fake := &zpltest.Fake{Hold: time.Second} // a 4" label at 5 ips takes about 0.8 s
	host, port, _ := net.SplitHostPort(fake.Start(t))
	n, _ := strconv.Atoi(port)
	p := &config.Printer{ID: "zebra", Model: "GK420d", Media: "label-102x102", Transport: config.Transport{Kind: "tcp", Host: host, Port: n}}
	s := service(t, nil)
	res, err := s.Print(context.Background(), p, "", TestCard("GK420d", "test"))
	if err != nil || !res.Confirmed {
		t.Fatalf("%+v %v", res, err)
	}
	if f := fake.Formats(); len(f) != 1 || !strings.Contains(f[0], "^PW816^LL812") {
		t.Errorf("formats %.60q", f)
	}
}

// Die-cut labels print at the length the printer measured (812 dots for "102 mm" on the GK420d),
// so the last rows don't land on the gap.
func TestPrintZebraUsesMeasuredLength(t *testing.T) {
	fake := &zpltest.Fake{Hold: time.Second}
	host, port, _ := net.SplitHostPort(fake.Start(t))
	n, _ := strconv.Atoi(port)
	p := &config.Printer{ID: "zebra", Model: "GK420d", Media: "label-102x102", Transport: config.Transport{Kind: "tcp", Host: host, Port: n}}
	if _, err := service(t, nil).Print(context.Background(), p, "", TestCard("GK420d", "test")); err != nil {
		t.Fatal(err)
	}
	if f := fake.Formats(); len(f) != 1 || !strings.Contains(f[0], "^PW816^LL812") {
		t.Errorf("format %.60q, want ^LL812", f)
	}
}

// A measurement exactly 1 mm (8 dots on a GK420d) shorter than the label still shortens the job:
// the tolerance is whole dots per mm, as in the driver's own check.
func TestPrintZebraShortensByOneMM(t *testing.T) {
	fake := &zpltest.Fake{Hold: time.Second, LabelDots: 792}
	host, port, _ := net.SplitHostPort(fake.Start(t))
	n, _ := strconv.Atoi(port)
	p := &config.Printer{ID: "zebra", Model: "GK420d", Media: "label-100x100", Transport: config.Transport{Kind: "tcp", Host: host, Port: n}}
	if _, err := service(t, nil).Print(context.Background(), p, "", TestCard("GK420d", "test")); err != nil {
		t.Fatal(err)
	}
	if f := fake.Formats(); len(f) != 1 || !strings.Contains(f[0], "^LL792") {
		t.Errorf("format %.60q, want ^LL792", f)
	}
}

func TestLazyTransportUnwrap(t *testing.T) {
	inner := &fakePT{}
	if got := (&lazyTransport{t: inner}).Unwrap(); got != driver.Transport(inner) {
		t.Errorf("Unwrap = %v", got)
	}
}

// fakeCat is a cat-printer driver that records its jobs: Print answers from results in turn (an
// unconfirmed send, a confirmed one, an error) and, with gate set, waits for it first.
type fakeCat struct {
	mu        sync.Mutex
	jobs      []driver.Job
	statuses  int
	statusErr error   // Status fails with it
	results   []error // nil = confirmed; errUnconfirmed = sent, not confirmed; else the error
	gate      chan struct{}
	printing  chan struct{}
}

var errUnconfirmed = errors.New("unconfirmed")

func (f *fakeCat) Status(context.Context, driver.Transport) (*driver.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses++
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	return &driver.Status{Code: driver.OK, Model: "MX10"}, nil
}

func (f *fakeCat) Print(_ context.Context, _ driver.Transport, job *driver.Job) (*driver.Result, error) {
	if f.printing != nil {
		close(f.printing)
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, *job)
	var err error
	if len(f.results) > 0 {
		err, f.results = f.results[0], f.results[1:]
	}
	switch err {
	case nil:
		return &driver.Result{Pages: len(job.Pages), Confirmed: true}, nil
	case errUnconfirmed:
		return &driver.Result{Pages: len(job.Pages)}, nil
	}
	return nil, err
}

func (f *fakeCat) Encode(io.Writer, *driver.Job) error { return nil }

func catService(t *testing.T, f *fakeCat) (*Service, *config.Printer) {
	t.Helper()
	s := service(t, nil)
	s.OpenTransport = func(*config.Printer) driver.Transport { return &silent{kind: "ble"} }
	s.newDriver = func(*devicedb.Model, driver.Options) (driver.Driver, error) { return f, nil }
	return s, &config.Printer{ID: "mx10", Model: "MX10", Media: "paper-57", AllowScaling: true,
		Transport: config.Transport{Kind: "ble", Name: "MX10"}}
}

// A job after one that was sent but not confirmed (or failed) waits for that job's end report; after a
// confirmed job it doesn't.
func TestPrintPassesPrevUnconfirmed(t *testing.T) {
	f := &fakeCat{results: []error{errUnconfirmed, nil, errors.New("link dropped"), nil}}
	s, p := catService(t, f)
	for range 5 {
		_, _ = s.Print(context.Background(), p, "", labels(1))
	}
	want := []bool{false, true, false, true, false}
	for i, j := range f.jobs {
		if j.PrevUnconfirmed != want[i] {
			t.Errorf("job %d: PrevUnconfirmed %v, want %v", i+1, j.PrevUnconfirmed, want[i])
		}
	}
	if len(f.jobs) != len(want) {
		t.Fatalf("%d jobs printed, want %d", len(f.jobs), len(want))
	}
}

// A Bluetooth printer (LE or Classic) takes one connection: a status check during a job answers BUSY
// instead of connecting (which would drop the job's link).
func TestStatusDuringBluetoothJobIsBusy(t *testing.T) {
	for _, kind := range []string{"ble", "bt"} {
		t.Run(kind, func(t *testing.T) {
			f := &fakeCat{gate: make(chan struct{}), printing: make(chan struct{})}
			s, p := catService(t, f)
			p.Transport.Kind = kind
			printed := make(chan error, 1)
			go func() {
				_, err := s.Print(context.Background(), p, "", labels(1))
				printed <- err
			}()
			select {
			case <-f.printing:
			case err := <-printed:
				t.Fatalf("the job ended before it reached the printer: %v", err)
			}
			st, err := s.Status(context.Background(), p)
			if err != nil || st.Code != driver.Busy {
				t.Errorf("status during a job: %+v %v, want BUSY", st, err)
			}
			close(f.gate)
			if err := <-printed; err != nil {
				t.Fatal(err)
			}
			if f.statuses != 1 {
				t.Errorf("%d status requests; only the job's own may be", f.statuses)
			}
		})
	}
}

type timeoutT struct {
	fakePT
	got []time.Duration
}

func (t *timeoutT) SetReadTimeout(d time.Duration) { t.got = append(t.got, d) }

// The lazy wrapper passes a driver's read timeout on to a transport that takes one, and ignores it otherwise.
func TestLazyTransportSetReadTimeout(t *testing.T) {
	inner := &timeoutT{}
	(&lazyTransport{t: inner}).SetReadTimeout(time.Millisecond)
	if len(inner.got) != 1 || inner.got[0] != time.Millisecond {
		t.Errorf("got %v", inner.got)
	}
	(&lazyTransport{t: &fakePT{}}).SetReadTimeout(time.Millisecond)
}

// Quiesce waits for a running job, then holds back new ones until released; a caller that gives up
// leaves the gate open.
func TestQuiesceBlocksNewJobs(t *testing.T) {
	f := &fakeCat{gate: make(chan struct{}), printing: make(chan struct{})}
	s, p := catService(t, f)
	printed := make(chan error, 1)
	go func() {
		_, err := s.Print(context.Background(), p, "", labels(1))
		printed <- err
	}()
	<-f.printing

	// gives up while the job runs: no lock left behind
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.Quiesce(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Quiesce with a job running: %v, want deadline exceeded", err)
	}

	quiet := make(chan func(), 1)
	go func() {
		rel, err := s.Quiesce(context.Background())
		if err != nil {
			t.Error(err)
		}
		quiet <- rel
	}()
	select {
	case <-quiet:
		t.Fatal("Quiesce returned while a job was running")
	case <-time.After(50 * time.Millisecond):
	}
	if _, err := s.Print(context.Background(), p, "", labels(1)); err != ErrUpdating { // while Quiesce waits
		t.Errorf("a job while Quiesce waits: %v, want ErrUpdating", err)
	}
	if !s.Updating() {
		t.Error("not Updating while Quiesce waits")
	}
	close(f.gate)
	if err := <-printed; err != nil {
		t.Fatal(err)
	}
	rel := <-quiet
	f.printing = nil // the fake closes it once per job

	// a job during the update fails at once (reported, not lost), and runs again after release
	var de *driver.Error
	if _, err := s.Print(context.Background(), p, "", labels(1)); !errors.As(err, &de) || de.Code != driver.Busy || !strings.Contains(err.Error(), "updating") {
		t.Fatalf("a job while quiesced: %v, want ErrUpdating", err)
	}
	rel()
	if s.Updating() {
		t.Error("still Updating after release")
	}
	if _, err := s.Print(context.Background(), p, "", labels(1)); err != nil {
		t.Fatal(err)
	}
}

// Updating: from the Quiesce request until release, or until a Quiesce that gave up lets go.
func TestUpdating(t *testing.T) {
	s := &Service{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if s.Updating() {
		t.Fatal("updating at start")
	}
	rel, err := s.Quiesce(context.Background())
	if err != nil || !s.Updating() {
		t.Fatalf("after Quiesce: %v, updating %v", err, s.Updating())
	}
	rel()
	if s.Updating() {
		t.Error("updating after release")
	}
	s.gate.RLock() // a job runs
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Quiesce(ctx); err == nil {
		t.Fatal("Quiesce with a cancelled ctx succeeded")
	}
	s.gate.RUnlock()
	for end := time.Now().Add(2 * time.Second); s.Updating(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still updating after a Quiesce gave up and the job ended")
		}
	}
}

// offset_mm moves the rendered label, as the label reads: x +1 mm on a 203 dpi head is 8 dots right, y -1 mm
// cuts the first 8 rows.
func TestOffsetMovesLabel(t *testing.T) {
	s, _ := logged(t)
	var m devicedb.Media
	for _, md := range devicedb.Default().MediaFor(mustModel(t, "TE200")) {
		if md.ID == "label-40x30" {
			m = md
		}
	}
	if m.ID != "label-40x30" {
		t.Fatal("no label-40x30 on TE200")
	}
	p := &config.Printer{ID: "t", Model: "TE200", Media: m.ID, Transport: config.Transport{Kind: "usb", Device: "/dev/usb/lp0"}}
	pdf := pdfgen.Page(40, 30, "0 g 0 0 1 30 re f 0 29 40 1 re f") // a 1 mm bar down the left and across the top
	for _, tc := range []struct {
		off              config.Offset
		blackX, blackRow int // first black column on row 15, first black row in column 20
	}{{config.Offset{}, 0, 0}, {config.Offset{X: 1}, 8, 0}, {config.Offset{X: 1, Y: 0.5}, 8, 4}, {config.Offset{Y: -0.5}, 0, 0}} {
		p.Offset = tc.off
		pages, err := s.Render(pdf, p, &m)
		if err != nil {
			t.Fatal(err)
		}
		img := pages[0]
		firstX, firstY := -1, -1
		for x := 0; x < img.Bounds().Dx() && firstX < 0; x++ {
			if img.GrayAt(x, 15).Y == 0 {
				firstX = x
			}
		}
		for y := 0; y < img.Bounds().Dy() && firstY < 0; y++ {
			if img.GrayAt(20, y).Y == 0 {
				firstY = y
			}
		}
		if firstX != tc.blackX || firstY != tc.blackRow {
			t.Errorf("%+v: first black column %d (want %d), row %d (want %d)", tc.off, firstX, tc.blackX, firstY, tc.blackRow)
		}
		if tc.off.Y < 0 { // the top bar (8 rows) lost 4 rows
			n := 0
			for y := 0; y < 12; y++ {
				if img.GrayAt(20, y).Y == 0 {
					n++
				}
			}
			if n != 4 {
				t.Errorf("%+v: top bar %d rows, want 4", tc.off, n)
			}
		}
	}
}

func mustModel(t *testing.T, id string) *devicedb.Model {
	t.Helper()
	m, ok := devicedb.Default().Model(id)
	if !ok {
		t.Fatalf("no model %s", id)
	}
	return m
}

// QL rolls print 1:1: the page is drawn at the whole roll's dots and the unprintable edges trimmed, the
// same scale across and along (die-cut labels too; continuous labels lose the 3.5 mm the QL-810W feeds blank
// at each end, issue #109); only a page scaled because it doesn't match
// (allow_scaling) is fitted to the print area.
func TestRenderOneToOne(t *testing.T) {
	db := devicedb.Default()
	ql, _ := db.Model("QL-810W")
	media := func(id string) *devicedb.Media {
		for _, md := range db.MediaFor(ql) {
			if md.ID == id {
				return &md
			}
		}
		t.Fatalf("no %s", id)
		return nil
	}
	for _, tc := range []struct {
		name         string
		media        string
		wMM, hMM     float64
		ink          string // content; a frame on the page edge is trimmed (continuous: 3.5 mm ends too, the QL feeds them)
		scale        bool
		superfine    bool // 600 dpi along the feed: twice the rows, trimmed at twice the dots
		w, h         int
		across, ends bool // trim warnings
	}{
		{"62x30 on 62 mm, rotated content clear of the edges", "dk-22205", 62, 30, "0 g 5 5 10 10 re f", false, false, 696, 272, false, false},
		{"62x42 on 62 mm: 414 rows, cut at 496 (42 mm) with the QL-810W's 41-dot ends", "dk-22205", 62, 42, "0 g 5 5 10 10 re f", false, false, 696, 414, false, false},
		{"30x62 turned onto 62 mm", "dk-22205", 30, 62, "0 g 5 5 10 10 re f", false, false, 696, 272, false, false},
		{"29x46 frame on 29 mm", "dk-22210", 29, 46, "0 g 0.5 w 0.25 0.25 28.5 45.5 re S", false, false, 306, 462, true, true},
		{"17x54 die-cut frame", "dk-11204", 17, 54, "0 g 0.5 w 0.25 0.25 16.5 53.5 re S", false, false, 165, 566, true, true},
		{"17x54 die-cut, content inside", "dk-11204", 17, 54, "0 g 4 4 9 46 re f", false, false, 165, 566, false, false},
		{"17x54 die-cut frame, superfine", "dk-11204", 17, 54, "0 g 0.5 w 0.25 0.25 16.5 53.5 re S", false, true, 165, 1132, true, true},
		{"17x54 die-cut, content inside, superfine", "dk-11204", 17, 54, "0 g 4 4 9 46 re f", false, true, 165, 1132, false, false},
		{"29x46 on 29 mm, superfine", "dk-22210", 29, 46, "0 g 5 5 10 10 re f", false, true, 306, 924, false, false},
		{"12x16 scaled onto 29 mm fills the print area", "dk-22210", 12, 16, "0 g 0.5 w 0.25 0.25 11.5 15.5 re S", true, false, 306, 408, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := logged(t)
			p := &config.Printer{ID: "ql", Model: "QL-810W", AllowScaling: tc.scale}
			if tc.superfine {
				p.Resolution = config.ResolutionSuperfine
			}
			pages, warnings, err := s.render(pdfgen.Page(tc.wMM, tc.hMM, tc.ink), p, media(tc.media))
			if err != nil {
				t.Fatal(err)
			}
			if b := pages[0].Bounds(); b.Dx() != tc.w || b.Dy() != tc.h {
				t.Errorf("page %d×%d dots, want %d×%d", b.Dx(), b.Dy(), tc.w, tc.h)
			}
			has := func(s string) bool {
				return slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, s) })
			}
			if has("edges") != tc.across || has("ends") != tc.ends {
				t.Errorf("warnings %q", warnings)
			}
		})
	}
}

// P-touch high resolution renders twice the rows along the tape at the same width (180×360 dpi
// on the PT-P750W); it is the PT-P750W's default.
func TestRenderPTouchHighRes(t *testing.T) {
	db := devicedb.Default()
	pt, _ := db.Model("PT-P750W")
	var md devicedb.Media
	for _, m := range db.MediaFor(pt) {
		if m.ID == "tze-24" {
			md = m
		}
	}
	size := func(res string) (int, int) {
		s, _ := logged(t)
		p := &config.Printer{ID: "pt", Model: "PT-P750W", Resolution: res}
		pages, warnings, err := s.render(pdfgen.Page(24, 46, "0 g 8 5 8 10 re f"), p, &md)
		if err != nil || len(warnings) > 0 {
			t.Fatalf("%s: %v %q", res, err, warnings)
		}
		return pages[0].Bounds().Dx(), pages[0].Bounds().Dy()
	}
	w, h := size("standard")
	hw, hh := size(config.ResolutionHigh)
	if h != 326 || hw != w || hh != 2*h {
		t.Errorf("standard %d×%d, high %d×%d dots", w, h, hw, hh)
	}
	if dw, dh := size(""); dw != hw || dh != hh {
		t.Errorf("default %d×%d dots, want high", dw, dh)
	}
}

// The generated labels stay inside the print area: no trim warning on any QL roll.
func TestGeneratedLabelsOnPrintArea(t *testing.T) {
	db := devicedb.Default()
	ql, _ := db.Model("QL-810W")
	for _, md := range db.MediaFor(ql) {
		for name, src := range map[string]Source{"test card": TestCard("QL-810W", "test"), "part label": PartLabel("1/1")} {
			pdf, err := src(&md)
			if err != nil {
				t.Fatal(err)
			}
			s, _ := logged(t)
			if _, warnings, err := s.render(pdf, &config.Printer{ID: "ql", Model: "QL-810W"}, &md); err != nil || len(warnings) > 0 {
				t.Errorf("%s on %s: %v %q", name, md.ID, err, warnings)
			}
		}
	}
}

// Receipt paper has no label size: a 29×46 mm label prints at true size with its long side across,
// centred in the print area, without allow_scaling.
func TestRenderTrueSizeOnPaper(t *testing.T) {
	db := devicedb.Default()
	model, _ := db.Model("ESCPOS-80")
	var paper *devicedb.Media
	for _, md := range db.MediaFor(model) {
		if md.ID == "paper-80" {
			paper = &md
		}
	}
	if paper == nil {
		t.Fatal("no paper-80")
	}
	s, _ := logged(t)
	p := &config.Printer{ID: "pos", Model: "ESCPOS-80"}
	pages, warnings, err := s.render(pdfgen.Page(29, 46, "0 g 0.5 w 0.25 0.25 28.5 45.5 re S"), p, paper)
	if err != nil || len(warnings) > 0 {
		t.Fatalf("%v %q", err, warnings)
	}
	pg := pages[0]
	if b := pg.Bounds(); b.Dx() != 576 || b.Dy() != 232 {
		t.Fatalf("page %d×%d dots, want 576×232 (the print area × 29 mm)", b.Dx(), b.Dy())
	}
	first, last := -1, -1
	for x := 0; x < 576; x++ {
		if pg.GrayAt(x, 116).Y < 128 {
			if first < 0 {
				first = x
			}
			last = x
		}
	}
	if first < 102 || first > 106 || last < 469 || last > 473 { // 368 dots (46 mm) centred: 104..471
		t.Errorf("ink spans x %d..%d, want about 104..471", first, last)
	}
}
