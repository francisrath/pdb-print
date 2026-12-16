package usb

import "testing"

func TestUSBIDSerial(t *testing.T) {
	for _, c := range []struct{ name, id, parent, usbID, serial string }{
		{"composite: serial on the parent", `USB\VID_04F9&PID_209C&MI_00\7&94CFD79&1&0000`, `USB\VID_04F9&PID_209C\A1B2C3`, "04f9:209c", "A1B2C3"},
		{"plain: serial on the device", `USB\VID_04F9&PID_200F\A1B2C3`, `USB\VID_8087&PID_0024\5&1515240A&0&1`, "04f9:200f", "A1B2C3"},
		{"no serial: generated id", `USB\VID_0922&PID_0020\6&2B0CA1B2&0&3`, "", "0922:0020", ""},
		{"lowercase", `usb\vid_04f9&pid_209c&mi_00\7&1&0`, `usb\vid_04f9&pid_209c\x9`, "04f9:209c", "x9"},
		{"not usb", `HID\FOO`, "", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if id, s := usbIDSerial(c.id, c.parent); id != c.usbID || s != c.serial {
				t.Errorf("got %q %q, want %q %q", id, s, c.usbID, c.serial)
			}
		})
	}
}

func TestPortUSBIDSerial(t *testing.T) {
	for _, c := range []struct{ name, id, parent, usbID, serial string }{
		{"CDC function of a composite device", `USB\VID_3513&PID_0002&MI_00\7&3B12720D&0&0000`, `USB\VID_3513&PID_0002\S1`, "3513:0002", "S1"},
		{"FTDI bus driver", `FTDIBUS\VID_0403+PID_6001+A123\0000`, `USB\VID_0403&PID_6001\A123`, "0403:6001", "A123"},
		{"built-in port", `ACPI\PNP0501\1`, `ACPI\PNP0A08\0`, "", ""},
		{"Bluetooth virtual port under a USB radio", `BTHENUM\{00001101-0000-1000-8000-00805F9B34FB}_LOCALMFG&0002\7&1&0&000000000000_00000000`, `USB\VID_8087&PID_0026\5&1&0&10`, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if id, s := portUSBIDSerial(c.id, c.parent); id != c.usbID || s != c.serial {
				t.Errorf("got %q %q, want %q %q", id, s, c.usbID, c.serial)
			}
		})
	}
}

func TestParse1284Reply(t *testing.T) {
	for in, want := range map[string]string{
		"\x8d\x8dMFG:Brother;MDL:QL-810W;\x00": "MFG:Brother;MDL:QL-810W;",
		"\x33\x33MFG:Brother;CMD:PT-CBP; ":     "MFG:Brother;CMD:PT-CBP;",
		"\x00":                                 "",
		"":                                     "",
	} {
		if got := parse1284Reply([]byte(in)); got != want {
			t.Errorf("parse1284Reply(%q) = %q, want %q", in, got, want)
		}
	}
}
