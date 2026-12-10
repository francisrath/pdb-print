// Package snmp reads printer state over SNMP (standard Host-Resources and Printer MIBs).
// Network Brother QLs never answer status on port 9100, but they do report the loaded
// roll, errors and printing progress here.
package snmp

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/francisrath/pdb-print/internal/devicedb"
	"github.com/francisrath/pdb-print/internal/driver"
	"github.com/gosnmp/gosnmp"
)

const (
	oidDeviceDescr  = "1.3.6.1.2.1.25.3.2.1.3.1"    // hrDeviceDescr
	oidDeviceStatus = "1.3.6.1.2.1.25.3.2.1.5.1"    // hrDeviceStatus: running(2) warning(3) testing(4) down(5)
	oidPrinterState = "1.3.6.1.2.1.25.3.5.1.1.1"    // hrPrinterStatus: other(1) unknown(2) idle(3) printing(4) warmup(5)
	oidDisplay      = "1.3.6.1.2.1.43.16.5.1.2.1.1" // prtConsoleDisplayBufferText
	oidMediaName    = "1.3.6.1.2.1.43.8.2.1.12.1.1" // prtInputMediaName
	oidAlertCodes   = "1.3.6.1.2.1.43.18.1.1.7"     // prtAlertCode (table)
)

// State is one SNMP snapshot of a printer.
type State struct {
	Model     string
	Down      bool // hrDeviceStatus = down(5)
	Printing  bool // hrPrinterStatus printing(4), or other(1) = BUSY while cutting
	Idle      bool // hrPrinterStatus idle(3)
	Progress  bool // hrPrinterStatus answered: Printing and Idle mean something (the QL-580N lacks it)
	Display   string
	MediaName string // e.g. `29mm / 1.1"`
	Alerts    []int  // prtAlertCode values, 0s dropped
}

// Client reads one device over SNMP. It tries v2c first and falls back to v1 (the
// QL-580N answers only v1), then keeps to the version that answered, so a v1 device
// pays for the v2c timeout once per Client. Safe for concurrent use.
type Client struct {
	Host      string
	Community string        // "" = "public"
	Timeout   time.Duration // per request
	Port      uint16        // 0 = 161

	mu      sync.Mutex
	version gosnmp.SnmpVersion
	known   bool // version answered before
}

// Query reads the printer's state.
func (c *Client) Query(ctx context.Context) (*State, error) {
	return withFallback(ctx, c, query)
}

func query(g *gosnmp.GoSNMP) (*State, error) {
	variables, err := get(g, []string{oidDeviceDescr, oidDeviceStatus, oidPrinterState, oidDisplay, oidMediaName})
	if err != nil {
		return nil, err
	}
	s := &State{}
	for _, v := range variables {
		switch strings.TrimPrefix(v.Name, ".") {
		case oidDeviceDescr:
			s.Model = str(v)
		case oidDeviceStatus:
			s.Down = num(v) == 5
		case oidPrinterState:
			s.Progress = v.Type == gosnmp.Integer
			s.Idle, s.Printing = num(v) == 3, num(v) == 4 || num(v) == 1
		case oidDisplay:
			s.Display = strings.TrimSpace(str(v))
		case oidMediaName:
			s.MediaName = str(v)
		}
	}
	if s.Model == "" {
		return nil, errors.New("no printer data (wrong community?)")
	}
	// GETNEXT walk (the QL-810W doesn't answer GETBULK). Best effort: one lost UDP packet
	// here mustn't discard the state from the Get above; Problem() still reports a down
	// printer without its alert code.
	_ = g.Walk(oidAlertCodes, func(v gosnmp.SnmpPDU) error {
		if c := num(v); c != 0 {
			s.Alerts = append(s.Alerts, c)
		}
		return nil
	})
	return s, nil
}

func str(v gosnmp.SnmpPDU) string {
	if b, ok := v.Value.([]byte); ok {
		return string(b)
	}
	return ""
}

func num(v gosnmp.SnmpPDU) int { return int(gosnmp.ToBigInt(v.Value).Int64()) }

// alertCodes maps IANA PrtAlertCodeTC values to normalised codes.
var alertCodes = map[int]struct {
	code   driver.Code
	detail string
}{
	3: {driver.CoverOpen, "cover open"}, 501: {driver.CoverOpen, "cover open"},
	8: {driver.PaperJam, "jam"}, 815: {driver.PaperJam, "media jam"},
	802: {driver.MediaMismatch, "wrong media loaded for this job (clear the error on the printer)"},
	804: {driver.MediaMismatch, "wrong media type loaded"},
	809: {driver.MediaMismatch, "printer asks for a media change"},
	808: {driver.NoMedia, "media empty"},
	807: {driver.MediaEndSoon, "media low"},
}

// Problem returns why the printer can't print now, or nil.
func (s *State) Problem() *driver.Error {
	for _, a := range s.Alerts {
		if m, ok := alertCodes[a]; ok && m.code != driver.MediaEndSoon {
			return &driver.Error{Code: m.code, Detail: m.detail}
		}
	}
	if s.Down {
		return &driver.Error{Code: driver.Unknown, Detail: fmt.Sprintf("printer error (%s, alerts %v)", s.Display, s.Alerts)}
	}
	return nil
}

// Seen on a QL-810W: `29mm / 1.1"` (continuous), `29mm x 90mm / 1.1" x 3.5"` (die-cut).
var mediaRe = regexp.MustCompile(`^\s*(\d+)\s*mm(?:\s*[x×]\s*(\d+)\s*mm)?`)

// LoadedMedia parses the roll the printer reports into kind and size in mm.
// Verified on hardware for DK-22210 and DK-11201; a name that doesn't parse falls back
// to the configured media.
func (s *State) LoadedMedia() (kind devicedb.MediaKind, widthMM, lengthMM int, ok bool) {
	m := mediaRe.FindStringSubmatch(s.MediaName)
	if m == nil {
		return "", 0, 0, false
	}
	widthMM, _ = strconv.Atoi(m[1])
	if m[2] == "" {
		return devicedb.Continuous, widthMM, 0, true
	}
	lengthMM, _ = strconv.Atoi(m[2])
	return devicedb.DieCut, widthMM, lengthMM, true
}

const oidSysDescr = "1.3.6.1.2.1.1.1.0"

// Describe returns what a device says about itself, for discovery: the printer-MIB device
// description (Brother: "Brother QL-810W") and sysDescr (Brother: the network card, e.g.
// "Brother NC-36002w, Firmware …"), joined with "; ". Either may be missing.
func (c *Client) Describe(ctx context.Context) (string, error) {
	return withFallback(ctx, c, describe)
}

func describe(g *gosnmp.GoSNMP) (string, error) {
	variables, err := get(g, []string{oidDeviceDescr, oidSysDescr})
	if err != nil {
		return "", err
	}
	var parts []string
	for _, v := range variables {
		if v.Type == gosnmp.OctetString {
			if t := strings.TrimSpace(str(v)); t != "" {
				parts = append(parts, t)
			}
		}
	}
	if len(parts) == 0 {
		return "", errors.New("no description")
	}
	return strings.Join(parts, "; "), nil
}

func withFallback[T any](ctx context.Context, c *Client, read func(*gosnmp.GoSNMP) (T, error)) (T, error) {
	attempt := func(version gosnmp.SnmpVersion) (T, error) {
		community, port := c.Community, c.Port
		if community == "" {
			community = "public"
		}
		if port == 0 {
			port = 161
		}
		g := &gosnmp.GoSNMP{Target: c.Host, Port: port, Community: community, Version: version,
			Timeout: c.Timeout, Retries: 0, Context: ctx}
		if err := g.Connect(); err != nil {
			var zero T
			return zero, err
		}
		defer g.Conn.Close()
		return read(g)
	}

	c.mu.Lock()
	version, known := c.version, c.known
	c.mu.Unlock()
	if known {
		value, err := attempt(version)
		if err != nil {
			return value, fmt.Errorf("snmp %s: %w", c.Host, err)
		}
		return value, nil
	}
	remember := func(v gosnmp.SnmpVersion) {
		c.mu.Lock()
		c.version, c.known = v, true
		c.mu.Unlock()
	}
	value, v2Err := attempt(gosnmp.Version2c)
	if v2Err == nil {
		remember(gosnmp.Version2c)
		return value, nil
	}
	if err := ctx.Err(); err != nil {
		return value, err
	}
	value, v1Err := attempt(gosnmp.Version1)
	if v1Err != nil {
		return value, fmt.Errorf("snmp %s: v2c: %w; v1: %w", c.Host, v2Err, v1Err)
	}
	remember(gosnmp.Version1)
	return value, nil
}

func get(g *gosnmp.GoSNMP, oids []string) ([]gosnmp.SnmpPDU, error) {
	for len(oids) > 0 {
		res, err := g.Get(oids)
		if err != nil {
			return nil, err
		}
		if res.Error == gosnmp.NoError {
			return res.Variables, nil
		}
		// In v1, a missing OID fails the entire request. Drop the OID named by
		// the one-based error index and retry the remaining fields.
		index := int(res.ErrorIndex) - 1
		if g.Version != gosnmp.Version1 || res.Error != gosnmp.NoSuchName || index < 0 || index >= len(oids) {
			return nil, fmt.Errorf("GET returned %s (index %d)", res.Error, res.ErrorIndex)
		}
		oids = slices.Delete(oids, index, index+1)
	}
	return nil, nil
}
