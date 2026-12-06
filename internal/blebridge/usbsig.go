package blebridge

// IsPrinterSignature reports whether a USB device's UsbDeviceSignature (a macOS IORegistry property; used by
// pdb-print-usb) lists a raster printer-class interface: class 7, subclass 1, protocol 1 (unidirectional) or 2
// (bidirectional). Protocol 4 (IPP over USB) alone doesn't count: the helper can't print raster through it.
//
// The signature lists every interface's class, subclass and protocol whatever setting is current, so a
// printer is found while macOS's own queue has it on IPP over USB. Layout seen 2026-11-27: idVendor and
// idProduct (2 bytes each), the serial number's text if the device has one (no length byte), the device's
// class triple, then one triple per interface. The triples are walked from the end because the serial
// number's length varies; serial text is printable, so it never reads as class 7, subclass 1.
func IsPrinterSignature(sig []byte) bool {
	for i := len(sig) - 3; i >= 4; i -= 3 {
		if sig[i] == 7 && sig[i+1] == 1 && (sig[i+2] == 1 || sig[i+2] == 2) {
			return true
		}
	}
	return false
}
