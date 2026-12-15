package usb

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestSerialSysfs: a CDC ACM port (class/tty/ttyACM0/device is the USB interface) with a by-id link, and a
// USB-serial adapter (ttyUSB0's device sits one level below its interface) without one.
func TestSerialSysfs(t *testing.T) {
	root := t.TempDir()
	sys, dev := filepath.Join(root, "sys"), filepath.Join(root, "dev")
	usbDev := func(name, vid, pid, serial string) string {
		d := filepath.Join(sys, "devices", "usb1", name)
		must(t, os.MkdirAll(d, 0o755))
		must(t, os.WriteFile(filepath.Join(d, "idVendor"), []byte(vid+"\n"), 0o644))
		must(t, os.WriteFile(filepath.Join(d, "idProduct"), []byte(pid+"\n"), 0o644))
		if serial != "" {
			must(t, os.WriteFile(filepath.Join(d, "serial"), []byte(serial+"\n"), 0o644))
		}
		return d
	}
	tty := func(name, device string) {
		must(t, os.MkdirAll(device, 0o755))
		d := filepath.Join(sys, "class", "tty", name)
		must(t, os.MkdirAll(d, 0o755))
		must(t, os.Symlink(device, filepath.Join(d, "device")))
		must(t, os.WriteFile(filepath.Join(dev, name), nil, 0o644))
	}
	must(t, os.MkdirAll(filepath.Join(dev, "serial", "by-id"), 0o755))
	acm := usbDev("1-1.2", "3513", "0002", "ABC123")
	tty("ttyACM0", filepath.Join(acm, "1-1.2.1.0"))
	must(t, os.Symlink(filepath.Join(dev, "ttyACM0"), filepath.Join(dev, "serial", "by-id", "usb-NIIMBOT_B21S_ABC123-if00")))
	ftdi := usbDev("1-1.3", "0403", "6001", "")
	tty("ttyUSB0", filepath.Join(ftdi, "1-1.3.1.0", "ttyUSB0"))
	tty("ttyACM1", filepath.Join(sys, "devices", "platform", "gadget")) // no USB device above it: skipped

	want := []SerialPort{
		{Device: filepath.Join(dev, "serial", "by-id", "usb-NIIMBOT_B21S_ABC123-if00"), USBID: "3513:0002", Serial: "ABC123"},
		{Device: filepath.Join(dev, "ttyUSB0"), USBID: "0403:6001"},
	}
	if got := serialSysfs(sys, dev); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}
