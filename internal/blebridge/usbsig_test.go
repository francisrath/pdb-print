package blebridge

import (
	"strings"
	"testing"
)

// sig builds a UsbDeviceSignature as macOS lays it out: idVendor, idProduct, the serial number's text (if
// any), the device's class triple, then one triple per interface.
func sig(serial string, device [3]byte, ifaces ...[3]byte) []byte {
	b := []byte{0xf9, 0x04, 0x9c, 0x20} // 04f9:209c (QL-810W)
	b = append(b, serial...)
	b = append(b, device[:]...)
	for _, i := range ifaces {
		b = append(b, i[:]...)
	}
	return b
}

var (
	perDevice = [3]byte{0, 0, 0}       // class defined per interface
	raster1   = [3]byte{7, 1, 1}       // printer, unidirectional
	raster2   = [3]byte{7, 1, 2}       // printer, bidirectional
	ipp       = [3]byte{7, 1, 4}       // printer, IPP over USB
	storage   = [3]byte{8, 6, 0x50}    // mass storage
	hid       = [3]byte{3, 1, 1}       // keyboard
	vendor    = [3]byte{0xff, 0xff, 0} // vendor specific
)

func TestIsPrinterSignature(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  []byte
		want bool
	}{
		{"bidirectional printer with serial", sig("000G0Z123456", perDevice, raster2), true},
		{"bidirectional printer without serial", sig("", perDevice, raster2), true},
		{"unidirectional printer", sig("", perDevice, raster1), true},
		{"raster and IPP over USB (QL-810W)", sig("000G0Z123456", perDevice, raster2, ipp), true},
		{"IPP over USB only", sig("A1B2", perDevice, ipp), false},
		{"printer behind a storage interface", sig("12345", perDevice, storage, raster2), true},
		{"printer before a vendor interface", sig("", perDevice, raster2, vendor), true},
		{"keyboard", sig("", perDevice, hid), false},
		{"printer class only on the device", sig("", raster2, vendor), true},
		{"just ids", []byte{0xf9, 0x04, 0x9c, 0x20}, false},
		{"empty", nil, false},
		{"shorter than a triple", []byte{7, 1}, false},
		// captured 2026-12-10 on macOS; the serial number is replaced by X's of the same length
		{"captured QL-810W", []byte{
			0xf9, 0x04, 0x9c, 0x20, // 04f9:209c
			0x58, 0x58, 0x58, 0x58, 0x58, 0x58, 0x58, 0x58, 0x58, 0x58, 0x58, 0x58, // serial number
			0x00, 0x00, 0x00, // device
			0x07, 0x01, 0x02, 0x07, 0x01, 0x04, 0xff, 0x01, 0x00, // raster, IPP over USB, vendor specific
		}, true},
		// captured 2026-12-10 on macOS; it has no serial number
		{"captured REGO RG-MTP80B", []byte{0x83, 0x04, 0x20, 0x57, 0x00, 0x00, 0x00, 0x07, 0x01, 0x02}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsPrinterSignature(tc.sig); got != tc.want {
				t.Errorf("% x: got %v, want %v", tc.sig, got, tc.want)
			}
		})
	}
}

// Whatever the serial number's length, its printable text never shifts a printer interface out of reach or
// fakes one.
func TestIsPrinterSignatureSerialLengths(t *testing.T) {
	for n := 0; n <= 32; n++ {
		serial := strings.Repeat("Z9", 16)[:n]
		if s := sig(serial, perDevice, hid, raster2); !IsPrinterSignature(s) {
			t.Errorf("serial %q: printer missed in % x", serial, s)
		}
		if s := sig(serial, perDevice, hid, vendor); IsPrinterSignature(s) {
			t.Errorf("serial %q: not a printer, found one in % x", serial, s)
		}
	}
}
