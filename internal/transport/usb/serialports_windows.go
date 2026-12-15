package usb

import (
	"errors"
	"sort"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// comportGUID is GUID_DEVINTERFACE_COMPORT (ntddser.h): every serial port, USB or not.
var comportGUID = windows.GUID{Data1: 0x86e0d1e0, Data2: 0x8089, Data3: 0x11d0, Data4: [8]byte{0x9c, 0xe4, 0x08, 0x00, 0x3e, 0x30, 0x1f, 0x73}}

// serialPortsNative lists the COM ports of USB devices: the port's device key holds its PortName, its
// instance ID (or, for a function of a composite device or a vendor bus driver's port, its parent's) the
// USB id and serial.
func serialPortsNative() []SerialPort {
	set, err := windows.SetupDiGetClassDevsEx(&comportGUID, "", 0, windows.DIGCF_PRESENT|windows.DIGCF_DEVICEINTERFACE, 0, "")
	if err != nil {
		return nil
	}
	defer set.Close()
	var out []SerialPort
	for i := 0; ; i++ {
		info, err := set.EnumDeviceInfo(i)
		if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
			break
		}
		if err != nil {
			break
		}
		id, err := set.DeviceInstanceID(info)
		if err != nil {
			continue // unplugged while we looked
		}
		parent, _ := windows.SetupDiGetDeviceProperty(set, info, &devpkeyParent)
		parentID, _ := parent.(string)
		usbID, serial := portUSBIDSerial(id, parentID)
		if usbID == "" {
			continue // not a USB device (a built-in port, Bluetooth's virtual ports)
		}
		h, err := set.OpenDevRegKey(info, windows.DICS_FLAG_GLOBAL, 0, windows.DIREG_DEV, windows.KEY_READ)
		if err != nil {
			continue
		}
		k := registry.Key(h)
		name, _, err := k.GetStringValue("PortName")
		k.Close()
		if err != nil || name == "" {
			continue
		}
		out = append(out, SerialPort{Device: name, USBID: usbID, Serial: serial})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Device < out[j].Device })
	return out
}
