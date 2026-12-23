package usb

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// SerialPort is a USB serial port (CDC ACM or a USB-serial adapter) and the USB device it belongs to, so
// a printer that prints over its serial port (a Niimbot B21S) can be told apart from other serial ports.
type SerialPort struct {
	Device string // what transport kind serial opens: /dev/serial/by-id/… (else /dev/ttyACM0) on Linux, COM3 on Windows
	USBID  string // "vid:pid", lower case
	Serial string // the USB serial number, "" when the device has none
}

// SerialPorts lists the USB serial ports and their USB devices (Linux and Windows; nil elsewhere).
func SerialPorts() []SerialPort { return serialPortsNative() }

// serialSysfs reads the ttyACM and ttyUSB ports from sysfs: class/tty/<name>/device is the port's USB
// interface (ttyACM) or its usb-serial port (ttyUSB); the first parent with idVendor is the USB device. A
// port gets its /dev/serial/by-id name where dev has one, as serial.Ports lists it.
func serialSysfs(sysfs, dev string) []SerialPort {
	byID := map[string]string{}
	links, _ := filepath.Glob(filepath.Join(dev, "serial", "by-id", "*"))
	for _, l := range links {
		if t, err := filepath.EvalSymlinks(l); err == nil {
			byID[filepath.Base(t)] = l
		}
	}
	var out []SerialPort
	for _, pat := range []string{"ttyACM*", "ttyUSB*"} {
		ttys, _ := filepath.Glob(filepath.Join(sysfs, "class", "tty", pat))
		for _, tty := range ttys {
			d, err := filepath.EvalSymlinks(filepath.Join(tty, "device"))
			if err != nil {
				continue
			}
			for ; d != sysfs && d != filepath.Dir(d); d = filepath.Dir(d) {
				if _, err := os.Stat(filepath.Join(d, "idVendor")); err == nil {
					break
				}
			}
			read := func(name string) string {
				b, _ := os.ReadFile(filepath.Join(d, name))
				return strings.TrimSpace(string(b))
			}
			vid, pid := read("idVendor"), read("idProduct")
			if vid == "" || pid == "" {
				continue
			}
			name := filepath.Base(tty)
			p := SerialPort{Device: filepath.Join(dev, name), USBID: strings.ToLower(vid + ":" + pid), Serial: read("serial")}
			if l, ok := byID[name]; ok {
				p.Device = l
			}
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Device < out[j].Device })
	return out
}
