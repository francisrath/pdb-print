package usb

import (
	"reflect"
	"testing"
)

// A hub with a CDC device behind it, the same device again at the top (in case ioreg repeats it), a second
// CDC device only behind the hub, and a device without a port.
const ioregSample = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<array>
	<dict>
		<key>IOObjectClass</key><string>IOUSBHostDevice</string>
		<key>bDeviceClass</key><integer>9</integer>
		<key>idVendor</key><integer>1452</integer>
		<key>idProduct</key><integer>4099</integer>
		<key>IORegistryEntryChildren</key>
		<array>
			<dict>
				<key>IOObjectClass</key><string>IOUSBHostDevice</string>
				<key>bDeviceClass</key><integer>239</integer>
				<key>idVendor</key><integer>13587</integer>
				<key>idProduct</key><integer>2</integer>
				<key>USB Serial Number</key><string>S1</string>
				<key>IORegistryEntryChildren</key>
				<array><dict><key>IOCalloutDevice</key><string>/dev/cu.usbmodem1101</string></dict></array>
			</dict>
			<dict>
				<key>IOObjectClass</key><string>IOUSBHostDevice</string>
				<key>bDeviceClass</key><integer>2</integer>
				<key>idVendor</key><integer>1027</integer>
				<key>idProduct</key><integer>24577</integer>
				<key>IORegistryEntryChildren</key>
				<array><dict><key>IOObjectClass</key><string>IOUSBHostInterface</string><key>idVendor</key><integer>1027</integer>
					<key>IORegistryEntryChildren</key>
					<array><dict><key>IOCalloutDevice</key><string>/dev/cu.usbserial-A1</string></dict></array>
				</dict></array>
			</dict>
		</array>
	</dict>
	<dict>
		<key>IOObjectClass</key><string>IOUSBHostDevice</string>
		<key>bDeviceClass</key><integer>239</integer>
		<key>idVendor</key><integer>13587</integer>
		<key>idProduct</key><integer>2</integer>
		<key>USB Serial Number</key><string>S1</string>
		<key>Built-In</key><false/>
		<key>IORegistryEntryChildren</key>
		<array>
			<dict>
				<key>IOObjectClass</key><string>IOUSBHostInterface</string>
				<key>idVendor</key><integer>13587</integer>
				<key>IORegistryEntryChildren</key>
				<array><dict><key>IOObjectClass</key><string>IOSerialBSDClient</string>
					<key>IOCalloutDevice</key><string>/dev/cu.usbmodem1101</string></dict></array>
			</dict>
		</array>
	</dict>
	<dict>
		<key>idVendor</key><integer>1133</integer>
		<key>idProduct</key><integer>49271</integer>
		<key>sessionID</key><integer>0x1f</integer>
		<key>Data</key><data>AAEC</data>
	</dict>
</array>
</plist>
`

func TestIORegSerialPorts(t *testing.T) {
	got, err := ioregSerialPorts([]byte(ioregSample))
	if err != nil {
		t.Fatal(err)
	}
	want := []SerialPort{{Device: "/dev/cu.usbmodem1101", USBID: "3513:0002", Serial: "S1"}, {Device: "/dev/cu.usbserial-A1", USBID: "0403:6001"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}
