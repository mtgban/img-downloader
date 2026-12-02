package mirror

import (
	"archive/zip"
	"io"
	"slices"
	"time"
)

// WriteBundle streams a deterministic uncompressed zip to w: one entry per
// name, in sorted order, each read from open and copied straight through, so
// no entry is held in memory whole.
func WriteBundle(w io.Writer, names []string, open func(name string) (io.ReadCloser, error)) error {
	zw := zip.NewWriter(w)
	for _, name := range slices.Sorted(slices.Values(names)) {
		if err := writeBundleEntry(zw, name, open); err != nil {
			return err
		}
	}
	return zw.Close()
}

func writeBundleEntry(zw *zip.Writer, name string, open func(string) (io.ReadCloser, error)) error {
	src, err := open(name)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := zw.CreateHeader(&zip.FileHeader{
		Name:     name,
		Method:   zip.Store,
		Modified: time.Unix(0, 0).UTC(),
	})
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	return err
}
