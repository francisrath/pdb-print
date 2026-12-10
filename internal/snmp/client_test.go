package snmp

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
)

// fakeAgent answers GETs for the given OIDs on a local UDP port, in the given versions only
// (requests in other versions are dropped, like a printer that doesn't speak them). A missing
// OID fails a v1 request with noSuchName and becomes noSuchObject in v2c. It counts the
// requests it got per version.
type fakeAgent struct {
	port     uint16
	mu       sync.Mutex
	requests map[gosnmp.SnmpVersion]int
}

func newFakeAgent(t *testing.T, versions []gosnmp.SnmpVersion, oids map[string]string) *fakeAgent {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	_, port, _ := net.SplitHostPort(pc.LocalAddr().String())
	p, _ := strconv.Atoi(port)
	a := &fakeAgent{port: uint16(p), requests: map[gosnmp.SnmpVersion]int{}}
	go func() {
		buf := make([]byte, 65535)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			req, err := (&gosnmp.GoSNMP{}).SnmpDecodePacket(buf[:n])
			if err != nil {
				continue
			}
			a.mu.Lock()
			a.requests[req.Version]++
			a.mu.Unlock()
			speaks := false
			for _, v := range versions {
				speaks = speaks || v == req.Version
			}
			if !speaks {
				continue
			}
			resp := a.answer(req, oids)
			out, err := resp.MarshalMsg()
			if err != nil {
				t.Error(err)
				continue
			}
			_, _ = pc.WriteTo(out, addr)
		}
	}()
	return a
}

func (a *fakeAgent) answer(req *gosnmp.SnmpPacket, oids map[string]string) *gosnmp.SnmpPacket {
	resp := *req
	resp.PDUType = gosnmp.GetResponse
	resp.Variables = nil
	for i, v := range req.Variables {
		val, ok := oids[strings.TrimPrefix(v.Name, ".")]
		switch {
		case ok && req.PDUType == gosnmp.GetRequest:
			resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: v.Name, Type: gosnmp.OctetString, Value: []byte(val)})
		case req.Version == gosnmp.Version1: // missing OID, or GETNEXT past the end
			resp.Error, resp.ErrorIndex, resp.Variables = gosnmp.NoSuchName, uint8(i+1), req.Variables
			return &resp
		case req.PDUType == gosnmp.GetNextRequest:
			resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: v.Name, Type: gosnmp.EndOfMibView})
		default:
			resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: v.Name, Type: gosnmp.NoSuchObject})
		}
	}
	return &resp
}

func (a *fakeAgent) count(v gosnmp.SnmpVersion) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests[v]
}

func TestClientVersions(t *testing.T) {
	// the QL-580N answers v1 only, and not every OID the QL-810W has
	oids := map[string]string{oidDeviceDescr: "Brother QL-580N", oidMediaName: `29mm / 1.1"`}
	tests := []struct {
		name    string
		speaks  []gosnmp.SnmpVersion
		v2c, v1 int // requests after the second Query
		wantErr bool
	}{
		{"v2c", []gosnmp.SnmpVersion{gosnmp.Version2c, gosnmp.Version1}, 4, 0, false},    // GET + GETNEXT each time
		{"v1 only: v2c tried once", []gosnmp.SnmpVersion{gosnmp.Version1}, 1, 10, false}, // 3 missing OIDs: 4 GETs + GETNEXT each time
		{"no SNMP", nil, 2, 2, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newFakeAgent(t, tc.speaks, oids)
			c := &Client{Host: "127.0.0.1", Port: a.port, Timeout: 200 * time.Millisecond}
			for range 2 {
				s, err := c.Query(context.Background())
				if tc.wantErr {
					if err == nil || !strings.Contains(err.Error(), "v2c") || !strings.Contains(err.Error(), "v1") {
						t.Fatalf("got %v, want an error naming both versions", err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if s.Model != "Brother QL-580N" || s.MediaName != `29mm / 1.1"` || s.Progress {
					t.Errorf("got %+v", s)
				}
			}
			if v2c, v1 := a.count(gosnmp.Version2c), a.count(gosnmp.Version1); v2c != tc.v2c || v1 != tc.v1 {
				t.Errorf("requests: v2c %d, v1 %d; want %d, %d", v2c, v1, tc.v2c, tc.v1)
			}
		})
	}
}

func TestDescribeV1(t *testing.T) {
	// sysDescr missing: v1 drops it and retries with the device description alone
	a := newFakeAgent(t, []gosnmp.SnmpVersion{gosnmp.Version1}, map[string]string{oidDeviceDescr: "Brother QL-580N"})
	got, err := (&Client{Host: "127.0.0.1", Port: a.port, Timeout: 200 * time.Millisecond}).Describe(context.Background())
	if err != nil || got != "Brother QL-580N" {
		t.Errorf("got %q, %v", got, err)
	}
}
