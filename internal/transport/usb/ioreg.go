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

// ioregSerialPorts reads `ioreg -r -c IOUSBHostDevice -l -a` (macOS): a plist array of the USB devices, each
// with its registry subtree; a serial port in that subtree (an IOSerialBSDClient) names its call-out device.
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
	devs, _ := root.([]any)
	var out []SerialPort
	for _, v := range devs {
		dev, _ := v.(map[string]any)
		vid, ok1 := dev["idVendor"].(int64)
		pid, ok2 := dev["idProduct"].(int64)
		if !ok1 || !ok2 {
			continue
		}
		serial, _ := dev["USB Serial Number"].(string)
		if serial == "" {
			serial, _ = dev["kUSBSerialNumberString"].(string)
		}
		for _, port := range calloutDevices(dev) {
			out = append(out, SerialPort{Device: port, USBID: fmt.Sprintf("%04x:%04x", vid, pid), Serial: serial})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Device < out[j].Device })
	return out, nil
}

// calloutDevices are the IOCalloutDevice values in an entry's subtree, not counting USB devices further
// down (behind a hub): ioreg lists those on their own.
func calloutDevices(e map[string]any) []string {
	var out []string
	if s, ok := e["IOCalloutDevice"].(string); ok && s != "" {
		out = append(out, s)
	}
	kids, _ := e["IORegistryEntryChildren"].([]any)
	for _, k := range kids {
		m, ok := k.(map[string]any)
		if _, dev := m["bDeviceClass"]; ok && !dev && m["IOObjectClass"] != "IOUSBHostDevice" {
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
