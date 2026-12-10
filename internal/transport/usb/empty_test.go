package usb

import (
	"context"
	"io"
	"testing"
	"time"
)

// emptyFirst returns n empty reads before its answer, as usblp does for the RG-MTP80B.
type emptyFirst struct{ n int }

func (f *emptyFirst) Read(p []byte) (int, error) {
	if f.n > 0 {
		f.n--
		return 0, io.EOF
	}
	return copy(p, []byte{0}), nil
}
func (*emptyFirst) Write(p []byte) (int, error) { return len(p), nil }
func (*emptyFirst) Close() error                { return nil }

func TestReadEmptyPacketsBeforeAnswer(t *testing.T) {
	tr := &Transport{Device: "x", OpenFile: func(string) (io.ReadWriteCloser, error) { return &emptyFirst{n: 40}, nil }}
	if err := tr.Open(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	start := time.Now()
	n, err := tr.Read(make([]byte, 1))
	if n != 1 || err != nil {
		t.Fatalf("got %d, %v", n, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("answer took %v behind 40 empty packets", d)
	}
}
