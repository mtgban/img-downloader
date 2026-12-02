package mirror

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// buildBundle runs WriteBundle over in-memory entries, given in this order.
func buildBundle(t *testing.T, names []string, data map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	err := WriteBundle(&buf, names, func(name string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(data[name])), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestWriteBundleRoundtrip(t *testing.T) {
	data := buildBundle(t, []string{"uuid-b.webp", "uuid-a.webp"}, map[string]string{"uuid-a.webp": "aaa", "uuid-b.webp": "bbb"})
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 2 {
		t.Fatalf("entry count = %d, want 2", len(zr.File))
	}
	// Entries come out sorted regardless of input order.
	if zr.File[0].Name != "uuid-a.webp" || zr.File[1].Name != "uuid-b.webp" {
		t.Fatalf("entry order: %s, %s", zr.File[0].Name, zr.File[1].Name)
	}
	if zr.File[0].Method != zip.Store {
		t.Error("entries should be stored, not deflated")
	}
	rc, err := zr.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(rc)
	rc.Close()
	if string(body) != "aaa" {
		t.Errorf("entry body = %q", body)
	}
}

func TestWriteBundleDeterministic(t *testing.T) {
	data := map[string]string{"x.webp": "1", "y.webp": "2"}
	a := buildBundle(t, []string{"x.webp", "y.webp"}, data)
	b := buildBundle(t, []string{"y.webp", "x.webp"}, data)
	if !bytes.Equal(a, b) {
		t.Error("same entries in different order produced different zips")
	}
}

func TestWriteBundleEmpty(t *testing.T) {
	data := buildBundle(t, nil, nil)
	if _, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err != nil {
		t.Errorf("empty bundle is not a valid zip: %v", err)
	}
}

func TestWriteBundleStopsOnAFailedRead(t *testing.T) {
	boom := errors.New("boom")
	err := WriteBundle(io.Discard, []string{"a.webp", "b.webp"}, func(name string) (io.ReadCloser, error) {
		if name == "b.webp" {
			return nil, boom
		}
		return io.NopCloser(strings.NewReader("a")), nil
	})
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want the read failure", err)
	}
}
