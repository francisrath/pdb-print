#include <stdint.h>

// Lines "device\tsignature\n" for every USB device: its registry entry id and its UsbDeviceSignature in hex
// (pdb-print-usb picks the printers with blebridge.IsPrinterSignature). Free with free().
char *usbDevices(void);
// "vid\tpid\tserial\tieee1284" for the USB device with that registry entry id; the IEEE 1284 ID only when
// withID (that opens the printer). NULL when the device is gone. Free with free().
char *usbDescribe(uint64_t entryID, int withID);
// Opens the raster printer interface of the USB device with that registry entry id; NULL with *err set (free it) when it can't.
void *usbOpen(uint64_t entryID, char **err);
// Returns 0, or -1 with *err set.
int usbWrite(void *h, const void *p, int n, char **err);
// Returns the bytes read (0 when nothing came within timeoutMS), or -1 with *err set. Only when usbCanRead.
int usbRead(void *h, void *buf, int n, int timeoutMS, char **err);
// Whether the printer can answer (has a bulk IN endpoint).
int usbCanRead(void *h);
void usbClose(void *h);
