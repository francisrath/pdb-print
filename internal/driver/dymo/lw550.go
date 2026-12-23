package dymo

// The "lw550" dialect: LabelWriter 550, 550 Turbo and 5XL, clean-room from DYMO's public "LabelWriter 550
// Series Printers Technical Reference Manual" (2021). Where the manual is silent, the behaviour of
// bobvawter/inventree-dymo-550-plugin (MIT, tested on a 550 Turbo and a 5XL) was followed: ESC A takes a
// one-byte lock argument, and the job ID and label index start at 1.
//
// A job is ESC s (start), mode and density, then per label ESC n (index) and ESC D (size, then the raster
// data), ESC G between labels and ESC E after the last, and ESC Q (end, releases the lock). The printer
// takes the label length from the roll's NFC tag, so ESC L is never sent. It only prints genuine DYMO
// rolls; the 32-byte ESC A status reports the roll's SKU, so the loaded labels are detected.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/francisrath/pdb-print/internal/devicedb"
	"github.com/francisrath/pdb-print/internal/driver"
)

const (
	statusLen = 32
	dryRunJob = 1 // the job ID Encode writes; Print numbers each job afresh
	// ESC A argument: 0 = plain status, 1 = lock request (granted when idle: answer state 0).
	askStatus, askLock = 0, 1
	// print states (status byte 0)
	stIdle, stPrinting, stError, stCancel, stBusy, stUnlocked = 0, 1, 2, 3, 4, 5
)

var (
	lockWait   = 30 * time.Second       // a job of another host, or a printer waking up from standby
	doneWait   = 10 * time.Second       // plus perLabel for each label, for the job to finish
	perLabel   = 3 * time.Second        // generous per label; untested on hardware
	startWait  = 2 * time.Second        // idle this long after sending without printing: give up waiting
	pollEvery  = 300 * time.Millisecond // between status requests while waiting
	densityPct = map[string]byte{"light": 75, "dark": 130}
)

type lw550 struct {
	model *devicedb.Model
	opts  driver.Options
}

// status550 is the ESC A reply (manual, "Print Status Response"; all numbers little-endian).
type status550 struct {
	state     byte   // byte 0
	job       uint32 // bytes 1-4
	label     uint16 // bytes 5-6: index of the label being printed
	head      byte   // byte 8: 0 ok, 1 overheated, 2 unknown
	bay       byte   // byte 10: main bay / media status
	sku       string // bytes 11-22, NUL-padded
	errID     uint32 // bytes 23-26
	remaining uint16 // bytes 27-28: labels left on the roll
	voltage   byte   // byte 30, low nibble: 4 = too low to print
	raw       []byte
}

func parseStatus550(b []byte) status550 {
	return status550{
		state: b[0], job: binary.LittleEndian.Uint32(b[1:5]), label: binary.LittleEndian.Uint16(b[5:7]),
		head: b[8], bay: b[10], sku: strings.TrimSpace(string(bytes.TrimRight(b[11:23], "\x00"))),
		errID: binary.LittleEndian.Uint32(b[23:27]), remaining: binary.LittleEndian.Uint16(b[27:29]),
		voltage: b[30] & 0x0f, raw: b,
	}
}

// fault is the problem the status reports, if any. A roll whose level is unknown (bay 0 or 4) is let
// through: the printer refuses what it can't print itself.
func (s status550) fault() (driver.Code, string) {
	switch s.bay {
	case 1:
		return driver.CoverOpen, "label bay open"
	case 2:
		return driver.NoMedia, "no labels loaded"
	case 3:
		return driver.NoMedia, "label roll not inserted properly"
	case 5:
		return driver.NoMedia, "label roll empty"
	case 9:
		return driver.PaperJam, "labels jammed"
	case 10:
		return driver.MediaMismatch, "the printer doesn't accept this roll (no genuine DYMO NFC tag)"
	}
	switch {
	case s.head == 1:
		return driver.Overheat, "print head overheated"
	case s.voltage == 4:
		return driver.Unknown, "print head voltage too low to print (power supply)"
	case s.state == stError:
		return driver.Unknown, fmt.Sprintf("printer error %d", s.errID)
	}
	return driver.OK, ""
}

func (d *lw550) toStatus(s status550) *driver.Status {
	st := &driver.Status{Code: driver.OK, Model: d.model.ID, Raw: fmt.Sprintf("% x", s.raw), Idle: s.state == stIdle}
	st.Code, st.Detail = s.fault()
	switch {
	case st.Code != driver.OK:
	case s.state == stPrinting || s.state == stBusy:
		st.Detail = "printing"
	case s.bay == 6 || s.bay == 7: // still prints: a note, not a fault
		st.Detail = fmt.Sprintf("label roll almost empty (%d left)", s.remaining)
	}
	if s.sku != "" {
		st.Media = d.mediaFor(s.sku)
		st.MediaType = "SKU " + s.sku
	}
	return st
}

// mediaFor finds the roll a SKU names among the model's media: by its codes (EU S07… numbers) or by
// the number in the media id (dymo-30252 = SKU 30252). Others are "unknown" with the SKU as the name.
func (d *lw550) mediaFor(sku string) *devicedb.Media {
	db := devicedb.Default()
	if md, ok := db.MediaByCode(d.model, sku); ok {
		return &md
	}
	for _, md := range db.MediaFor(d.model) {
		if strings.EqualFold(strings.TrimPrefix(md.ID, "dymo-"), sku) {
			return &md
		}
	}
	return &devicedb.Media{ID: "unknown", Name: "DYMO " + sku}
}

// ask sends ESC A arg and reads the 32-byte reply. Silence (a one-way interface) is driver.ErrNoReadback.
func ask(t driver.Transport, arg byte) (status550, error) {
	if _, err := t.Write([]byte{esc, 'A', arg}); err != nil {
		return status550{}, err
	}
	b := make([]byte, statusLen)
	for n := 0; n < statusLen; {
		k, err := t.Read(b[n:])
		n += k
		switch {
		case n == statusLen:
		case err == nil:
			continue // (0, nil): keep reading; the transport's timeout ends the wait
		case n == 0 && (errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, driver.ErrNoReadback)):
			return status550{}, fmt.Errorf("%w: %w", driver.ErrNoReadback, err)
		default:
			return status550{}, fmt.Errorf("status reply cut short after %d of %d bytes: %w", n, statusLen, err)
		}
	}
	return parseStatus550(b), nil
}

func (d *lw550) Status(_ context.Context, t driver.Transport) (*driver.Status, error) {
	s, err := ask(t, askStatus)
	if err != nil {
		return nil, err
	}
	st := d.toStatus(s)
	st.Via = t.Kind()
	return st, nil
}

// Encode writes the job (manual, "Print Job Structure"). Each label is one ESC D block: BPP 1, alignment
// 2 (bottom), its length in lines and its width in dots (a whole number of bytes from dot 0, covering
// the media's offset and printable width), then one line after the other, byte 0's MSB at dot 0.
func (d *lw550) Encode(w io.Writer, job *driver.Job) error { return d.encode(w, job, dryRunJob) }

func (d *lw550) encode(w io.Writer, job *driver.Job, id uint32) error {
	if err := validate(d.model, job); err != nil {
		return err
	}
	m := job.Media
	bpl := bytesPerLine(d.model, m)
	u32 := func(v int) []byte { return binary.LittleEndian.AppendUint32(nil, uint32(v)) }

	var b bytes.Buffer
	b.Write(binary.LittleEndian.AppendUint32([]byte{esc, 's'}, id))
	b.Write([]byte{esc, 'i'}) // barcode and graphics mode: part labels are mostly codes
	if pct, ok := densityPct[d.opts.Darkness]; ok {
		b.Write([]byte{esc, 'C', pct})
	} else {
		b.Write([]byte{esc, 'e'}) // default density (100 %)
	}
	for i, p := range job.Pages {
		lines := p.Bounds().Dy()
		b.Write([]byte{esc, 'n'})
		b.Write(binary.LittleEndian.AppendUint16(nil, uint16(i+1)))
		b.Write([]byte{esc, 'D', 1, 2})
		b.Write(u32(lines))
		b.Write(u32(bpl * 8))
		for y := range lines {
			b.Write(packLine(p, y, m.OffsetPins, bpl))
		}
		if i < len(job.Pages)-1 {
			b.Write([]byte{esc, 'G'}) // next label into print position
		} else {
			b.Write([]byte{esc, 'E'}) // last label out to the tear bar
		}
	}
	b.Write([]byte{esc, 'Q'})
	_, err := w.Write(b.Bytes())
	return err
}

// Print takes the printer's lock (ESC A 1, answered with state 0 once granted), sends the job and waits
// for the printer to go back to idle after printing it: confirmed when it was seen printing this job and
// then idle without a fault. A printer that doesn't answer the lock request (a one-way interface) is sent
// the job blind. If sending fails halfway, nothing more is sent: the printer drops a half-sent job when
// the connection closes (TCP) or the device is closed (USB).
func (d *lw550) Print(ctx context.Context, t driver.Transport, job *driver.Job) (*driver.Result, error) {
	// a fresh, non-zero job ID (0 means "idle" in the status), so an older job's replies can't confirm this one
	id := uint32(time.Now().UnixNano()>>10) | 1
	var b bytes.Buffer
	if err := d.encode(&b, job, id); err != nil {
		return nil, err
	}
	res := &driver.Result{Pages: len(job.Pages), Media: job.Media.ID, Bytes: b.Len(),
		Message: "sent (unconfirmed: printer gives no status)"}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	readback := true
	if err := d.lock(ctx, t, job); errors.Is(err, driver.ErrNoReadback) {
		readback = false
	} else if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		if readback {
			_, _ = t.Write([]byte{esc, 'Q'}) // give the lock back
		}
		return nil, err
	}
	if _, err := t.Write(b.Bytes()); err != nil {
		return nil, &driver.Error{Code: driver.CommsError, Detail: err.Error()}
	}
	if !readback {
		return res, nil
	}
	return d.wait(ctx, t, res, id)
}

// lock asks for the lock until the printer grants it (state 0) or lockWait passes. A roll swapped since
// the status read the job was rendered for is MEDIA_MISMATCH: another known roll than the job's media,
// or another SKU than that status reported.
func (d *lw550) lock(ctx context.Context, t driver.Transport, job *driver.Job) error {
	deadline := time.Now().Add(lockWait)
	for {
		s, err := ask(t, askLock)
		if errors.Is(err, driver.ErrNoReadback) {
			return err
		}
		if err != nil {
			return &driver.Error{Code: driver.CommsError, Detail: err.Error()}
		}
		if code, detail := s.fault(); code != driver.OK {
			return &driver.Error{Code: code, Detail: detail}
		}
		if s.state == stIdle {
			if msg := d.swapped(s.sku, job); msg != "" {
				_, _ = t.Write([]byte{esc, 'Q'}) // give the lock back
				return &driver.Error{Code: driver.MediaMismatch, Detail: msg}
			}
			return nil
		}
		if !time.Now().Before(deadline) {
			return &driver.Error{Code: driver.Busy, Detail: fmt.Sprintf("printer busy (state %d): another job or waking up", s.state)}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// swapped says how the roll now loaded (its SKU) differs from the one the job is for; "" if it doesn't.
func (d *lw550) swapped(sku string, job *driver.Job) string {
	if sku == "" {
		return ""
	}
	if got := d.mediaFor(sku); got.ID != "unknown" && got.ID != job.Media.ID {
		return fmt.Sprintf("%s is loaded now, the job is for %s", got.ID, job.Media.ID)
	}
	if job.Status != nil {
		if before, ok := strings.CutPrefix(job.Status.MediaType, "SKU "); ok && !strings.EqualFold(before, sku) {
			return fmt.Sprintf("the roll was swapped (SKU %s, was %s)", sku, before)
		}
	}
	return ""
}

// wait polls the status until the printer is idle again after printing the job.
func (d *lw550) wait(ctx context.Context, t driver.Transport, res *driver.Result, id uint32) (*driver.Result, error) {
	sent := time.Now()
	deadline := sent.Add(doneWait + time.Duration(res.Pages)*perLabel)
	printed := false
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			res.Message = "sent (unconfirmed: stopped waiting for the printer)"
			return res, nil
		case <-time.After(pollEvery):
		}
		s, err := ask(t, askStatus)
		if errors.Is(err, driver.ErrNoReadback) {
			continue
		}
		if err != nil {
			return nil, &driver.Error{Code: driver.CommsError, Detail: err.Error()}
		}
		if code, detail := s.fault(); code != driver.OK {
			return nil, &driver.Error{Code: code, Detail: detail}
		}
		switch s.state {
		case stPrinting, stBusy:
			printed = printed || s.job == id
		case stCancel:
			return nil, &driver.Error{Code: driver.Unknown, Detail: "job cancelled on the printer"}
		case stIdle, stUnlocked:
			if !printed && time.Since(sent) < startWait {
				continue // the printer may not have started on the job yet
			}
			if printed {
				res.Confirmed, res.Message = true, "printed"
			} else {
				res.Message = "sent (unconfirmed: printer idle with no error, never seen printing it)"
			}
			if s.bay == 6 || s.bay == 7 {
				res.Warnings = append(res.Warnings, fmt.Sprintf("label roll almost empty (%d left)", s.remaining))
			}
			return res, nil
		}
	}
	res.Message = "sent (unconfirmed: printer still busy)"
	return res, nil
}
