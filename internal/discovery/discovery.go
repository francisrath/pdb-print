// Package discovery finds printers on USB (Linux sysfs), the local network and Bluetooth (LE and Classic), and names
// them from the device database. It is passive: it never writes to a printer.
package discovery

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/francisrath/pdb-print/internal/blecore"
	"github.com/francisrath/pdb-print/internal/devicedb"
	"github.com/francisrath/pdb-print/internal/driver"
	"github.com/francisrath/pdb-print/internal/snmp"
	"github.com/francisrath/pdb-print/internal/transport/ble"
	"github.com/francisrath/pdb-print/internal/transport/bt"
	"github.com/francisrath/pdb-print/internal/transport/usb"
)

// Candidate statuses.
const (
	Supported = "supported" // known model with a driver in this build
	NoDriver  = "no-driver" // known model, no driver yet
	Unknown   = "unknown"   // not in the device database (or didn't say what it is)
)

type Candidate struct {
	Kind      string            `json:"kind"` // usb | serial | tcp | ble | bt
	Device    string            `json:"device,omitempty"`
	Host      string            `json:"host,omitempty"`
	Port      int               `json:"port,omitempty"`
	USBID     string            `json:"usb_id,omitempty"`
	Serial    string            `json:"serial,omitempty"`
	IEEE1284  map[string]string `json:"ieee1284,omitempty"`
	SNMPDescr string            `json:"snmp_descr,omitempty"`
	Address   string            `json:"address,omitempty"`  // ble: MAC, or a CoreBluetooth UUID on macOS; bt: MAC
	BLEName   string            `json:"ble_name,omitempty"` // ble: the advertised name
	BTName    string            `json:"bt_name,omitempty"`  // bt: the device's name
	Model     *devicedb.Model   `json:"-"`
	ModelID   string            `json:"model,omitempty"`
	Status    string            `json:"status"`
	Note      string            `json:"note,omitempty"` // instead of a transport line, when there is none to give
}

// Name is how to show the printer: its model, else what it says about itself (IEEE 1284, or the
// SNMP description up to its first ";": Brother appends the network card and firmware, or the
// advertised Bluetooth name), else "?".
func (c *Candidate) Name() string {
	name := cmp.Or(c.ModelID, c.BLEName, c.BTName)
	if name == "" && c.IEEE1284["MDL"] != "" {
		name = strings.TrimSpace(c.IEEE1284["MFG"] + " " + c.IEEE1284["MDL"])
	}
	if name == "" {
		name, _, _ = strings.Cut(c.SNMPDescr, ";")
		name = strings.TrimSpace(name)
	}
	if name == "" {
		return "?"
	}
	return name
}

func (c *Candidate) setModel(m *devicedb.Model) {
	c.Model, c.Status = m, Unknown
	if m == nil {
		return
	}
	c.ModelID, c.Status = m.ID, NoDriver
	if slices.Contains(driver.Families(), m.Driver) {
		c.Status = Supported
	}
}

// USB lists the usblp printers in sysfs ("" = /sys), named by USB id, then IEEE 1284 model.
func USB(db *devicedb.DB, sysfs string) ([]Candidate, error) {
	ps, err := usb.List(sysfs)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for _, p := range ps {
		c := Candidate{Kind: "usb", Device: p.Device, USBID: p.USBID, Serial: p.Serial, IEEE1284: p.IEEE1284}
		c.setModel(byUSB(db, p.USBID, p.IEEE1284["MDL"]))
		out = append(out, c)
	}
	return out, nil
}

// PreferWired drops from radio (Bluetooth candidates) a printer that wired (USB and serial candidates)
// also lists: one whose advertised name is that USB device's serial number. A Niimbot B21S keeps
// advertising while on USB, under its serial number; USB needs no search, so that entry is kept.
func PreferWired(wired, radio []Candidate) []Candidate {
	return slices.DeleteFunc(radio, func(r Candidate) bool {
		name := cmp.Or(r.BLEName, r.BTName)
		return name != "" && slices.ContainsFunc(wired, func(w Candidate) bool {
			return (w.Kind == "usb" || w.Kind == "serial") && w.Serial != "" && strings.EqualFold(w.Serial, name)
		})
	})
}

// OtherPorts drops from ports (serial.Ports()) the ones a printer in found is on: a serial candidate's
// device, and on macOS the port it makes for a paired Bluetooth Classic printer, /dev/cu.<name> with
// spaces as dashes, so the bt entry isn't listed again as an unknown port. An unknown
// bt printer keeps its port: that line is the only config hint it gets.
func OtherPorts(found []Candidate, ports []string) []string {
	return slices.DeleteFunc(ports, func(p string) bool {
		return slices.ContainsFunc(found, func(c Candidate) bool {
			switch c.Kind {
			case "serial":
				return c.Device == p
			case "bt":
				return c.Status != Unknown && c.BTName != "" && p == "/dev/cu."+strings.ReplaceAll(c.BTName, " ", "-")
			}
			return false
		})
	})
}

// LinkSerial joins USB printers to their USB serial ports (ports: usb.SerialPorts()). A printer that prints
// over its serial port (devicedb transports serial, not usb; a Niimbot B21S, whose USB printer interface
// isn't used) becomes one serial candidate on that port, also when the system listed no printer interface
// for it; without its port it stays a usb candidate with a note. rest are the ports no printer claimed.
func LinkSerial(db *devicedb.DB, cs []Candidate, ports []usb.SerialPort) (out []Candidate, rest []usb.SerialPort) {
	same := func(c Candidate, p usb.SerialPort) bool {
		return c.USBID == p.USBID && (c.Serial == "" || p.Serial == "" || c.Serial == p.Serial)
	}
	var linked []Candidate
	for _, p := range ports {
		m := byUSB(db, p.USBID, "")
		if m == nil || !slices.Contains(m.Transports, "serial") {
			rest = append(rest, p)
			continue
		}
		c := Candidate{Kind: "serial", Device: p.Device, USBID: p.USBID, Serial: p.Serial}
		c.setModel(m)
		linked = append(linked, c)
	}
	for _, c := range cs {
		if c.Kind != "usb" || c.Model == nil || slices.Contains(c.Model.Transports, "usb") {
			out = append(out, c)
			continue
		}
		if slices.ContainsFunc(ports, func(p usb.SerialPort) bool {
			return same(c, p) && slices.ContainsFunc(linked, func(l Candidate) bool { return l.Device == p.Device })
		}) {
			continue // listed as its serial port
		}
		c.Status = NoDriver
		c.Note = "prints over its USB serial port, which wasn't found: check the cable, then set transport: {kind: serial, device: …}"
		out = append(out, c)
	}
	return append(out, linked...), rest
}

func byUSB(db *devicedb.DB, usbID, mdl string) *devicedb.Model {
	var byMDL *devicedb.Model
	for _, id := range db.ModelIDs() {
		m, _ := db.Model(id)
		if slices.Contains(m.Match.USB, usbID) {
			return m
		}
		if mdl != "" && m.Match.IEEE1284Model == mdl {
			byMDL = m
		}
	}
	if byMDL == nil {
		byMDL, _ = db.ModelByZebraMDL(mdl) // Zebras without a known USB id
	}
	return byMDL
}

// Options for Network and Bluetooth. Network's zero values: the host's LAN subnets (LocalSubnets), port
// 9100, 1 s per connect, 256 at a time (a /24 in about a second), 30 s in all, real TCP and SNMP (community public). BLE and BT
// use only Timeout (0 = BLEScan for LE, 8 s for Classic) and ScanBLE / ScanBT.
type Options struct {
	Subnets     []netip.Prefix // IPv4, at most /22 each (1024 addresses)
	Timeout     time.Duration  // the whole scan (BLE: how long to listen)
	Port        int
	DialTimeout time.Duration
	Workers     int
	Dial        func(ctx context.Context, addr string) (net.Conn, error)
	SysDescr    func(ctx context.Context, host string) (string, error) // nil = SNMP device description + sysDescr
	// ScanBLE lists the Bluetooth LE devices seen within timeout (BLE); nil = ble.Scan.
	ScanBLE func(ctx context.Context, timeout time.Duration) ([]blecore.Advert, error)
	// ScanBT lists the Bluetooth Classic devices known or found within timeout (BT); nil = bt.Scan.
	ScanBT func(ctx context.Context, timeout time.Duration) ([]bt.Device, error)
}

// Network finds hosts with the print port open and names them from their SNMP sysDescr.
// It only connects and closes; nothing is sent to the print port.
func Network(ctx context.Context, db *devicedb.DB, o Options) ([]Candidate, error) {
	if o.Subnets == nil {
		o.Subnets = LocalSubnets()
	}
	for _, p := range o.Subnets {
		if !p.Addr().Is4() {
			return nil, fmt.Errorf("subnet %s: only IPv4 networks can be scanned", p)
		}
		if p.Bits() < 22 {
			return nil, fmt.Errorf("subnet %s is too large to scan (at most /22, 1024 addresses)", p)
		}
	}
	if o.Timeout == 0 {
		o.Timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	if o.Port == 0 {
		o.Port = 9100
	}
	if o.DialTimeout == 0 {
		o.DialTimeout = time.Second // a printer on Wi-Fi that dozes can take several hundred ms to answer
	}
	if o.Workers == 0 {
		o.Workers = 256
	}
	if o.Dial == nil {
		var d net.Dialer
		o.Dial = func(ctx context.Context, addr string) (net.Conn, error) { return d.DialContext(ctx, "tcp", addr) }
	}
	if o.SysDescr == nil {
		o.SysDescr = func(ctx context.Context, host string) (string, error) {
			return (&snmp.Client{Host: host, Timeout: time.Second}).Describe(ctx)
		}
	}
	var (
		mu   sync.Mutex
		out  []Candidate
		wg   sync.WaitGroup
		sema = make(chan struct{}, o.Workers)
	)
scan:
	for _, p := range o.Subnets {
		for a := p.Masked().Addr(); p.Contains(a); a = a.Next() {
			select {
			case sema <- struct{}{}:
			case <-ctx.Done():
				break scan
			}
			wg.Add(1)
			go func(a netip.Addr) {
				defer func() { <-sema; wg.Done() }()
				dctx, cancel := context.WithTimeout(ctx, o.DialTimeout)
				conn, err := o.Dial(dctx, net.JoinHostPort(a.String(), strconv.Itoa(o.Port)))
				cancel()
				if err != nil {
					return
				}
				_ = conn.Close()
				c := Candidate{Kind: "tcp", Host: a.String(), Port: o.Port}
				if descr, err := o.SysDescr(ctx, a.String()); err == nil {
					c.SNMPDescr = descr
				}
				c.setModel(bySNMP(db, c.SNMPDescr))
				mu.Lock()
				out = append(out, c)
				mu.Unlock()
			}(a)
		}
	}
	wg.Wait()
	slices.SortFunc(out, func(x, y Candidate) int {
		return netip.MustParseAddr(x.Host).Compare(netip.MustParseAddr(y.Host))
	})
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return out, nil // the time limit just ends the scan
	}
	return out, ctx.Err()
}

func bySNMP(db *devicedb.DB, descr string) *devicedb.Model {
	if descr == "" {
		return nil
	}
	for _, id := range db.ModelIDs() {
		m, _ := db.Model(id)
		if m.MatchesSNMP(descr) {
			return m
		}
	}
	return nil
}

// BLEScan is how long discovery listens for Bluetooth LE printers by default. A Niimbot B21S
// advertises only now and then: an 8 s scan missed it about one time in three.
const BLEScan = 20 * time.Second

// BLE lists Bluetooth LE printers from a passive scan of o.Timeout (0 = BLEScan): devices whose advertised
// name matches a model, and unknown ones advertising the cat printers' service ae30. Without a usable
// adapter the error wraps blecore.ErrNoBluetooth (see BLENote).
func BLE(ctx context.Context, db *devicedb.DB, o Options) ([]Candidate, error) {
	if o.Timeout == 0 {
		o.Timeout = BLEScan
	}
	if o.ScanBLE == nil {
		o.ScanBLE = ble.Scan
	}
	ads, err := o.ScanBLE(ctx, o.Timeout)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for _, a := range ads {
		m, _ := db.ModelByBLEName(a.Name)
		if m == nil && !slices.ContainsFunc(a.Services, isCatService) {
			continue // phones, headphones, …
		}
		c := Candidate{Kind: "ble", Address: a.Address, BLEName: a.Name}
		c.setModel(m)
		out = append(out, c)
	}
	return out, nil
}

// isCatService: service ae30, short or in the 128-bit Bluetooth base form.
func isCatService(u string) bool {
	u = strings.ToLower(u)
	return u == "ae30" || u == "0000ae30-0000-1000-8000-00805f9b34fb"
}

// BT lists Bluetooth Classic printers known to the OS or found in an inquiry of o.Timeout (0 = 8 s):
// devices whose name matches a model, and unknown ones whose class of device is imaging with the printer
// bit or the serial port (SPP, Linux only). Phones, headphones and the like are dropped. Without a usable
// adapter the error wraps blecore.ErrNoBluetooth.
func BT(ctx context.Context, db *devicedb.DB, o Options) ([]Candidate, error) {
	cs, _, err := classicScan(ctx, db, o)
	return cs, err
}

// classicScan is BT, plus every Classic device the scan saw.
func classicScan(ctx context.Context, db *devicedb.DB, o Options) ([]Candidate, []bt.Device, error) {
	if o.Timeout == 0 {
		o.Timeout = 8 * time.Second
	}
	if o.ScanBT == nil {
		o.ScanBT = bt.Scan
	}
	devs, err := o.ScanBT(ctx, o.Timeout)
	if err != nil {
		return nil, nil, err
	}
	var out []Candidate
	for _, d := range devs {
		m, _ := db.ModelByBTName(d.Name)
		imaging := d.Class>>8&0x1f == 0x06 // major device class imaging
		if m == nil && !(imaging && (d.Class&0x80 != 0 || d.SPP)) {
			continue
		}
		if le, _ := db.ModelByBLEName(d.Name); m == nil && le != nil && !slices.Contains(le.Transports, "bt") {
			continue // the Classic side of a printer we use over LE (a Niimbot B21S answers both): listed as ble
		}
		c := Candidate{Kind: "bt", Address: d.Address, BTName: d.Name}
		c.setModel(m)
		out = append(out, c)
	}
	return out, devs, nil
}

// Bluetooth runs BLE and BT at once, in one scan window. A scan that fails is a note, not an error: note
// says which printers weren't searched and why ("" = all were), err has the scans' errors for a report.
//
// While both run, BlueZ searches LE and Classic together and the LE scan also reports Classic devices:
// a Niimbot B21S showed up twice, at its LE address and at its Classic one. A BLE entry at the address of a
// Classic device BlueZ hasn't seen over LE is dropped.
func Bluetooth(ctx context.Context, db *devicedb.DB, o Options) (cs []Candidate, note string, err error) {
	var classic []Candidate
	var devs []bt.Device
	var classicErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		classic, devs, classicErr = classicScan(ctx, db, o)
	}()
	cs, bleErr := BLE(ctx, db, o)
	<-done
	cs = slices.DeleteFunc(cs, func(c Candidate) bool {
		return slices.ContainsFunc(devs, func(d bt.Device) bool { return !d.LE && strings.EqualFold(d.Address, c.Address) })
	})
	return append(cs, classic...), notes(bleErr, classicErr), errors.Join(bleErr, classicErr)
}

// notes: one note when both scans found no usable Bluetooth, else one per failed scan.
func notes(bleErr, btErr error) string {
	switch {
	case errors.Is(bleErr, blecore.ErrNoBluetooth) && errors.Is(btErr, blecore.ErrNoBluetooth):
		return note("Bluetooth printers", bleErr)
	case bleErr != nil && btErr != nil:
		return note("Bluetooth LE printers", bleErr) + "\n" + note("Bluetooth Classic printers", btErr)
	case bleErr != nil:
		return note("Bluetooth LE printers", bleErr)
	case btErr != nil:
		return note("Bluetooth Classic printers", btErr)
	}
	return ""
}

// note says why what wasn't searched, for a line beside the other results.
func note(what string, err error) string {
	if errors.Is(err, blecore.ErrNoBluetooth) {
		return what + " not searched: Bluetooth is off or this computer has none (" + err.Error() + ")"
	}
	return what + " not searched: " + err.Error()
}

// LocalSubnets are the host's non-loopback IPv4 subnets, each at most a /24, without those of virtual
// machine, container and VPN interfaces (see lanSubnets).
func LocalSubnets() []netip.Prefix {
	var ifs []iface
	all, _ := net.Interfaces()
	for _, ifc := range all {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		f := iface{Name: ifc.Name, PointToPoint: ifc.Flags&net.FlagPointToPoint != 0}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if p, err := netip.ParsePrefix(n.String()); err == nil && p.Addr().Is4() {
					f.Prefixes = append(f.Prefixes, p)
				}
			}
		}
		ifs = append(ifs, f)
	}
	return lanSubnets(ifs)
}

// iface is what lanSubnets needs from a network interface (up, not loopback).
type iface struct {
	Name         string
	PointToPoint bool
	Prefixes     []netip.Prefix
}

// virtualNames are interface names (lower case) of virtual machine, container and VPN networks, where no
// label printer sits: Docker, Podman, libvirt, LXC, Kubernetes, VirtualBox, VMware, Parallels, Hyper-V and
// WSL ("vEthernet (…)"), WireGuard, Tailscale, ZeroTier, OpenVPN tun/tap.
var virtualNames = regexp.MustCompile(`^(docker|br-|veth|virbr|vnet|lxc|lxd|cni|flannel|cali|podman|vboxnet|vmnet|vmenet|vethernet|wg|tailscale|zt|tun|tap|utun|ipsec|gif|stf|anpi)|^bridge1\d\d$|virtualbox|vmware|hyper-v|wsl|parallels|tailscale|zerotier|wireguard|openvpn`)

// cgnat is 100.64.0.0/10: Tailscale's addresses (and carrier-grade NAT, never a printer LAN).
var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// lanSubnets are the subnets worth scanning for printers: each interface's IPv4 subnets, at most a /24
// each (capTo24), leaving out point-to-point links (VPNs), interfaces named like a virtual network (macOS
// bridge100+ are the shares of VM apps such as OrbStack, Docker and UTM) and Tailscale's 100.64/10.
// Searching those made the scan several times slower and never found a printer. If nothing is left (a
// LAN reached only through a virtual switch, such as a Hyper-V external switch), all subnets are scanned.
func lanSubnets(ifs []iface) []netip.Prefix {
	var all, lan []netip.Prefix
	for _, f := range ifs {
		skip := f.PointToPoint || virtualNames.MatchString(strings.ToLower(f.Name))
		for _, p := range f.Prefixes {
			all = append(all, p)
			if !skip && !cgnat.Contains(p.Addr()) {
				lan = append(lan, p)
			}
		}
	}
	if lan := capTo24(lan); len(lan) > 0 {
		return lan
	}
	return capTo24(all)
}

// capTo24 narrows each prefix to at most the /24 around its address (no host-wide /16 scans) and
// drops link-local ones (169.254/16: an adapter without DHCP, where no printer is set up).
func capTo24(ps []netip.Prefix) []netip.Prefix {
	var out []netip.Prefix
	for _, p := range ps {
		if p.Addr().IsLinkLocalUnicast() {
			continue
		}
		bits := max(p.Bits(), 24)
		q, _ := p.Addr().Prefix(bits)
		if !slices.Contains(out, q) {
			out = append(out, q)
		}
	}
	return out
}

// TransportLine is the config line that selects this printer.
func TransportLine(c Candidate) string {
	if c.Kind == "ble" {
		return fmt.Sprintf("transport: {kind: ble, name: %q, address: %q}", c.BLEName, c.Address)
	}
	if c.Kind == "bt" {
		return fmt.Sprintf("transport: {kind: bt, name: %q, address: %q}", c.BTName, c.Address)
	}
	if c.Kind == "serial" {
		return fmt.Sprintf("transport: {kind: serial, device: %q}", c.Device)
	}
	if c.Kind == "usb" {
		if c.Serial != "" {
			return fmt.Sprintf("transport: {kind: usb, usb_id: %q, serial: %q}", c.USBID, c.Serial)
		}
		return fmt.Sprintf("transport: {kind: usb, usb_id: %q}", c.USBID)
	}
	if c.Port != 0 && c.Port != 9100 {
		return fmt.Sprintf("transport: {kind: tcp, host: %s, port: %d}", c.Host, c.Port)
	}
	return fmt.Sprintf("transport: {kind: tcp, host: %s}", c.Host)
}

// Identify asks a printer what it is: a network printer with Zebra's ~HI (the reply names the model and
// its dots per mm), a USB printer with ESC/POS GS I (maker and model). Call it only after the user said
// yes: a printer that speaks another language may print the few bytes as a page. reply is the raw answer
// ("" when there was none).
func Identify(ctx context.Context, db *devicedb.DB, c Candidate) (Candidate, string, error) {
	if c.Kind == "usb" {
		return identifyUSB(ctx, db, c)
	}
	port := c.Port
	if port == 0 {
		port = 9100
	}
	conn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(c.Host, strconv.Itoa(port)))
	if err != nil {
		return c, "", err
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("~HI\r\n")); err != nil {
		return c, "", err
	}
	var reply []byte
	buf := make([]byte, 512)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for !bytes.Contains(reply, []byte{0x03}) && !bytes.Contains(reply, []byte{'\n'}) && len(reply) < 4096 {
		n, err := conn.Read(buf)
		reply = append(reply, buf[:n]...)
		if err != nil {
			break
		}
	}
	if len(bytes.TrimSpace(reply)) == 0 {
		return c, "", errors.New(`no answer to ~HI: not a Zebra, or a Zebra set to EPL only (on the printer: ! U1 setvar "device.languages" "zpl")`)
	}
	m, ok := db.ModelByHI(string(reply))
	if !ok {
		return c, string(reply), fmt.Errorf("a printer we don't know yet answered: %q", strings.TrimSpace(strings.Trim(string(reply), "\x02\x03")))
	}
	c.setModel(m)
	return c, string(reply), nil
}

func identifyUSB(ctx context.Context, db *devicedb.DB, c Candidate) (Candidate, string, error) {
	t := usb.New(c.Device)
	if err := t.Open(ctx); err != nil {
		return c, "", err
	}
	defer t.Close()
	id, answered := escposID(t)
	switch {
	case !answered:
		return c, "", errors.New("no answer to the ESC/POS identify query (GS I): not an ESC/POS printer, or one that doesn't support it")
	case id == "":
		return c, "", errors.New("the printer answered the ESC/POS identify query (GS I) without a maker or model: pick its model by hand")
	}
	m, ok := db.ModelByESCPOSID(id)
	if !ok {
		return c, id, fmt.Errorf("a printer we don't know yet answered: %q", id)
	}
	c.setModel(m)
	return c, id, nil
}

// escposID asks an ESC/POS printer for its maker and model (GS I 66, GS I 67) and returns "maker model",
// either part left out when it has none, and whether it answered at all. Answers are "_text\x00" (some
// printers leave out the "_"); "_\x00" means it has no such value.
func escposID(t io.ReadWriter) (string, bool) {
	// drop an answer nobody read (an earlier job's or program's): it would be taken for the maker
	timeout := func(d time.Duration) {
		if s, ok := t.(driver.ReadTimeoutSetter); ok {
			s.SetReadTimeout(d)
		}
	}
	timeout(200 * time.Millisecond)
	for range 64 {
		if n, _ := t.Read(make([]byte, 64)); n == 0 {
			break
		}
	}
	timeout(1500 * time.Millisecond)
	answered := false
	var parts []string
	for _, n := range []byte{66, 67} {
		if _, err := t.Write([]byte{0x1d, 'I', n}); err != nil {
			return "", false
		}
		var got []byte
		buf := make([]byte, 64)
		for read := 0; !bytes.Contains(got, []byte{0}) && read < 256; {
			k, err := t.Read(buf)
			read += k
			got = append(got, buf[:k]...)
			// a late status answer (GS r, DLE EOT: the RG-MTP80B's can come after the drain) is a control byte
			got = bytes.TrimLeftFunc(got, func(r rune) bool { return r < ' ' })
			if err != nil {
				break
			}
		}
		answered = answered || len(got) > 0
		if s, _, _ := bytes.Cut(got, []byte{0}); len(bytes.TrimPrefix(s, []byte("_"))) > 0 {
			parts = append(parts, strings.TrimSpace(string(bytes.TrimPrefix(s, []byte("_")))))
		}
	}
	return strings.Join(parts, " "), answered
}
