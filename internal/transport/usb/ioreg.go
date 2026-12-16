package usb

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// ioregSerialPorts reads `ioreg -r -c IOUSBHostDevice -l -a` (macOS): a plist array of USB devices with their
// registry subtrees, where devices behind a hub may only appear inside the hub's subtree. A serial port (an
// IOSerialBSDClient) names its call-out device and belongs to the nearest USB device above it.
func ioregSerialPorts(b []byte) ([]SerialPort, error) {
	d := xml.NewDecoder(bytes.NewReader(b))
	d.Strict = false // ioreg's DOCTYPE line
	var root any
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, fmt.Errorf("ioreg: %w", err)
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local != "plist" {
			if root, err = plistValue(d, se); err != nil {
				return nil, fmt.Errorf("ioreg: %w", err)
			}
			break
		}
	}
	var out []SerialPort
	seen := map[string]bool{} // a device can be listed again inside another's subtree
	var walk func(e map[string]any)
	walk = func(e map[string]any) {
		vid, ok1 := e["idVendor"].(int64)
		pid, ok2 := e["idProduct"].(int64)
		if isUSBDevice(e) && ok1 && ok2 {
			serial, _ := e["USB Serial Number"].(string)
			if serial == "" {
				serial, _ = e["kUSBSerialNumberString"].(string)
			}
			for _, port := range calloutDevices(e) {
				if !seen[port] {
					seen[port] = true
					out = append(out, SerialPort{Device: port, USBID: fmt.Sprintf("%04x:%04x", vid, pid), Serial: serial})
				}
			}
		}
		for _, k := range children(e) {
			walk(k)
		}
	}
	roots, _ := root.([]any)
	for _, v := range roots {
		if m, ok := v.(map[string]any); ok {
			walk(m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Device < out[j].Device })
	return out, nil
}

// isUSBDevice: a USB device node (not one of its interfaces, which also carry idVendor).
func isUSBDevice(e map[string]any) bool {
	_, dev := e["bDeviceClass"]
	return dev || e["IOObjectClass"] == "IOUSBHostDevice"
}

func children(e map[string]any) []map[string]any {
	var out []map[string]any
	kids, _ := e["IORegistryEntryChildren"].([]any)
	for _, k := range kids {
		if m, ok := k.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// calloutDevices are the IOCalloutDevice values in an entry's subtree, not counting USB devices further
// down (behind a hub): walk visits those itself.
func calloutDevices(e map[string]any) []string {
	var out []string
	if s, ok := e["IOCalloutDevice"].(string); ok && s != "" {
		out = append(out, s)
	}
	for _, m := range children(e) {
		if !isUSBDevice(m) {
			out = append(out, calloutDevices(m)...)
		}
	}
	return out
}

// plistValue decodes the XML plist value that se starts: dict, array, string, integer, true, false; other
// kinds (data, date, real) come back as their text.
func plistValue(d *xml.Decoder, se xml.StartElement) (any, error) {
	switch se.Name.Local {
	case "dict":
		m := map[string]any{}
		key := ""
		for {
			tok, err := d.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				return m, nil
			case xml.StartElement:
				if t.Name.Local == "key" {
					if err := d.DecodeElement(&key, &t); err != nil {
						return nil, err
					}
					continue
				}
				v, err := plistValue(d, t)
				if err != nil {
					return nil, err
				}
				m[key] = v
			}
		}
	case "array":
		var a []any
		for {
			tok, err := d.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				return a, nil
			case xml.StartElement:
				v, err := plistValue(d, t)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
		}
	case "true", "false":
		if err := d.Skip(); err != nil {
			return nil, err
		}
		return se.Name.Local == "true", nil
	}
	var s string
	if err := d.DecodeElement(&s, &se); err != nil && err != io.EOF {
		return nil, err
	}
	if se.Name.Local == "integer" {
		n, err := strconv.ParseInt(strings.TrimSpace(s), 0, 64)
		if err != nil {
			return nil, err
		}
		return n, nil
	}
	return s, nil
}
