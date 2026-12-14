package dymo

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/francisrath/pdb-print/internal/devicedb"
	"github.com/francisrath/pdb-print/internal/driver"
)

// fake550 is a LabelWriter 550: each ESC A n written queues the next scripted 32-byte reply (nil =
// silence); the last reply repeats once the script runs out. A reply's job ID thisJob becomes the ID of
// the job written.
type fake550 struct {
	replies [][]byte
	in      []byte
	written bytes.Buffer
	asks    []byte // the ESC A arguments, in order
	jobAt   int    // asks before the job was written; -1 = no job
	job     uint32 // the job's ID (ESC s)
	onAsk   func() // called on each ESC A
}

const thisJob = 0xffffffff

func (f *fake550) Open(context.Context) error { return nil }
func (f *fake550) Close() error               { return nil }
func (f *fake550) Kind() string               { return "tcp" }
func (f *fake550) Write(p []byte) (int, error) {
	f.written.Write(p)
	if len(p) == 3 && p[0] == esc && p[1] == 'A' {
		f.asks = append(f.asks, p[2])
		if f.onAsk != nil {
			f.onAsk()
		}
		if len(f.replies) > 0 {
			r := bytes.Clone(f.replies[0])
			if len(r) == statusLen && binary.LittleEndian.Uint32(r[1:]) == thisJob {
				binary.LittleEndian.PutUint32(r[1:], f.job)
			}
			f.in = append(f.in, r...)
			if len(f.replies) > 1 {
				f.replies = f.replies[1:]
			}
		}
	} else if len(p) > 6 && p[0] == esc && p[1] == 's' {
		f.jobAt, f.job = len(f.asks), binary.LittleEndian.Uint32(p[2:])
	}
	return len(p), nil
}
func (f *fake550) Read(p []byte) (int, error) {
	if len(f.in) == 0 {
		return 0, os.ErrDeadlineExceeded
	}
	n := copy(p, f.in[:min(len(f.in), 7)]) // in pieces, as a socket may deliver it
	f.in = f.in[n:]
	return n, nil
}

// reply builds an ESC A answer: print state, job ID, bay (media) status and SKU; head ok, 120 labels left.
func reply(state byte, job uint32, bay byte, sku string) []byte {
	b := make([]byte, statusLen)
	b[0] = state
	binary.LittleEndian.PutUint32(b[1:], job)
	b[9], b[10] = 100, bay
	copy(b[11:23], sku)
	binary.LittleEndian.PutUint16(b[27:], 120)
	b[29], b[30], b[31] = 1, 1, 0xff
	return b
}

func TestEncode550Bytes(t *testing.T) {
	pages := []*image.Gray{page(12, 2, image.Pt(0, 0)), page(12, 1, image.Pt(11, 0))}
	label1 := []byte{esc, 'n', 1, 0, esc, 'D', 1, 2, 2, 0, 0, 0, 16, 0, 0, 0, 0x80, 0x00, 0x00, 0x00, esc, 'G'}
	label2 := []byte{esc, 'n', 2, 0, esc, 'D', 1, 2, 1, 0, 0, 0, 16, 0, 0, 0, 0x00, 0x10, esc, 'E'}
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	start := []byte{esc, 's', 1, 0, 0, 0, esc, 'i'}
	for name, tc := range map[string]struct {
		darkness string
		density  []byte
	}{
		"normal": {"", []byte{esc, 'e'}},
		"light":  {"light", []byte{esc, 'C', 75}},
		"dark":   {"dark", []byte{esc, 'C', 130}},
	} {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			d := newDriver550(t, tiny("lw550"), driver.Options{Darkness: tc.darkness})
			if err := d.Encode(&b, &driver.Job{Pages: pages, Media: label}); err != nil {
				t.Fatal(err)
			}
			if want := cat(start, tc.density, label1, label2, []byte{esc, 'Q'}); !bytes.Equal(b.Bytes(), want) {
				t.Errorf("got  % x\nwant % x", b.Bytes(), want)
			}
		})
	}
	// the same limits as the older dialects: page within media and head, no cutter
	d := newDriver550(t, tiny("lw550"), driver.Options{})
	for name, job := range map[string]*driver.Job{
		"wider than media":  {Pages: []*image.Gray{page(13, 1)}, Media: label},
		"longer than label": {Pages: []*image.Gray{page(12, 4)}, Media: label},
		"cut":               {Pages: []*image.Gray{page(12, 1)}, Media: label, Cut: "per_label"},
	} {
		if err := d.Encode(&bytes.Buffer{}, job); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func newDriver550(t *testing.T, m *devicedb.Model, o driver.Options) *lw550 {
	t.Helper()
	d, err := driver.New(m, o)
	if err != nil {
		t.Fatal(err)
	}
	return d.(*lw550)
}

func TestStatus550(t *testing.T) {
	d := newDriver550(t, dbModel(t, "LabelWriter-550-Turbo"), driver.Options{})
	for _, tc := range []struct {
		name  string
		reply []byte
		code  driver.Code
		media string
		idle  bool
	}{
		{"idle, EU SKU", reply(stIdle, 0, 8, "S0722400"), driver.OK, "dymo-99012", true},
		{"US SKU", reply(stIdle, 0, 8, "30252"), driver.OK, "dymo-30252", true},
		{"other SKU", reply(stIdle, 0, 8, "S0947420"), driver.OK, "unknown", true},
		{"no SKU", reply(stIdle, 0, 0, ""), driver.OK, "", true},
		{"low", reply(stIdle, 0, 7, "S0722400"), driver.OK, "dymo-99012", true},
		{"printing", reply(stPrinting, 7, 8, "S0722400"), driver.OK, "dymo-99012", false},
		{"bay open", reply(stIdle, 0, 1, ""), driver.CoverOpen, "", true},
		{"no media", reply(stIdle, 0, 2, ""), driver.NoMedia, "", true},
		{"empty", reply(stIdle, 0, 5, "S0722400"), driver.NoMedia, "dymo-99012", true},
		{"jam", reply(stError, 0, 9, "S0722400"), driver.PaperJam, "dymo-99012", false},
		{"counterfeit", reply(stIdle, 0, 10, ""), driver.MediaMismatch, "", true},
		{"error", reply(stError, 0, 8, ""), driver.Unknown, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fake550{replies: [][]byte{tc.reply}}
			s, err := d.Status(context.Background(), f)
			if err != nil {
				t.Fatal(err)
			}
			if s.Code != tc.code || s.Idle != tc.idle || s.Via != "tcp" || s.Model != "LabelWriter-550-Turbo" || s.Raw == "" {
				t.Errorf("%+v", s)
			}
			switch {
			case tc.media == "" && s.Media != nil:
				t.Errorf("media %+v, want none", s.Media)
			case tc.media != "" && (s.Media == nil || s.Media.ID != tc.media):
				t.Errorf("media %+v, want %s", s.Media, tc.media)
			}
			if !bytes.Equal(f.written.Bytes(), []byte{esc, 'A', askStatus}) {
				t.Errorf("wrote % x", f.written.Bytes())
			}
		})
	}
	if _, err := d.Status(context.Background(), &fake550{}); !errors.Is(err, driver.ErrNoReadback) {
		t.Errorf("silence: %v, want ErrNoReadback", err)
	}
}

func TestPrint550(t *testing.T) {
	defer func(p, s, l time.Duration) { pollEvery, startWait, lockWait = p, s, l }(pollEvery, startWait, lockWait)
	pollEvery, startWait, lockWait = time.Millisecond, 20*time.Millisecond, 50*time.Millisecond

	m := dbModel(t, "LabelWriter-550")
	md := dbMedia(t, m, "dymo-11354")
	pages := []*image.Gray{page(100, 100, image.Pt(5, 5))}
	answered := &driver.Status{Code: driver.OK, Via: "usb"}
	idle, busy, printing := reply(stIdle, 0, 8, "S0722540"), reply(stBusy, 0, 8, "S0722540"), reply(stPrinting, thisJob, 8, "S0722540")
	for name, tc := range map[string]struct {
		status    *driver.Status
		replies   [][]byte
		code      driver.Code
		confirmed bool
		msg       string
		jobAt     int // ESC A asks before the job
	}{
		"blind":            {nil, nil, "", false, "no status", 1},
		"lock silent":      {answered, nil, "", false, "no status", 1},
		"older job":        {answered, [][]byte{idle, reply(stPrinting, 42, 8, ""), idle}, "", false, "never seen printing", 1},
		"roll swapped":     {answered, [][]byte{reply(stIdle, 0, 8, "S0722400")}, driver.MediaMismatch, false, "", -1},
		"printed":          {answered, [][]byte{idle, printing, printing, idle}, "", true, "printed", 1},
		"waits for lock":   {answered, [][]byte{busy, reply(stUnlocked, 0, 8, ""), idle, printing, idle}, "", true, "printed", 3},
		"never printing":   {answered, [][]byte{idle}, "", false, "never seen printing", 1},
		"busy":             {answered, [][]byte{busy}, driver.Busy, false, "", -1},
		"empty":            {answered, [][]byte{reply(stIdle, 0, 5, "")}, driver.NoMedia, false, "", -1},
		"counterfeit":      {answered, [][]byte{reply(stIdle, 0, 10, "")}, driver.MediaMismatch, false, "", -1},
		"jam while print":  {answered, [][]byte{idle, printing, reply(stError, thisJob, 9, "")}, driver.PaperJam, false, "", 1},
		"cancelled":        {answered, [][]byte{idle, printing, reply(stCancel, thisJob, 8, "")}, driver.Unknown, false, "", 1},
		"still printing":   {answered, [][]byte{idle, printing}, "", false, "still busy", 1},
		"silent afterward": {answered, [][]byte{idle, nil}, "", false, "still busy", 1},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "still printing" || name == "silent afterward" {
				defer func(d, p time.Duration) { doneWait, perLabel = d, p }(doneWait, perLabel)
				doneWait, perLabel = 30*time.Millisecond, 0
			}
			f := &fake550{replies: tc.replies, jobAt: -1}
			res, err := newDriver550(t, m, driver.Options{}).Print(context.Background(), f, &driver.Job{Pages: pages, Media: md, Status: tc.status})
			if f.jobAt != tc.jobAt {
				t.Errorf("job sent after %d status requests, want %d (asks %v)", f.jobAt, tc.jobAt, f.asks)
			}
			if tc.jobAt > 0 && (f.asks[0] != askLock || f.asks[tc.jobAt-1] != askLock) {
				t.Errorf("asks %v: the lock must come first", f.asks)
			}
			if f.jobAt >= 0 && (f.job == 0 || f.job == dryRunJob) {
				t.Errorf("job ID %d, want a fresh one", f.job)
			}
			if tc.code != "" {
				var de *driver.Error
				if !errors.As(err, &de) || de.Code != tc.code {
					t.Fatalf("err %v, want %s", err, tc.code)
				}
				return
			}
			if err != nil || res.Confirmed != tc.confirmed || !strings.Contains(res.Message, tc.msg) || res.Bytes == 0 {
				t.Errorf("%+v %v", res, err)
			}
		})
	}
}

func TestPrint550Cancelled(t *testing.T) {
	m := dbModel(t, "LabelWriter-550")
	ctx, cancel := context.WithCancel(context.Background())
	f := &fake550{replies: [][]byte{reply(stIdle, 0, 8, "")}, jobAt: -1}
	f.onAsk = cancel // the context ends while the lock is granted
	_, err := newDriver550(t, m, driver.Options{}).Print(ctx, f, &driver.Job{Pages: []*image.Gray{page(10, 10)}, Media: dbMedia(t, m, "dymo-11354")})
	if !errors.Is(err, context.Canceled) || f.jobAt != -1 || !bytes.HasSuffix(f.written.Bytes(), []byte{esc, 'Q'}) {
		t.Errorf("err %v, job at %d, wrote % x: want no job and the lock given back", err, f.jobAt, f.written.Bytes())
	}
}

// A roll swapped between the status read and the lock is refused, even when the new roll's SKU is unknown;
// the same unknown roll still prints.
func TestPrint550Swapped(t *testing.T) {
	defer func(p, s time.Duration) { pollEvery, startWait = p, s }(pollEvery, startWait)
	pollEvery, startWait = time.Millisecond, 5*time.Millisecond
	m := dbModel(t, "LabelWriter-550")
	md := dbMedia(t, m, "dymo-11354")
	for name, tc := range map[string]struct {
		before, now string
		code        driver.Code
	}{
		"to unknown":   {"S0722540", "S0947420", driver.MediaMismatch},
		"same unknown": {"S0947420", "S0947420", ""},
		"to known":     {"S0947420", "S0722400", driver.MediaMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fake550{replies: [][]byte{reply(stIdle, 0, 8, tc.now)}, jobAt: -1}
			st := &driver.Status{Code: driver.OK, Via: "tcp", MediaType: "SKU " + tc.before}
			_, err := newDriver550(t, m, driver.Options{}).Print(context.Background(), f, &driver.Job{Pages: []*image.Gray{page(10, 10)}, Media: md, Status: st})
			var de *driver.Error
			switch {
			case tc.code == "" && err != nil:
				t.Fatalf("err %v", err)
			case tc.code != "" && (!errors.As(err, &de) || de.Code != tc.code || f.jobAt != -1):
				t.Fatalf("err %v, job at %d: want %s and no job", err, f.jobAt, tc.code)
			}
		})
	}
}
